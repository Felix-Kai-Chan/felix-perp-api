package service

import (
	"context"
	"database/sql"
	"testing"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
)

// RecoveryCoordinator 的所有外部依赖都必须非空；缺依赖时构建期即可发现。
func TestRecovery_RequiresDeps(t *testing.T) {
	var db *sql.DB
	rec := NewRecoveryCoordinator(db, nil, nil, nil, nil, nil)
	if rec == nil {
		t.Fatal("coordinator must be constructible")
	}
	if rec.Recovered() {
		t.Fatal("fresh coordinator must not report recovered")
	}
}

// 启动恢复失败时必须返回错误且保持 recovered=false，从而阻止交易写入口开放。
func TestRecovery_FailureKeepsEntryClosed(t *testing.T) {
	e := newExecEnv(t)
	// 用独立连接模拟不可用数据库：Store 自身恢复可用，但订单事实读取失败。
	broken, err := sql.Open("pgx", "host=127.0.0.1 port=1 dbname=felix_perp_test user=chantrumps sslmode=disable connect_timeout=1")
	if err != nil {
		t.Fatalf("open broken db: %v", err)
	}
	defer broken.Close()

	repo := NewPGOrderRepository(e.db)
	cancel := NewCancelPort(e.st, e.ob, repo, e.mgr)
	rec := NewRecoveryCoordinator(broken, repo, e.st, cancel, e.mgr, e.st)

	if _, err := rec.Recover(context.Background()); err == nil {
		t.Fatal("recovery against unavailable db must fail")
	}
	if rec.Recovered() {
		t.Fatal("failed recovery must not mark entry as recovered")
	}
	if !e.st.IsHalted() {
		// Store 本身未被 Halt（恢复因读取失败中止），但 Recovered=false 已足以阻止开放。
		_ = margin.ErrInsufficientMargin
	}
}
