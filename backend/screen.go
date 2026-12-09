package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
)

// ErrSessionNotFound 表示目标脚本会话不存在。Stop/Kill 用它区分“已停止”（幂等成功）
// 与真实失败；monitorSession 清理后调用方据此把状态收敛为 stopped。
var ErrSessionNotFound = errors.New("session not found")

const (
	tmuxSessionName = "main"
	tmuxPaneTarget  = "main:0.0"
	defaultCols     = 80
	defaultRows     = 24
)

// ScreenManager 用 tmux 托管每个脚本会话：每个项目一个独立 tmux server（独立 socket），
// 进程挂在 tmux server 下而不是 Tinyvisor 下，Tinyvisor 重启后可重新接管存活的会话。
// 输出经 pipe-pane -> FIFO 回到 Go 侧写日志并广播（保持原始程序输出，不含 tmux 渲染），
// 输入经 send-keys -H 按字节注入，尺寸经 resize-window 设置。
type ScreenManager struct {
	LogDir    string
	tmuxPath  string
	socketDir string
	mu        sync.Mutex
	sessions  map[string]*scriptSession
	subs      map[string]map[chan []byte]struct{}
	sizes     map[string]winsize
}

type winsize struct {
	cols int
	rows int
}

type scriptSession struct {
	panePID  int
	fifo     *os.File
	logger   *lumberjack.Logger
	sockPath string
	fifoPath string
	once     sync.Once
}

type paneInfo struct {
	dead   bool
	status int
	pid    int
	piped  bool
}

func NewScreenManager(logDir string) (*ScreenManager, error) {
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		return nil, fmt.Errorf("tmux is required but not found in PATH: %w", err)
	}
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return nil, err
	}
	socketDir := filepath.Join(filepath.Dir(logDir), "tmux")
	if err := os.MkdirAll(socketDir, 0700); err != nil {
		return nil, err
	}
	sm := &ScreenManager{
		LogDir:    logDir,
		tmuxPath:  tmuxPath,
		socketDir: socketDir,
		sessions:  make(map[string]*scriptSession),
		subs:      make(map[string]map[chan []byte]struct{}),
		sizes:     make(map[string]winsize),
	}
	sm.adoptExisting()
	return sm, nil
}

func (sm *ScreenManager) sockPath(id string) string {
	return filepath.Join(sm.socketDir, id+".sock")
}

func (sm *ScreenManager) fifoPath(id string) string {
	return filepath.Join(sm.socketDir, id+".pipe")
}

func (sm *ScreenManager) tmuxCmd(sock string, args ...string) *exec.Cmd {
	return exec.Command(sm.tmuxPath, append([]string{"-S", sock}, args...)...)
}

func (sm *ScreenManager) killSession(sock string) {
	_ = sm.tmuxCmd(sock, "kill-session", "-t", tmuxSessionName).Run()
}

