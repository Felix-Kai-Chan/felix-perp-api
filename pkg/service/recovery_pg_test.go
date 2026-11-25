package service

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
)

// 为恢复测试构造真实依赖：仓储、撤单端口、Margin、Store。
func recoveryDeps(t *testing.T, e *execEnv) *RecoveryCoordinator {
	t.Helper()
	repo := NewPGOrderRepository(e.db)
	cancel := NewCancelPort(e.st, e.ob, repo, e.mgr)
	return NewRecoveryCoordinator(e.db, repo, e.st, cancel, e.mgr, e.st)
}

func TestRecoveryPG_FullCycleIdempotent(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	maker, taker := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, maker, execTestFund)
	e.fund(t, taker, execTestFund)
	makerID := e.id("rec-full-maker")
	takerID := e.id("rec-full-taker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("taker: %v", err)
	}

	coord := recoveryDeps(t, e)
	for i := 0; i < 3; i++ {
		report, err := coord.Recover(context.Background())
		if err != nil {
			t.Fatalf("recover %d: %v", i, err)
		}
		if report.ClaimedOrders != 0 || report.UncertainClaims != 0 || report.RolledBackClaims != 0 {
			t.Fatalf("recover %d unexpected report: %+v", i, report)
		}
		if !coord.Recovered() {
			t.Fatal("recovered flag must be true after first run")
		}
	}

	// 终态不得被恢复覆盖。
	if st, f, _ := e.orderRow(t, takerID); st != OrderStatusFilled || f != "100" {
		t.Fatalf("taker must stay FILLED 100, got %s/%s", st, f)
	}
	if st, f, _ := e.orderRow(t, makerID); st != OrderStatusFilled || f != "100" {
		t.Fatalf("maker must be FILLED 100 after full consumption, got %s/%s", st, f)
	}
}

func TestRecoveryPG_SuccessOpensWriteEntry(t *testing.T) {
	e := newExecEnv(t)
	coord := recoveryDeps(t, e)
	if _, err := coord.Recover(context.Background()); err != nil {
		t.Fatalf("successful recovery: %v", err)
	}
	if !coord.Recovered() {
		t.Fatal("successful recovery must mark the coordinator recovered")
	}

	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	id := e.id("recovery-open")
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 10, 1))
	if err != nil {
		t.Fatalf("write entry after successful recovery: %v", err)
	}
	if res.Status != "OPEN" {
		t.Fatalf("write entry after successful recovery must be OPEN, got %+v", res)
	}
}

func TestRecoveryPG_HaltRecoveryReopensWriteEntry(t *testing.T) {
	e := newExecEnv(t)
	e.st.Halt("test recovery halt")
	if !e.st.IsHalted() {
		t.Fatal("store must be halted before recovery")
	}
	if err := e.st.Recover(context.Background()); err != nil {
		t.Fatalf("store recovery: %v", err)
	}
	if e.st.IsHalted() {
		t.Fatal("successful store recovery must clear Halt")
	}

	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	id := e.id("halt-reopened")
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 10, 1))
	if err != nil {
		t.Fatalf("write entry after Halt recovery: %v", err)
	}
	if res.Status != "OPEN" {
		t.Fatalf("write entry after Halt recovery must be OPEN, got %+v", res)
	}
}

func TestRecoveryPG_ClaimedNoSideEffectsRolledBack(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	maker := execAddr(key)
	id := e.id("claim-rollback")

	// 模拟崩溃前遗留的空 Claim：仅有订单行，无成交、无预留、未入簿。
	if _, err := e.db.ExecContext(context.Background(), `
		INSERT INTO orders (id, user_addr, side, price, qty, status, expiry, original_qty, filled_qty)
		VALUES ($1,$2,'buy',$3,$4,'CLAIMED',4102444800,$4,0)`, id, maker.Hex(), execTestPrice, 100); err != nil {
		t.Fatalf("insert claimed: %v", err)
	}
	if _, err := e.db.ExecContext(context.Background(), `
		INSERT INTO order_signatures (id, maker, taker, base_token, quote_token, is_long, price, qty, nonce, expiry, fee_rate, signature)
		VALUES ($1,$2,$3,$4,$5,true,$6,$7,$8,4102444800,$9,$10)`,
		id, maker.Hex(), "0x0000000000000000000000000000000000000000",
		formalBaseToken.Hex(), formalQuoteTok.Hex(),
		big.NewInt(execTestPrice).String(), "100", "1", "0", "0x"); err != nil {
		t.Fatalf("insert signature: %v", err)
	}

	coord := recoveryDeps(t, e)
	report, err := coord.Recover(context.Background())
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if report.RolledBackClaims != 1 || report.ClaimedOrders != 1 {
		t.Fatalf("expected 1 rollback, got %+v", report)
	}
	if e.orderIDExists(t, id) {
		t.Fatal("no-side-effect CLAIMED order must be rolled back")
	}
}

