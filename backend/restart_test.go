package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestApp 在临时目录里构造一个不启动 HTTP 服务、可供测试直接驱动
// 的 App（与真实部署相同的 newApp 装配路径）。
func newTestApp(t *testing.T) *App {
	t.Helper()
	base := t.TempDir()
	storePath := filepath.Join(base, "scripts.json")
	if err := os.WriteFile(storePath, []byte(`{"scripts":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	scriptFiles := filepath.Join(base, "scripts")
	if err := os.MkdirAll(scriptFiles, 0o755); err != nil {
		t.Fatal(err)
	}
	app, err := newApp(Config{Name: "test", APIKey: "test-key"}, storePath, scriptFiles)
	if err != nil {
		t.Fatal(err)
	}
	return app
}

// startCrashing 启动一个立即非零退出的脚本（模拟崩溃），并等待会话被
// consumeSession 清理（进程退出后立即发生，早于观察循环的状态翻转）。
func startCrashing(t *testing.T, app *App, name string) string {
	t.Helper()
	view, err := app.createScript(ScriptPayload{
		Name:          name,
		WorkDir:       t.TempDir(),
		Content:       "exit 1",
		RestartPolicy: RestartNever,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.startScript(view.ID); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		running, _ := app.screenMgr.ListRunning()
		if len(running) == 0 {
			return view.ID
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("crashed session was not cleaned up")
	return ""
}

// TestRestartByNameAfterCrashSessionGone 是崩溃后状态的核心回归：
// 进程崩溃后会话立即被清理，而状态要等观察循环下一拍（2s）才翻转。
// 这个窗口内按名重启（编排器使用的路径）必须成功——旧实现在此报
// "session not found" 并拒绝重启。
func TestRestartByNameAfterCrashSessionGone(t *testing.T) {
	app := newTestApp(t)
	id := startCrashing(t, app, "crash")

	resolved, found := app.findIDByName("crash")
	if !found || resolved != id {
		t.Fatalf("findIDByName = %q, %v; want %q, true", resolved, found, id)
	}

	item, _ := app.getScript(id)
	t.Logf("status at restart: %s", item.Status)

	view, err := app.restartScript(resolved)
	if err != nil {
		t.Fatalf("restart after crash must succeed, got: %v", err)
	}
	if view.Status != "running" {
		t.Fatalf("status after restart = %q, want running", view.Status)
	}

	// 收尾：重启后的进程同样会立即退出，停止必须不报错（幂等）。
	if _, err := app.stopScript(id); err != nil {
		t.Fatalf("stop after restart: %v", err)
	}
	stopAndCleanup(t, app, id)
}

// TestRestartAfterCrashStatusStopped 覆盖崩溃后状态已翻转为 stopped 的
// 情形（观察循环先于重启请求到达）：重启同样必须成功。
func TestRestartAfterCrashStatusStopped(t *testing.T) {
	app := newTestApp(t)
	id := startCrashing(t, app, "crash2")

	// 状态必须在锁内读：getScript 返回活指针，锁外读字段与 watchProcess 的写竞争
	readStatus := func() string {
		app.mu.RLock()
		defer app.mu.RUnlock()
		if item, ok := app.scripts[id]; ok {
			return item.Status
		}
		return ""
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if readStatus() == "stopped" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if s := readStatus(); s != "stopped" {
		t.Fatalf("status did not flip to stopped in time: %s", s)
	}

	view, err := app.restartScript(id)
	if err != nil {
		t.Fatalf("restart after crash (stopped state) must succeed: %v", err)
	}
	if view.Status != "running" {
		t.Fatalf("status after restart = %q, want running", view.Status)
	}
	stopAndCleanup(t, app, id)
}

// TestStopAfterSessionGoneIsIdempotent 会话已被清理时，停止/强制结束
// 不得报错——目标状态（不在运行）已经达成。
func TestStopAfterSessionGoneIsIdempotent(t *testing.T) {
	app := newTestApp(t)
	id := startCrashing(t, app, "crash3")

	if _, err := app.stopScript(id); err != nil {
		t.Fatalf("stop on a crashed script must not error: %v", err)
	}
	if _, err := app.killScript(id); err != nil {
		t.Fatalf("kill on a crashed script must not error: %v", err)
	}
}

func receiveTerminalOutput(t *testing.T, sub <-chan []byte, contains string) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	var output strings.Builder
	for {
		select {
		case data, ok := <-sub:
			if !ok {
				t.Fatalf("terminal subscription closed before receiving %q; output so far: %q", contains, output.String())
			}
			output.Write(data)
			if strings.Contains(output.String(), contains) {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q; output so far: %q", contains, output.String())
		}
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", path)
}

// waitSessionGone 等待会话从管理器会话表移除。finalize 在 killSession 之后
// 才删表项，因此表项消失即保证 tmux server 已被杀。
func waitSessionGone(t *testing.T, sm *ScreenManager, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if running, _ := sm.IsRunning(id); !running {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("session %s not cleaned up in time", id)
}

// stopAndCleanup 杀掉脚本并等待会话清理完成。killScript 只发信号即返回，
// 若不等待，t.TempDir 会先删掉 socket 目录，随后 finalize 的 killSession
// 连不上 socket，tmux server 就泄漏成孤儿进程。
func stopAndCleanup(t *testing.T, app *App, id string) {
	t.Helper()
	_, _ = app.killScript(id)
	waitSessionGone(t, app.screenMgr, id)
}

// abandonSession 模拟管理器进程死亡：从会话表移除并关闭 FIFO（读者死亡），
// 但不杀 tmux 会话。旧管理器的 consume/monitor 协程随后因所有权检查自行退出。
func abandonSession(sm *ScreenManager, id string) {
	sm.mu.Lock()
	session := sm.sessions[id]
	delete(sm.sessions, id)
	sm.mu.Unlock()
	if session != nil {
		_ = session.fifo.Close()
	}
}

// TestSessionSurvivesManagerRestart 锁定 tmux 后端的核心能力：会话进程不挂在
// ScreenManager 下，新的管理器（模拟 Tinyvisor 重启）必须能接管存活会话，
// PID 不变、可继续注入输入并收到输出，Kill 后新旧管理器都收敛为停止。
func TestSessionSurvivesManagerRestart(t *testing.T) {
	app := newTestApp(t)
	workDir := t.TempDir()
	view, err := app.createScript(ScriptPayload{
		Name:          "adopt-across-restart",
		WorkDir:       workDir,
		Content:       "touch ready\nread line\necho \"GOT:$line\"\nexec sleep 30",
		RestartPolicy: RestartNever,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.startScript(view.ID); err != nil {
		t.Fatal(err)
	}
	defer stopAndCleanup(t, app, view.ID)
	waitForFile(t, filepath.Join(workDir, "ready"))

	oldPID, err := app.screenMgr.GetPID(view.ID)
	if err != nil {
		t.Fatalf("get old pid: %v", err)
	}

	// 模拟旧管理器进程死亡：否则新旧管理器同时读同一 FIFO 会互相抢输出
	abandonSession(app.screenMgr, view.ID)

	sm2, err := NewScreenManager(app.screenMgr.LogDir)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	running, err := sm2.IsRunning(view.ID)
	if err != nil || !running {
		t.Fatalf("adopted session not running: %v %v", running, err)
	}
	newPID, err := sm2.GetPID(view.ID)
	if err != nil || newPID != oldPID {
		t.Fatalf("pid changed across adoption: old=%d new=%d err=%v", oldPID, newPID, err)
	}
	if err := sm2.Start(view.ID, workDir, "bash "+app.scriptPath(view.ID)); err == nil {
		t.Fatal("duplicate start on adopted session must fail")
	}

	sub := make(chan []byte, 128)
	if err := sm2.Attach(view.ID, sub); err != nil {
		t.Fatalf("attach: %v", err)
	}
	defer sm2.Detach(view.ID, sub)
	if err := sm2.SendInput(view.ID, []byte("hello\n")); err != nil {
		t.Fatalf("send input via adopted session: %v", err)
	}
	receiveTerminalOutput(t, sub, "GOT:hello")

	if err := sm2.Kill(view.ID); err != nil {
		t.Fatalf("kill via adopted session: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		a, _ := sm2.IsRunning(view.ID)
		b, _ := app.screenMgr.IsRunning(view.ID)
		if !a && !b {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("managers did not converge to stopped after kill")
}

func TestTerminalSubscriptionSurvivesStart(t *testing.T) {
	app := newTestApp(t)
	view, err := app.createScript(ScriptPayload{
		Name:          "attach-before-start",
		WorkDir:       t.TempDir(),
		Content:       "echo STARTED_AFTER_ATTACH; exec sleep 30",
		RestartPolicy: RestartNever,
	})
	if err != nil {
		t.Fatal(err)
	}

	sub := make(chan []byte, 128)
	if err := app.screenMgr.Attach(view.ID, sub); err != nil {
		t.Fatalf("Attach while stopped: %v", err)
	}
	defer app.screenMgr.Detach(view.ID, sub)

	if _, err := app.startScript(view.ID); err != nil {
		t.Fatal(err)
	}
	defer stopAndCleanup(t, app, view.ID)

	receiveTerminalOutput(t, sub, "STARTED_AFTER_ATTACH")
}

func TestTerminalSubscriptionSurvivesRestart(t *testing.T) {
	app := newTestApp(t)
	workDir := t.TempDir()
	view, err := app.createScript(ScriptPayload{
		Name:    "attach-across-restart",
		WorkDir: workDir,
		Content: `if [ -f second-run ]; then
	echo SECOND_RUN
	exec sleep 30
fi
echo FIRST_RUN
touch first-ready
while [ ! -f release-first ]; do
	sleep 0.05
done`,
		RestartPolicy: RestartNever,
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := app.startScript(view.ID); err != nil {
		t.Fatal(err)
	}
	waitForFile(t, filepath.Join(workDir, "first-ready"))

	sub := make(chan []byte, 128)
	if err := app.screenMgr.Attach(view.ID, sub); err != nil {
		t.Fatalf("Attach while running: %v", err)
	}
	defer app.screenMgr.Detach(view.ID, sub)

	if err := os.WriteFile(filepath.Join(workDir, "release-first"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(10 * time.Second)
	for {
		app.mu.RLock()
		status := app.scripts[view.ID].Status
		app.mu.RUnlock()
		if status == "stopped" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first process did not transition to stopped")
		}
		time.Sleep(20 * time.Millisecond)
	}

	if err := os.WriteFile(filepath.Join(workDir, "second-run"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// 排空第一个进程退出前的输出，确保下面等待的是第二个进程写入的数据。
	for {
		select {
		case <-sub:
			continue
		default:
		}
		break
	}
	if _, err := app.startScript(view.ID); err != nil {
		t.Fatal(err)
	}
	defer stopAndCleanup(t, app, view.ID)

	receiveTerminalOutput(t, sub, "SECOND_RUN")
}

// TestOutputContinuityAcrossManagerRestart 锁定接管窗口不丢输出：脚本持续打印
// 递增序号，旧管理器死亡后留出一段无读者窗口，新管理器接管复用 FIFO，tmux
// 缓冲的输出必须续传——序号连续（至多容忍读者死亡瞬间在途的一个 chunk）。
func TestOutputContinuityAcrossManagerRestart(t *testing.T) {
	app := newTestApp(t)
	view, err := app.createScript(ScriptPayload{
		Name:          "output-continuity",
		WorkDir:       t.TempDir(),
		Content:       "i=0; while :; do i=$((i+1)); echo \"TICK $i\"; sleep 0.02; done",
		RestartPolicy: RestartNever,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.startScript(view.ID); err != nil {
		t.Fatal(err)
	}
	var sm2 *ScreenManager
	defer func() {
		if sm2 != nil {
			_ = sm2.Kill(view.ID)
			waitSessionGone(t, sm2, view.ID)
		}
		_, _ = app.killScript(view.ID)
		waitSessionGone(t, app.screenMgr, view.ID)
	}()

	// parseTicks 从累计输出中提取完整行的 TICK 序号（丢弃末尾不完整行）
	parseTicks := func(buf []byte) []int {
		var ticks []int
		lines := strings.Split(string(buf), "\n")
		for _, line := range lines[:len(lines)-1] {
			var n int
			if _, err := fmt.Sscanf(line, "TICK %d", &n); err == nil {
				ticks = append(ticks, n)
			}
		}
		return ticks
	}

	sub1 := make(chan []byte, 1024)
	if err := app.screenMgr.Attach(view.ID, sub1); err != nil {
		t.Fatalf("attach: %v", err)
	}
	var buf1 []byte
	lastSeen := 0
	deadline := time.After(10 * time.Second)
	for lastSeen < 10 {
		select {
		case data := <-sub1:
			buf1 = append(buf1, data...)
			if ticks := parseTicks(buf1); len(ticks) > 0 {
				lastSeen = ticks[len(ticks)-1]
			}
		case <-deadline:
			t.Fatalf("timed out waiting for TICK 10; lastSeen=%d", lastSeen)
		}
	}
	// 非阻塞排空已到达的输出后记录 lastSeen；脚本持续产出不可能静默，
	// 排空与 abandon 之间的在途 chunk 由下方 lastSeen+15 容忍覆盖
	for {
		select {
		case data := <-sub1:
			buf1 = append(buf1, data...)
		default:
			goto drained
		}
	}
drained:
	if ticks := parseTicks(buf1); len(ticks) > 0 {
		lastSeen = ticks[len(ticks)-1]
	}
	app.screenMgr.Detach(view.ID, sub1)

	abandonSession(app.screenMgr, view.ID)
	// 无读者窗口：约 50 个 tick 由 tmux 缓冲
	time.Sleep(1 * time.Second)

	sm2, err = NewScreenManager(app.screenMgr.LogDir)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	sub2 := make(chan []byte, 1024)
	if err := sm2.Attach(view.ID, sub2); err != nil {
		t.Fatalf("attach after adoption: %v", err)
	}
	defer sm2.Detach(view.ID, sub2)

	var buf2 []byte
	collectUntil := time.After(3 * time.Second)
	for {
		select {
		case data := <-sub2:
			buf2 = append(buf2, data...)
		case <-collectUntil:
			goto collected
		}
	}
collected:
	// 丢弃首尾可能不完整的行，只校验中间完整行
	lines := strings.Split(string(buf2), "\n")
	var ticks []int
	if len(lines) > 2 {
		for _, line := range lines[1 : len(lines)-1] {
			var n int
			if _, err := fmt.Sscanf(line, "TICK %d", &n); err != nil {
				t.Fatalf("unexpected output line %q", line)
			}
			ticks = append(ticks, n)
		}
	}
	if len(ticks) < 100 {
		t.Fatalf("expected >=100 ticks after adoption, got %d", len(ticks))
	}
	// 缓冲送达：首个 tick 不得跳过无读者窗口（容忍在途 chunk 的少量序号）
	if ticks[0] > lastSeen+15 {
		t.Fatalf("output gap across adoption: lastSeen=%d first=%d", lastSeen, ticks[0])
	}
	for i := 1; i < len(ticks); i++ {
		if ticks[i] != ticks[i-1]+1 {
			t.Fatalf("output not continuous: tick[%d]=%d after %d", i, ticks[i], ticks[i-1])
		}
	}
}