func (sm *ScreenManager) removeSessionFiles(id string) {
	_ = os.Remove(sm.sockPath(id))
	// 守护循环里的 cat 可能阻塞在 open(FIFO) 等待读者（会话在无读者时死亡）：
	// 短暂非阻塞打开一次释放它，cat 随后读到 EOF 退出，避免留下孤儿进程。
	if f, err := os.OpenFile(sm.fifoPath(id), os.O_RDWR|syscall.O_NONBLOCK, 0); err == nil {
		_ = f.Close()
	}
	_ = os.Remove(sm.fifoPath(id))
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// queryPane 一次查询 pane 的存活、退出码、进程 PID 与管道状态。用 "|" 分隔避免空字段被吞。
func (sm *ScreenManager) queryPane(sock string) (paneInfo, error) {
	out, err := sm.tmuxCmd(sock, "display-message", "-p", "-t", tmuxPaneTarget,
		"#{pane_dead}|#{pane_dead_status}|#{pane_pid}|#{pane_pipe}").Output()
	if err != nil {
		return paneInfo{}, err
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "|")
	if len(fields) != 4 {
		return paneInfo{}, fmt.Errorf("unexpected pane info: %q", string(out))
	}
	status, _ := strconv.Atoi(fields[1])
	// pane 死亡后 pane_pid 为空；此时只有 dead/status 有意义
	pid := 0
	if fields[2] != "" {
		pid, err = strconv.Atoi(fields[2])
		if err != nil {
			return paneInfo{}, fmt.Errorf("unexpected pane pid: %q", fields[2])
		}
	}
	return paneInfo{dead: fields[0] == "1", status: status, pid: pid, piped: fields[3] == "1"}, nil
}

// openPipe 把 pane 的原始输出导入 FIFO，由 Go 侧消费（写日志 + 广播订阅者）。
// cat 外裹守护循环：读者（Go 侧）死亡时 cat 因 EPIPE 非零退出，循环重新打开
// FIFO 阻塞等待新读者，期间输出由 tmux server 用户态缓冲、不丢失（至多丢读者
// 死亡瞬间在途的一个 chunk）；pane/server 死亡时 cat 读到 EOF 零退出，break
// 结束循环。socket 文件由 Go 侧清理时删除，作为循环的终止条件之一。
func (sm *ScreenManager) openPipe(sock, fifoPath string) error {
	cmd := "trap \"\" PIPE; while [ -S " + shellQuote(sock) + " ]; do cat > " +
		shellQuote(fifoPath) + " && break; done"
	out, err := sm.tmuxCmd(sock, "pipe-pane", "-t", tmuxPaneTarget, "-o", cmd).CombinedOutput()
	if err != nil {
		return fmt.Errorf("pipe-pane failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// adoptExisting 接管上一个 Tinyvisor 进程留下的存活会话；死会话与残留文件就地清理。
func (sm *ScreenManager) adoptExisting() {
	socks, _ := filepath.Glob(filepath.Join(sm.socketDir, "*.sock"))
	for _, sock := range socks {
		id := strings.TrimSuffix(filepath.Base(sock), ".sock")
		if err := sm.adoptSession(id, sock); err != nil {
			log.Printf("adopt tmux session %s failed: %v", id, err)
			sm.killSession(sock)
			sm.removeSessionFiles(id)
		}
	}
}

func (sm *ScreenManager) adoptSession(id, sock string) error {
	if err := sm.tmuxCmd(sock, "has-session", "-t", tmuxSessionName).Run(); err != nil {
		sm.removeSessionFiles(id)
		return nil
	}
	info, err := sm.queryPane(sock)
	if err != nil {
		sm.removeSessionFiles(id)
		return nil
	}
	if info.dead {
		sm.killSession(sock)
		sm.removeSessionFiles(id)
		return nil
	}

	fifoPath := sm.fifoPath(id)
	// 管道守护循环仍在运行且 FIFO 存在时直接复用：重建管道会丢掉无读者窗口
	// 期间 tmux 缓冲的输出；复用时打开 FIFO 即唤醒阻塞等待的 cat 续传。
	if _, statErr := os.Stat(fifoPath); !(info.piped && statErr == nil) {
		_ = os.Remove(fifoPath)
		if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
			return err
		}
		// 先关掉旧管道（旧 cat 可能还挂着），再开新管道
		_ = sm.tmuxCmd(sock, "pipe-pane", "-t", tmuxPaneTarget).Run()
		if err := sm.openPipe(sock, fifoPath); err != nil {
			if latest, qerr := sm.queryPane(sock); qerr != nil || !latest.dead {
				return err
			}
		}
	}
	f, err := os.OpenFile(fifoPath, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	logger := &lumberjack.Logger{
		Filename:   filepath.Join(sm.LogDir, id+".log"),
		MaxSize:    10,
		MaxBackups: 3,
		MaxAge:     7,
		Compress:   false,
	}
	session := &scriptSession{
		panePID:  info.pid,
		fifo:     f,
		logger:   logger,
		sockPath: sock,
		fifoPath: fifoPath,
	}
	sm.mu.Lock()
	sm.sessions[id] = session
	sm.mu.Unlock()
	go sm.consumeSession(id, session)
	go sm.monitorSession(id, session)
	return nil
}

func (sm *ScreenManager) Start(id, workDir, command string) error {
	sm.mu.Lock()
	_, exists := sm.sessions[id]
	sm.mu.Unlock()
	if exists {
		return fmt.Errorf("session %s already exists", id)
	}

	sock := sm.sockPath(id)
	// 防止重复启动：socket 上已有存活会话时拒绝；进程已死的残留会话清理后重建
	if sm.tmuxCmd(sock, "has-session", "-t", tmuxSessionName).Run() == nil {
		info, err := sm.queryPane(sock)
		if err == nil && !info.dead {
			return fmt.Errorf("session %s already exists", id)
		}
		sm.killSession(sock)
		sm.removeSessionFiles(id)
	}

	logger := &lumberjack.Logger{
		Filename:   filepath.Join(sm.LogDir, id+".log"),
		MaxSize:    10,
		MaxBackups: 3,
		MaxAge:     7,
		Compress:   false,
	}

	fifoPath := sm.fifoPath(id)
	_ = os.Remove(fifoPath)
	if err := syscall.Mkfifo(fifoPath, 0600); err != nil {
		_, _ = logger.Write([]byte(fmt.Sprintf("[ERROR] Failed to create fifo: %v\n", err)))
		_ = logger.Close()
		return err
	}

	cols, rows := defaultCols, defaultRows
	sm.mu.Lock()
	if sz, ok := sm.sizes[id]; ok {
		cols, rows = sz.cols, sz.rows
	}
	sm.mu.Unlock()

	fail := func(err error) error {
		_, _ = logger.Write([]byte(fmt.Sprintf("[ERROR] Failed to start process: %v\n", err)))
		sm.killSession(sock)
		sm.removeSessionFiles(id)
		_ = logger.Close()
		return err
	}

	cmd := sm.tmuxCmd(sock, "new-session", "-d", "-s", tmuxSessionName,
		"-c", workDir, "-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows), command)
	cmd.Env = os.Environ()
	if out, err := cmd.CombinedOutput(); err != nil {
		return fail(fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out))))
	}

	// status off：无状态栏；remain-on-exit：进程退出后保留 pane 以便读取退出码；
	// window-size manual：尺寸完全由 resize-window 控制
	opts := sm.tmuxCmd(sock, "set-option", "-t", tmuxSessionName, "status", "off", ";",
		"set-window-option", "-t", tmuxSessionName, "remain-on-exit", "on", ";",
		"set-window-option", "-t", tmuxSessionName, "window-size", "manual")
	if out, err := opts.CombinedOutput(); err != nil {
		return fail(fmt.Errorf("%v: %s", err, strings.TrimSpace(string(out))))
	}

	info, err := sm.queryPane(sock)
	if err != nil {
		return fail(err)
	}
	if err := sm.openPipe(sock, fifoPath); err != nil {
		// 立即退出的脚本可能在查询与开管道之间死亡：pane 已死则无输出可接，
		// 跳过管道，由 monitorSession 读取退出码并清理
		if latest, qerr := sm.queryPane(sock); qerr != nil || !latest.dead {
			return fail(err)
		}
	}
	// O_RDWR 打开 FIFO 不会阻塞，也不依赖 cat 的打开顺序
	f, err := os.OpenFile(fifoPath, os.O_RDWR, 0600)
	if err != nil {
		return fail(err)
	}

	session := &scriptSession{
		panePID:  info.pid,
		fifo:     f,
		logger:   logger,
		sockPath: sock,
		fifoPath: fifoPath,
	}
	sm.mu.Lock()
	sm.sessions[id] = session
	sm.mu.Unlock()

	go sm.consumeSession(id, session)
	go sm.monitorSession(id, session)
	return nil
}

// consumeSession 消费 FIFO 中的原始程序输出：写日志并广播给订阅者。
// 会话清理由 finalize 统一负责（once 保证只执行一次）。
func (sm *ScreenManager) consumeSession(id string, session *scriptSession) {
	buf := make([]byte, 32*1024)
	for {
		n, err := session.fifo.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			_, _ = session.logger.Write(chunk)
			sm.mu.Lock()
			subs := sm.subs[id]
			for ch := range subs {
				select {
				case ch <- append([]byte(nil), chunk...):
				default:
				}
			}
			sm.mu.Unlock()
		}
		if err != nil {
			sm.finalize(id, session, "\n[SYSTEM] Terminal stream closed\n")
			return
		}
	}
}

// monitorSession 轮询 pane 状态，进程退出后读取退出码并清理会话。
func (sm *ScreenManager) monitorSession(id string, session *scriptSession) {
	ticker := time.NewTicker(500 * time.Millisecond)
	defer ticker.Stop()
	for range ticker.C {
		// 会话已被放弃（如测试模拟管理器死亡）时直接退出，不得清理他人会话
		sm.mu.Lock()
		owned := sm.sessions[id] == session
		sm.mu.Unlock()
		if !owned {
			return
		}
		info, err := sm.queryPane(session.sockPath)
		if err != nil {
			sm.finalize(id, session, "\n[SYSTEM] tmux session lost\n")
			return
		}
		if info.dead {
			msg := "\n[SYSTEM] Process exited normally\n"
			if info.status != 0 {
				msg = fmt.Sprintf("\n[SYSTEM] Process exited with error: exit status %d\n", info.status)
			}
			sm.finalize(id, session, msg)
			return
		}
	}
}

func (sm *ScreenManager) finalize(id string, session *scriptSession, msg string) {
	session.once.Do(func() {
		// 只清理自己仍持有的会话：被放弃的旧会话（管理器换代）不得误杀新会话
		sm.mu.Lock()
		owned := sm.sessions[id] == session
		sm.mu.Unlock()
		if !owned {
			return
		}
		_, _ = session.logger.Write([]byte(msg))
		sm.killSession(session.sockPath)
		_ = session.fifo.Close()
		sm.removeSessionFiles(id)
		_ = session.logger.Close()
		sm.mu.Lock()
		if sm.sessions[id] == session {
			delete(sm.sessions, id)
		}
		sm.mu.Unlock()
	})
}

func (sm *ScreenManager) closeSessions() {
	sm.mu.Lock()
	sessions := make(map[string]*scriptSession, len(sm.sessions))
	for id, session := range sm.sessions {
		sessions[id] = session
	}
	sm.mu.Unlock()

	for id, session := range sessions {
		sm.finalize(id, session, "\n[SYSTEM] Tinyvisor container shutting down\n")
	}
}

func (sm *ScreenManager) signal(id string, sig syscall.Signal) error {
	sm.mu.Lock()
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return ErrSessionNotFound
	}
	// panePID<=0：pane 已死（kill(0,...) 会波及整个进程组，绝不允许）；
	// ESRCH：进程已退出但 monitor 尚未清理。两者都视为幂等成功
	if session.panePID <= 0 {
		return nil
	}
	if err := syscall.Kill(session.panePID, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

func (sm *ScreenManager) Stop(id string) error {
	return sm.signal(id, syscall.SIGTERM)
}

func (sm *ScreenManager) Kill(id string) error {
	return sm.signal(id, syscall.SIGKILL)
}

func (sm *ScreenManager) SendInput(id string, data []byte) error {
	sm.mu.Lock()
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return ErrSessionNotFound
	}
	if len(data) == 0 {
		return nil
	}
	args := []string{"send-keys", "-t", tmuxPaneTarget, "-H"}
	for _, b := range data {
		args = append(args, fmt.Sprintf("%02x", b))
	}
	if out, err := sm.tmuxCmd(session.sockPath, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("send-keys failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (sm *ScreenManager) Resize(id string, cols, rows int) error {
	sm.mu.Lock()
	sm.sizes[id] = winsize{cols: cols, rows: rows}
	session, ok := sm.sessions[id]
	sm.mu.Unlock()
	if !ok {
		return nil
	}
	if out, err := sm.tmuxCmd(session.sockPath, "resize-window", "-t", tmuxSessionName,
		"-x", strconv.Itoa(cols), "-y", strconv.Itoa(rows)).CombinedOutput(); err != nil {
		return fmt.Errorf("resize-window failed: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (sm *ScreenManager) IsRunning(id string) (bool, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	_, ok := sm.sessions[id]
	return ok, nil
}

func (sm *ScreenManager) GetPID(id string) (int, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	session, ok := sm.sessions[id]
	if !ok {
		return 0, fmt.Errorf("session not found")
	}
	return session.panePID, nil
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
	if sm.subs[id] != nil {
		delete(sm.subs[id], sub)
		if len(sm.subs[id]) == 0 {
			delete(sm.subs, id)
			delete(sm.sizes, id)
		}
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

// GetRawLogs returns the last maxBytes of the log file as raw bytes (no line splitting).
func (sm *ScreenManager) GetRawLogs(id string, maxBytes int64) ([]byte, error) {
	logPath := filepath.Join(sm.LogDir, id+".log")
	f, err := os.Open(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return []byte{}, nil
		}
		return nil, err
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	if size > maxBytes {
		if _, err := f.Seek(size-maxBytes, io.SeekStart); err != nil {
			return nil, err
		}
	}
	return io.ReadAll(f)
}