func TestRecoveryPG_ClaimedInBookFinalizedOpen(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	maker := execAddr(key)
	id := e.id("claim-inbook")

	if _, err := e.db.ExecContext(context.Background(), `
		INSERT INTO orders (id, user_addr, side, price, qty, status, expiry, original_qty, filled_qty)
		VALUES ($1,$2,'buy',$3,$4,'CLAIMED',4102444800,$4,0)`, id, maker.Hex(), execTestPrice, 100); err != nil {
		t.Fatalf("insert claimed: %v", err)
	}
	if err := e.ob.AddOrder(&types.Order{
		ID:     id,
		User:   maker,
		Symbol: types.DefaultSymbol,
		Side:   types.SideBuy,
		Price:  big.NewInt(execTestPrice),
		Qty:    big.NewInt(100),
		Expiry: 4102444800,
		TIF:    types.TimeInForceGTC,
		Status: types.StatusOpen,
	}); err != nil {
		t.Fatalf("add order to book: %v", err)
	}

	coord := recoveryDeps(t, e)
	report, err := coord.Recover(context.Background())
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if report.FinalizedOrders != 1 {
		t.Fatalf("expected 1 finalized OPEN, got %+v", report)
	}
	if st, f, _ := e.orderRow(t, id); st != OrderStatusOpen || f != "0" {
		t.Fatalf("in-book CLAIMED must finalize OPEN, got %s/%s", st, f)
	}
	if _, ok := e.ob.GetOrder(id); !ok {
		t.Fatal("order must remain resting in book")
	}
}

func TestRecoveryPG_ClaimedWithReserveUncertain(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	maker := execAddr(key)
	e.fund(t, maker, execTestFund)
	id := e.id("claim-uncertain")

	if _, err := e.db.ExecContext(context.Background(), `
		INSERT INTO orders (id, user_addr, side, price, qty, status, expiry, original_qty, filled_qty)
		VALUES ($1,$2,'buy',$3,$4,'CLAIMED',4102444800,$4,0)`, id, maker.Hex(), execTestPrice, 100); err != nil {
		t.Fatalf("insert claimed: %v", err)
	}
	if err := e.mgr.Reserve(context.Background(), maker.Hex(), id, margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100)), big.NewInt(100), margin.IdemReserve); err != nil {
		t.Fatalf("reserve: %v", err)
	}

	coord := recoveryDeps(t, e)
	report, err := coord.Recover(context.Background())
	if err == nil {
		t.Fatal("uncertain CLAIMED must fail-closed: recovery must return error and not open trading entry")
	}
	if !errors.Is(err, ErrExecutionUncertain) {
		t.Fatalf("want ErrExecutionUncertain, got %v", err)
	}
	if report.UncertainClaims != 1 {
		t.Fatalf("expected 1 uncertain claim, got %+v", report)
	}
	if coord.Recovered() {
		t.Fatal("recovered flag must stay false when uncertain claims exist; trading entry stays closed")
	}
	if st, _, _ := e.orderRow(t, id); st != OrderStatusClaimed {
		t.Fatalf("uncertain CLAIMED must stay CLAIMED, got %s", st)
	}
	// 不得盲目释放保证金。
	if st, reserved := e.reservationStatus(t, id); st != "OPEN" || reserved != margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100)).String() {
		t.Fatalf("reservation must remain OPEN, got %s/%s", st, reserved)
	}
}

func TestRecoveryPG_CancelReleasePendingAcrossRestart(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	maker := execAddr(key)
	id := e.id("cancel-pending")
	e.fund(t, maker, execTestFund)

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("place: %v", err)
	}
	// 模拟：撤单事件已持久化为 CANCELLED，已出簿，但 Margin Release 未完成（崩溃点）。
	if _, err := e.db.ExecContext(context.Background(), `UPDATE orders SET status='CANCELLED' WHERE id=$1`, id); err != nil {
		t.Fatalf("mark cancelled: %v", err)
	}
	e.ob.CancelOrder(id)

	coord := recoveryDeps(t, e)
	report, err := coord.Recover(context.Background())
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if report.CancelReleasePending != 1 || report.CancelReleaseDone != 1 {
		t.Fatalf("expected 1 cancel release pending/done, got %+v", report)
	}
	st, f, _ := e.orderRow(t, id)
	if st != OrderStatusCancelled || f != "0" {
		t.Fatalf("cancel fact must be preserved, got %s/%s", st, f)
	}
	if acc := e.balance(t, maker); acc.OrderReserved.Sign() != 0 {
		t.Fatalf("orderReserved must be released after cancel, got %s", acc.OrderReserved)
	}
	if st2, reserved := e.reservationStatus(t, id); st2 != "CLOSED" || reserved != "0" {
		t.Fatalf("reservation must be CLOSED/0, got %s/%s", st2, reserved)
	}

	// 重复恢复不重复记账。
	report2, err := coord.Recover(context.Background())
	if err != nil {
		t.Fatalf("second recover: %v", err)
	}
	if report2.CancelReleasePending != 0 {
		t.Fatalf("repeat recovery must find no pending release, got %d", report2.CancelReleasePending)
	}
	if n := e.releaseLedgerCount(t, id); n != 1 {
		t.Fatalf("release ledger must have exactly 1 row, got %d", n)
	}
}

