package api

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/service"
)

// BotRuntimeStatus 是 Bot 子进程的真实运行状态。
// 注意：它与 bot_configs 表里的 enabled 配置位是两回事——
// enabled 决定"允许不允许下单"，Running 决定"进程是否真的在跑"。
type BotRuntimeStatus struct {
	BotID       string   `json:"bot_id"`
	Running     bool     `json:"running"`
	PID         int      `json:"pid,omitempty"`
	StartedAt   string   `json:"started_at,omitempty"`
	Mode        string   `json:"mode,omitempty"`
	Logs        []string `json:"logs,omitempty"`
	ResetStates int      `json:"reset_states,omitempty"`
	LastError   string   `json:"last_error,omitempty"`
}

type logRing struct {
	mu    sync.Mutex
	lines []string
	cap   int
}

func newLogRing(capacity int) *logRing { return &logRing{cap: capacity} }

func (l *logRing) append(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, s)
	if len(l.lines) > l.cap {
		l.lines = l.lines[len(l.lines)-l.cap:]
	}
}

func (l *logRing) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, len(l.lines))
	copy(out, l.lines)
	return out
}

type botProcess struct {
	cmd       *exec.Cmd
	startedAt time.Time
	logs      *logRing
	waitCh    chan struct{}
	once      sync.Once
	exitErr   string
}

func (bp *botProcess) isAlive() bool {
	select {
	case <-bp.waitCh:
		return false
	default:
		return true
	}
}

func (bp *botProcess) status(botID, mode string) BotRuntimeStatus {
	bp.once.Do(func() {}) // 保证读取安全
	st := BotRuntimeStatus{
		BotID:     botID,
		Running:   bp.isAlive(),
		StartedAt: bp.startedAt.Format(time.RFC3339),
		Mode:      mode,
		Logs:      bp.logs.snapshot(),
	}
	if bp.isAlive() && bp.cmd.Process != nil {
		st.PID = bp.cmd.Process.Pid
	} else {
		st.LastError = bp.exitErr
	}
	return st
}

// BotProcessManager 负责拉起/停止每个 Bot 的真实子进程，并记录最近日志。
// 进程状态保存在内存中：API 重启后运行中的 Bot 会被一并结束（演示期可接受）。
type BotProcessManager struct {
	mu      sync.Mutex
	bots    map[string]*botProcess
	botsDir string
	mode    string
}

func NewBotProcessManager(botsDir, mode string) *BotProcessManager {
	if strings.TrimSpace(mode) == "" {
		mode = "run"
	}
	return &BotProcessManager{bots: map[string]*botProcess{}, botsDir: botsDir, mode: mode}
}

