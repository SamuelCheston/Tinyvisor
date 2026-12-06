package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/creack/pty"
	"gopkg.in/natefinch/lumberjack.v2"
)

// ErrSessionNotFound 表示脚本会话不存在。进程崩溃/自行退出后
// consumeSession 会立即清理会话，而 App 层状态要等观察循环下一拍才翻
// 转——这个窗口内"状态说运行中、会话已不在"。停止/杀进程对该情形应当
// 幂等（目标状态就是"不在运行"），调用方据此区分真正的错误。
var ErrSessionNotFound = errors.New("session not found")

type ScreenManager struct {
	LogDir   string
	mu       sync.Mutex
	sessions map[string]*scriptSession
	subs     map[string]map[chan []byte]struct{}
	sizes    map[string]pty.Winsize
}

type scriptSession struct {
	cmd    *exec.Cmd
	pty    *os.File
	logger *lumberjack.Logger
}

func NewScreenManager(logDir string) (*ScreenManager, error) {
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return nil, err
	}

	return &ScreenManager{
		LogDir:   logDir,
		sessions: make(map[string]*scriptSession),
		subs:     make(map[string]map[chan []byte]struct{}),
		sizes:    make(map[string]pty.Winsize),
	}, nil
}

func (sm *ScreenManager) Start(id, workDir, command string) error {
	sm.mu.Lock()
	if _, ok := sm.sessions[id]; ok {
		sm.mu.Unlock()
		return fmt.Errorf("session %s already exists", id)
	}
	sm.mu.Unlock()

	logFile := filepath.Join(sm.LogDir, id+".log")
	logger := &lumberjack.Logger{
		Filename:   logFile,
		MaxSize:    10, // 10 megabytes
		MaxBackups: 3,
		MaxAge:     7,    // days
		Compress:   true, // disabled by default
	}

	cmd := exec.Command("bash", "-c", command)
	cmd.Dir = workDir
	cmd.Env = os.Environ()

	f, err := pty.Start(cmd)
	if err != nil {
		msg := fmt.Sprintf("\n[ERROR] Failed to start process: %v\n", err)
		_, _ = logger.Write([]byte(msg))
		logger.Close()
		return err
	}

	session := &scriptSession{
		cmd:    cmd,
		pty:    f,
		logger: logger,
	}

	sm.mu.Lock()
	if size, ok := sm.sizes[id]; ok {
		_ = pty.Setsize(f, &size)
	}
	sm.sessions[id] = session
	sm.mu.Unlock()

	go sm.consumeSession(id, session)

	return nil
}

func (sm *ScreenManager) consumeSession(id string, session *scriptSession) {
	defer session.pty.Close()
	defer session.logger.Close()

	buf := make([]byte, 4096)
	for {
		n, err := session.pty.Read(buf)
		if n > 0 {
			data := make([]byte, n)
			copy(data, buf[:n])

			// 写入日志（带轮转）
			_, _ = session.logger.Write(data)

			// 订阅者属于脚本而不是单次进程，进程退出/重启不会中断终端。
			sm.mu.Lock()
			for sub := range sm.subs[id] {
				select {
				case sub <- data:
				default:
				}
			}
			sm.mu.Unlock()
		}
		if err != nil {
			break
		}
	}

	// 进程结束，清理
	if waitErr := session.cmd.Wait(); waitErr != nil {
		msg := fmt.Sprintf("\n[SYSTEM] Process exited with error: %v\n", waitErr)
		_, _ = session.logger.Write([]byte(msg))
	} else {
		msg := "\n[SYSTEM] Process exited normally\n"
		_, _ = session.logger.Write([]byte(msg))
	}

	sm.mu.Lock()
	if sm.sessions[id] == session {
		delete(sm.sessions, id)
	}
	sm.mu.Unlock()
}

func (sm *ScreenManager) Stop(id string) error {
	sm.mu.Lock()
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return ErrSessionNotFound
	}
	return session.cmd.Process.Signal(syscall.SIGTERM)
}

func (sm *ScreenManager) Kill(id string) error {
	sm.mu.Lock()
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return ErrSessionNotFound
	}
	return session.cmd.Process.Kill()
}

func (sm *ScreenManager) SendInput(id string, data []byte) error {
	sm.mu.Lock()
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return ErrSessionNotFound
	}
	_, err := session.pty.Write(data)
	return err
}

func (sm *ScreenManager) Resize(id string, cols, rows int) error {
	size := pty.Winsize{Rows: uint16(rows), Cols: uint16(cols)}

	sm.mu.Lock()
	sm.sizes[id] = size
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return nil
	}
	return pty.Setsize(session.pty, &size)
}

func (sm *ScreenManager) IsRunning(id string) (bool, error) {
	sm.mu.Lock()
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return false, nil
	}
	// 检查进程是否还在运行
	if session.cmd.Process == nil {
		return false, nil
	}
	err := session.cmd.Process.Signal(syscall.Signal(0))
	return err == nil, nil
}

func (sm *ScreenManager) GetPID(id string) (int, error) {
	sm.mu.Lock()
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return 0, ErrSessionNotFound
	}
	if session.cmd.Process == nil {
		return 0, fmt.Errorf("process not started")
	}
	return session.cmd.Process.Pid, nil
}

func (sm *ScreenManager) ListRunning() ([]string, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	var ids []string
	for id := range sm.sessions {
		ids = append(ids, id)
	}
	return ids, nil
}

// Attach 注册脚本级输出订阅。脚本未运行时也允许附加，这样页面在启动前
// 打开终端后，仍能收到该脚本本次及后续进程的输出。
func (sm *ScreenManager) Attach(id string, sub chan []byte) error {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	if sm.subs[id] == nil {
		sm.subs[id] = make(map[chan []byte]struct{})
	}
	sm.subs[id][sub] = struct{}{}
	return nil
}

func (sm *ScreenManager) Detach(id string, sub chan []byte) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	delete(sm.subs[id], sub)
	if len(sm.subs[id]) == 0 {
		delete(sm.subs, id)
		delete(sm.sizes, id)
	}
}

func (sm *ScreenManager) GetLogs(id string) ([]string, error) {
	logFile := filepath.Join(sm.LogDir, id+".log")
	f, err := os.Open(logFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	return lines, scanner.Err()
}

func (sm *ScreenManager) GetRawLogs(id string, maxBytes int64) ([]byte, error) {
	logFile := filepath.Join(sm.LogDir, id+".log")
	info, err := os.Stat(logFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	size := info.Size()
	if size == 0 {
		return nil, nil
	}

	readSize := size
	if readSize > maxBytes {
		readSize = maxBytes
	}

	f, err := os.Open(logFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	if size > maxBytes {
		_, err = f.Seek(size-maxBytes, 0)
		if err != nil {
			return nil, err
		}
	}

	data := make([]byte, readSize)
	_, err = io.ReadFull(f, data)
	if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}

	return data, nil
}
