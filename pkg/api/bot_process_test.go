package api

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/service"
)

func TestBotProcessStartStop(t *testing.T) {
	dir := t.TempDir()
	cfgDir := filepath.Join(dir, "config")
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, ".env.bot-w"), []byte("BOT_NAME=W\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "fakebot.sh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\necho fake-bot-started\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FELIX_BOT_BIN", bin)

	m := NewBotProcessManager(dir, "run")
	st, err := m.Start("w")
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !st.Running || st.PID == 0 {
		t.Fatalf("expected running with pid, got %+v", st)
	}

	// 幂等：重复启动不新建进程
	st2, err := m.Start("W")
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if !st2.Running || st2.PID != st.PID {
		t.Fatalf("expected same running pid, got %+v vs %+v", st2, st)
	}

	// 日志可读
	saw := false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range m.Status("W").Logs {
			if line == "fake-bot-started" {
				saw = true
			}
		}
		if saw {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !saw {
		t.Fatalf("expected log line, got %v", m.Status("W").Logs)
	}

	st3, err := m.Stop("W")
	if err != nil {
		t.Fatalf("stop: %v", err)
	}
	if st3.Running {
		t.Fatalf("expected stopped, got %+v", st3)
	}
	if got := m.Status("W"); got.Running {
		t.Fatalf("expected not running after stop, got %+v", got)
	}

	if _, err := m.Start("Q"); err == nil {
		t.Fatal("expected error for invalid bot id")
	}
	if _, err := m.Start("X"); err == nil {
		t.Fatal("expected error for missing config")
	}
}

func TestBotProcessStatusNeverStarted(t *testing.T) {
	m := NewBotProcessManager(t.TempDir(), "run")
	st := m.Status("Y")
	if st.Running {
		t.Fatalf("expected not running, got %+v", st)
	}
}

type fakeBotStore struct{ cfg *service.BotConfig }

func (f *fakeBotStore) Get(ctx context.Context, botID string) (*service.BotConfig, error) {
	if f.cfg == nil {
		return nil, sql.ErrNoRows
	}
	c := *f.cfg
	return &c, nil
}

func (f *fakeBotStore) List(ctx context.Context) ([]*service.BotConfig, error) {
	if f.cfg == nil {
		return nil, nil
	}
	return []*service.BotConfig{f.cfg}, nil
}

func (f *fakeBotStore) Upsert(ctx context.Context, botID string, bc *service.BotConfig) (*service.BotConfig, error) {
	f.cfg = bc
	return bc, nil
}

func TestSyncBotEnabledOnStartStop(t *testing.T) {
	store := &fakeBotStore{cfg: &service.BotConfig{BotID: "W", Enabled: false}}
	s := &Server{bots: store}
	s.syncBotEnabled(context.Background(), "W", true)
	if store.cfg == nil || !store.cfg.Enabled {
		t.Fatalf("expected enabled=true after start, got %+v", store.cfg)
	}
	s.syncBotEnabled(context.Background(), "W", false)
	if store.cfg.Enabled {
		t.Fatalf("expected enabled=false after stop, got %+v", store.cfg)
	}
}