func TestRecoveryPG_ClaimedWithFillReFinalized(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	makerAddr, takerAddr := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, makerAddr, execTestFund)
	e.fund(t, takerAddr, execTestFund)
	takerID := e.id("claim-refill")
	makerID := e.id("claim-rmaker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("taker: %v", err)
	}
	// 模拟崩溃前 FinalizeClaim 未执行：将已成交订单状态退回 CLAIMED，保留 Fill 事实。
	if _, err := e.db.ExecContext(context.Background(), `UPDATE orders SET status='CLAIMED' WHERE id=$1`, takerID); err != nil {
		t.Fatalf("retake claimed: %v", err)
	}

	coord := recoveryDeps(t, e)
	report, err := coord.Recover(context.Background())
	if err != nil {
		t.Fatalf("recover: %v", err)
	}
	if report.FinalizedOrders != 1 {
		t.Fatalf("expected 1 re-finalized FILLED, got %+v", report)
	}
	if st, f, _ := e.orderRow(t, takerID); st != OrderStatusFilled || f != "100" {
		t.Fatalf("taker must be re-finalized FILLED 100, got %s/%s", st, f)
	}
	// 不得重新撮合或重复产生 Fill。
	if e.fillCount(t, takerID) != 1 {
		t.Fatalf("fill must not be duplicated, count=%d", e.fillCount(t, takerID))
	}
	// Position/Margin 已随 Store.OnMatch 一并应用，不得重复迁移。
	wantMargin := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))
	if acc := e.balance(t, takerAddr); acc.PositionReserved.Cmp(wantMargin) != 0 || acc.OrderReserved.Sign() != 0 {
		t.Fatalf("margin migrated once: positionReserved=%s orderReserved=%s", acc.PositionReserved, acc.OrderReserved)
	}
}

func TestRecoveryPG_PositionNotAppliedIsDetectedAndRecovered(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	e.fund(t, execAddr(makerKey), execTestFund)
	e.fund(t, execAddr(takerKey), execTestFund)
	takerAddr := execAddr(takerKey)
	takerID := e.id("posrec-taker")

	// maker 先挂单（无撮合，不触发持仓投影）。
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, e.id("posrec-maker"), false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	// taker 触发撮合 → 持仓投影失败。
	e.st.SetApplyFailHook(func(user string) error {
		return errors.New("injected position failure")
	})
	_, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 1))
	if err == nil {
		t.Fatal("position failure must surface as error for taker")
	}
	e.st.SetApplyFailHook(nil)

	// Fill 必须被保留，持仓尚未投影。
	stats, serr := NewResultCoordinator(e.st, NewOrderQueryService(e.db)).OrderFillState(context.Background(), takerID)
	if serr != nil || stats.FillCount != 1 || stats.AppliedCount != 0 {
		t.Fatalf("fill must be preserved and position not yet applied: %+v err=%v", stats, serr)
	}

	coord := recoveryDeps(t, e)
	if _, err := coord.Recover(context.Background()); err != nil {
		t.Fatalf("recover positions: %v", err)
	}
	after, err := NewResultCoordinator(e.st, NewOrderQueryService(e.db)).OrderFillState(context.Background(), takerID)
	if err != nil {
		t.Fatalf("fill state after recover: %v", err)
	}
	if after.AppliedCount != 1 || after.FillCount != 1 {
		t.Fatalf("recovery must apply pending fill once: %+v", after)
	}
	var side, qty string
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT side, qty::text FROM positions WHERE user_addr=$1`, takerAddr.Hex()).Scan(&side, &qty); err != nil {
		t.Fatalf("position: %v", err)
	}
	if side != "LONG" || qty != "100" {
		t.Fatalf("taker position must be LONG 100, got %s/%s", side, qty)
	}
}