func resolveBotsDir() string {
	if v := strings.TrimSpace(os.Getenv("FELIX_BOTS_DIR")); v != "" {
		return v
	}
	if wd, err := os.Getwd(); err == nil {
		dir := wd
		for i := 0; i < 6; i++ {
			for _, cand := range []string{
				filepath.Join(dir, "felix-perp-bots"),
				filepath.Join(dir, "..", "felix-perp-bots"),
			} {
				if info, err := os.Stat(cand); err == nil && info.IsDir() {
					if _, err := os.Stat(filepath.Join(cand, "go.mod")); err == nil {
						return filepath.Clean(cand)
					}
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return "felix-perp-bots"
}

func (m *BotProcessManager) botStatusOrStop(botID string) BotRuntimeStatus {
	botID = strings.ToUpper(strings.TrimSpace(botID))
	m.mu.Lock()
	bp, ok := m.bots[botID]
	m.mu.Unlock()
	if !ok {
		return BotRuntimeStatus{BotID: botID, Running: false, Mode: m.mode}
	}
	return bp.status(botID, m.mode)
}

// Status 返回 Bot 子进程实时状态。
func (m *BotProcessManager) Status(botID string) BotRuntimeStatus {
	return m.botStatusOrStop(botID)
}

// Start 启动 Bot 子进程。语义是「重启」而非幂等返回：
//   - 若已有实例在跑，先结束它（同一 Bot 不能有两个实例争同一把 flock）；
//   - 清掉该 Bot 的 trigger-state-*.json 终态票据，让新进程从 IDLE 重新武装；
//   - 再拉起新进程。
//
// 这样前端/AI 只需要一个「启动」动作，就能让已经成交过（SUBMITTED/COMPLETED）的
// Bot 再跑一轮，不必让用户手动删状态文件。
//
// 代价：清票据会跳过 reconcile 对在途订单的追踪，残留挂单也不会自动撤销。
func (m *BotProcessManager) Start(botID string) (BotRuntimeStatus, error) {
	botID = strings.ToUpper(strings.TrimSpace(botID))
	if _, ok := service.BotIDSet[botID]; !ok {
		return BotRuntimeStatus{}, fmt.Errorf("invalid bot id %q (must be W/X/Y/Z)", botID)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if bp, ok := m.bots[botID]; ok {
		terminate(bp)
		delete(m.bots, botID)
	}
	cleared := m.clearTriggerStates(botID)
	cfgRel := filepath.Join("config", ".env.bot-"+strings.ToLower(botID))
	if _, err := os.Stat(filepath.Join(m.botsDir, cfgRel)); err != nil {
		return BotRuntimeStatus{}, fmt.Errorf("bot config not found: %s", filepath.Join(m.botsDir, cfgRel))
	}
	var cmd *exec.Cmd
	if bin := strings.TrimSpace(os.Getenv("FELIX_BOT_BIN")); bin != "" {
		cmd = exec.Command(bin, "-config", cfgRel, "-mode", m.mode, "-yes")
	} else {
		cmd = exec.Command("go", "run", "./cmd/bot", "-config", cfgRel, "-mode", m.mode, "-yes")
	}
	cmd.Dir = m.botsDir
	// 用独立进程组，停止时能一并结束 `go run` 派生的 bot 子进程。
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	ring := newLogRing(80)
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		return BotRuntimeStatus{}, fmt.Errorf("start bot %s: %w", botID, err)
	}
	bp := &botProcess{cmd: cmd, startedAt: time.Now(), logs: ring, waitCh: make(chan struct{})}
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			ring.append(sc.Text())
		}
	}()
	go func() {
		err := cmd.Wait()
		_ = pw.Close()
		if err != nil {
			bp.exitErr = err.Error()
		}
		close(bp.waitCh)
	}()
	m.bots[botID] = bp
	st := bp.status(botID, m.mode)
	st.ResetStates = cleared
	return st, nil
}

// Stop 终止 Bot 子进程并清理状态。
func (m *BotProcessManager) Stop(botID string) (BotRuntimeStatus, error) {
	botID = strings.ToUpper(strings.TrimSpace(botID))
	if _, ok := service.BotIDSet[botID]; !ok {
		return BotRuntimeStatus{}, fmt.Errorf("invalid bot id %q (must be W/X/Y/Z)", botID)
	}
	m.mu.Lock()
	bp, ok := m.bots[botID]
	if ok {
		delete(m.bots, botID)
	}
	m.mu.Unlock()
	if !ok {
		return BotRuntimeStatus{BotID: botID, Running: false, Mode: m.mode}, nil
	}
	terminate(bp)
	return BotRuntimeStatus{BotID: botID, Running: false, Mode: m.mode, Logs: bp.logs.snapshot()}, nil
}

func (s *Server) botMgr() *BotProcessManager {
	if s.botProc == nil {
		s.botProc = NewBotProcessManager(resolveBotsDir(), "run")
	}
	return s.botProc
}

// syncBotEnabled 把配置里的总开关与进程启停保持一致（启动=打开，停止=关闭），
// 避免进程起来后读到 enabled=false 立即退出。尽力而为，失败不影响主流程。
func (s *Server) syncBotEnabled(ctx context.Context, botID string, enabled bool) {
	if s.bots == nil {
		return
	}
	cur, err := s.bots.Get(ctx, botID)
	if err != nil || cur == nil || cur.Enabled == enabled {
		return
	}
	cur.Enabled = enabled
	_, _ = s.bots.Upsert(ctx, botID, cur)
}

func (s *Server) handleStartBot(w http.ResponseWriter, r *http.Request) {
	botID := strings.TrimSpace(r.PathValue("id"))
	if botID == "" {
		http.Error(w, "bot id required", http.StatusBadRequest)
		return
	}
	s.syncBotEnabled(r.Context(), strings.ToUpper(botID), true)
	st, err := s.botMgr().Start(botID)
	if err != nil {
		code := http.StatusBadRequest
		if strings.Contains(err.Error(), "config not found") {
			code = http.StatusNotFound
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(st)
}

func (s *Server) handleStopBot(w http.ResponseWriter, r *http.Request) {
	botID := strings.TrimSpace(r.PathValue("id"))
	if botID == "" {
		http.Error(w, "bot id required", http.StatusBadRequest)
		return
	}
	st, err := s.botMgr().Stop(botID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.syncBotEnabled(r.Context(), strings.ToUpper(botID), false)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(st)
}

func (s *Server) handleBotStatus(w http.ResponseWriter, r *http.Request) {
	botID := strings.TrimSpace(r.PathValue("id"))
	if botID == "" {
		http.Error(w, "bot id required", http.StatusBadRequest)
		return
	}
	st := s.botMgr().Status(botID)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(st)
}

// terminate 结束一个 Bot 子进程：先对进程组发 SIGTERM，宽限 3 秒后 SIGKILL。
// 幂等：进程已退出时直接返回。
func terminate(bp *botProcess) {
	if bp == nil || !bp.isAlive() || bp.cmd == nil || bp.cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-bp.cmd.Process.Pid, syscall.SIGTERM)
	select {
	case <-bp.waitCh:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-bp.cmd.Process.Pid, syscall.SIGKILL)
		<-bp.waitCh
	}
}

// clearTriggerStates 删除该 Bot 的触发状态票据，返回删除的文件数。
// 触发单一旦进入 SUBMITTED/COMPLETED/FAILED 即为终态，进程重启也不会再武装；
// 启动前清掉票据，等价于把该 Bot 重置回 IDLE。
func (m *BotProcessManager) clearTriggerStates(botID string) int {
	pattern := filepath.Join(m.botsDir, "logs", "trigger-state-"+strings.ToLower(botID)+"-*.json")
	paths, err := filepath.Glob(pattern)
	if err != nil {
		return 0
	}
	n := 0
	for _, path := range paths {
		if err := os.Remove(path); err == nil {
			n++
		}
	}
	return n
}
