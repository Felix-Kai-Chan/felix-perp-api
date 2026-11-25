package service

import (
	"context"
	"math/big"
	"testing"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/ethereum/go-ethereum/common"
)

// Stage 6A 一致性核对：用真实 PostgreSQL 验证 Order / Fill / Margin / Position / Ledger
// 与 Outbox 之间的关键不变量。这里只读断言，不改业务实现。

// ledgerKindsSum 汇总某用户指定 kind 的金额。
func (e *execEnv) ledgerKindsSum(t *testing.T, user string, kinds ...string) *big.Int {
	t.Helper()
	sum := big.NewInt(0)
	for _, k := range kinds {
		var s string
		if err := e.db.QueryRowContext(context.Background(),
			`SELECT COALESCE(SUM(amount),0)::text FROM margin_ledger WHERE user_addr=$1 AND kind=$2`,
			user, k).Scan(&s); err != nil {
			t.Fatalf("ledger sum %s/%s: %v", user, k, err)
		}
		v, ok := new(big.Int).SetString(s, 10)
		if !ok {
			t.Fatalf("ledger sum parse %q", s)
		}
		sum.Add(sum, v)
	}
	return sum
}

func (e *execEnv) openReservedSum(t *testing.T, user string) *big.Int {
	t.Helper()
	var s string
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(reserved_amount),0)::text FROM margin_reservations
		 WHERE user_addr=$1 AND status='OPEN'`, user).Scan(&s); err != nil {
		t.Fatalf("open reservation sum %s: %v", user, err)
	}
	v, _ := new(big.Int).SetString(s, 10)
	if v == nil {
		t.Fatalf("open reservation sum parse %q", s)
	}
	return v
}

func (e *execEnv) positionMarginSum(t *testing.T, user string) *big.Int {
	t.Helper()
	var s string
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(reserved_amount),0)::text FROM position_margin WHERE user_addr=$1`,
		user).Scan(&s); err != nil {
		t.Fatalf("position margin sum %s: %v", user, err)
	}
	v, _ := new(big.Int).SetString(s, 10)
	if v == nil {
		t.Fatalf("position margin sum parse %q", s)
	}
	return v
}

// netFillQty 依据 fills + taker 订单方向还原该用户的净持仓（BUY 为正，SELL 为负）。
func (e *execEnv) netFillQty(t *testing.T, user string) *big.Int {
	t.Helper()
	var s string
	if err := e.db.QueryRowContext(context.Background(), `
		SELECT (
			COALESCE(SUM(CASE WHEN f.taker_user=$1 THEN CASE WHEN o.side='buy' THEN f.qty ELSE -f.qty END ELSE 0 END),0)
		  + COALESCE(SUM(CASE WHEN f.maker_user=$1 THEN CASE WHEN o.side='buy' THEN -f.qty ELSE f.qty END ELSE 0 END),0)
		)::text
		FROM fills f JOIN orders o ON o.id=f.taker_order_id`, user).Scan(&s); err != nil {
		t.Fatalf("net fill qty %s: %v", user, err)
	}
	v, _ := new(big.Int).SetString(s, 10)
	if v == nil {
		t.Fatalf("net fill qty parse %q", s)
	}
	return v
}

// assertUserFinancialConsistency 校验账户四桶、预约表、仓位保证金、Ledger 与合约乘数关系。
func (e *execEnv) assertUserFinancialConsistency(t *testing.T, user common.Address, phase string) {
	t.Helper()
	ctx := context.Background()
	addr := user.Hex()
	acc := e.balance(t, user)

	// 1) 四桶恒等式：Available = Balance - OrderReserved - PositionReserved。
	wantAvail := new(big.Int).Sub(new(big.Int).Sub(acc.Balance, acc.OrderReserved), acc.PositionReserved)
	if acc.Available.Cmp(wantAvail) != 0 {
		t.Fatalf("[%s] %s available invariant broken: %s != %s", phase, addr, acc.Available, wantAvail)
	}

	// 2) OrderReserved == 未关闭预约的 reserved_amount 之和。
	if got := e.openReservedSum(t, addr); acc.OrderReserved.Cmp(got) != 0 {
		t.Fatalf("[%s] %s orderReserved=%s != open reservations=%s", phase, addr, acc.OrderReserved, got)
	}

	// 3) PositionReserved == position_margin 之和。
	if got := e.positionMarginSum(t, addr); acc.PositionReserved.Cmp(got) != 0 {
		t.Fatalf("[%s] %s positionReserved=%s != position_margin=%s", phase, addr, acc.PositionReserved, got)
	}

	// 4) Ledger 变化量必须与账户桶一致（deposit/reserve/fill/cancel/position-release）。
	deposits := e.ledgerKindsSum(t, addr, margin.KindDeposit)
	if acc.Balance.Cmp(deposits) != 0 {
		t.Fatalf("[%s] %s balance=%s != deposits=%s", phase, addr, acc.Balance, deposits)
	}
	wantReserved := new(big.Int).Sub(
		new(big.Int).Sub(e.ledgerKindsSum(t, addr, margin.KindReserve), e.ledgerKindsSum(t, addr, margin.KindFillToPosition)),
		e.ledgerKindsSum(t, addr, margin.KindReleaseCancel))
	if acc.OrderReserved.Cmp(wantReserved) != 0 {
		t.Fatalf("[%s] %s orderReserved=%s != ledger derived=%s", phase, addr, acc.OrderReserved, wantReserved)
	}
	wantPosReserved := new(big.Int).Sub(
		e.ledgerKindsSum(t, addr, margin.KindFillToPosition), e.ledgerKindsSum(t, addr, margin.KindReleasePosition))
	if acc.PositionReserved.Cmp(wantPosReserved) != 0 {
		t.Fatalf("[%s] %s positionReserved=%s != ledger derived=%s", phase, addr, acc.PositionReserved, wantPosReserved)
	}

	// 5) 仓位与成交净额一致；无仓位时不得残留仓位保证金。
	net := e.netFillQty(t, addr)
	var side, qtyStr string
	err := e.db.QueryRowContext(ctx,
		`SELECT side, qty::text FROM positions WHERE user_addr=$1 AND symbol='BTC-PERP'`, addr).Scan(&side, &qtyStr)
	if net.Sign() == 0 {
		if err == nil {
			t.Fatalf("[%s] %s net fills=0 but position row exists (%s %s)", phase, addr, side, qtyStr)
		}
		if acc.PositionReserved.Sign() != 0 {
			t.Fatalf("[%s] %s flat position must not keep positionReserved=%s", phase, addr, acc.PositionReserved)
		}
		return
	}
	if err != nil {
		t.Fatalf("[%s] %s net fills=%s but no position row: %v", phase, addr, net, err)
	}
	wantSide, wantQty := "LONG", net
	if net.Sign() < 0 {
		wantSide, wantQty = "SHORT", new(big.Int).Neg(net)
	}
	if side != wantSide || qtyStr != wantQty.String() {
		t.Fatalf("[%s] %s position=%s/%s want %s/%s", phase, addr, side, qtyStr, wantSide, wantQty)
	}
}

// assertOrderFillConsistency 校验订单 filled_qty/状态与 fills 汇总一致。
func (e *execEnv) assertOrderFillConsistency(t *testing.T, orderIDs ...string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range orderIDs {
		var status, filledStr, originalStr string
		if err := e.db.QueryRowContext(ctx,
			`SELECT status, filled_qty::text, original_qty::text FROM orders WHERE id=$1`, id).Scan(
			&status, &filledStr, &originalStr); err != nil {
			t.Fatalf("order %s row: %v", id, err)
		}
		var sumStr string
		if err := e.db.QueryRowContext(ctx,
			`SELECT COALESCE(SUM(qty),0)::text FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1`, id).Scan(&sumStr); err != nil {
			t.Fatalf("order %s fills sum: %v", id, err)
		}
		if filledStr != sumStr {
			t.Fatalf("order %s filled_qty=%s != fills sum=%s", id, filledStr, sumStr)
		}
		filled, _ := new(big.Int).SetString(filledStr, 10)
		original, _ := new(big.Int).SetString(originalStr, 10)
		if filled == nil || original == nil {
			t.Fatalf("order %s bad qty %q/%q", id, filledStr, originalStr)
		}
		switch status {
		case OrderStatusFilled:
			if filled.Cmp(original) != 0 {
				t.Fatalf("order %s FILLED but filled=%s original=%s", id, filled, original)
			}
		case OrderStatusPartial:
			if filled.Sign() <= 0 || filled.Cmp(original) >= 0 {
				t.Fatalf("order %s PARTIAL but filled=%s original=%s", id, filled, original)
			}
		case OrderStatusCancelled:
			// 撤单必须保留已成交量，且不再挂单。
			if _, ok := e.ob.GetOrder(id); ok {
				t.Fatalf("order %s CANCELLED but still in book", id)
			}
		}
		// 成交方向/关联与 Fill 记录一致。
		var mismatched int
		if err := e.db.QueryRowContext(ctx, `
			SELECT count(*) FROM fills f
			JOIN orders tm ON tm.id=f.taker_order_id
			JOIN orders mk ON mk.id=f.maker_order_id
			WHERE (f.maker_order_id=$1 OR f.taker_order_id=$1)
			  AND (tm.side = mk.side OR f.price::numeric <= 0 OR f.qty::numeric <= 0)`, id).Scan(&mismatched); err != nil {
			t.Fatalf("fill linkage %s: %v", id, err)
		}
		if mismatched != 0 {
			t.Fatalf("order %s has %d fills with same-side or non-positive maker/taker linkage", id, mismatched)
		}
	}
}

// assertOutboxTraceability 校验业务 Fill 与 Outbox 事件可互相追溯，且事件 ID 稳定。
func (e *execEnv) assertOutboxTraceability(t *testing.T, orderIDs ...string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range orderIDs {
		rows, err := e.db.QueryContext(ctx, `
			SELECT f.fill_event_id, (SELECT payload FROM outbox_events o
				WHERE o.event_type='FILL' AND o.payload->>'fill_event_id' = f.fill_event_id
				ORDER BY o.id DESC LIMIT 1)
			FROM fills f WHERE f.taker_order_id=$1 OR f.maker_order_id=$1`, id)
		if err != nil {
			t.Fatalf("outbox trace %s: %v", id, err)
		}
		for rows.Next() {
			var eventID string
			var payload []byte
			if err := rows.Scan(&eventID, &payload); err != nil {
				rows.Close()
				t.Fatalf("outbox scan %s: %v", id, err)
			}
			if eventID == "" || len(payload) == 0 {
				rows.Close()
				t.Fatalf("fill of order %s has no traceable outbox event (event=%q payload=%d bytes)", id, eventID, len(payload))
			}
		}
		rows.Close()
	}
	// 成交事件在 Outbox 中不重复（同一 fill_event_id 只产生一条 FILL 事件）。
	var dup int
	if err := e.db.QueryRowContext(ctx, `
		SELECT count(*) FROM (
			SELECT payload->>'fill_event_id' AS eid, count(*) c FROM outbox_events
			WHERE event_type='FILL' GROUP BY 1 HAVING count(*) > 1
		) d WHERE d.eid IS NOT NULL`).Scan(&dup); err != nil {
		t.Fatalf("outbox duplicate scan: %v", err)
	}
	if dup != 0 {
		t.Fatalf("%d fill_event_id duplicated in outbox", dup)
	}
}

// TestFormalExecPG_StateConsistencyInvariants 覆盖全成交、部分成交+撤单、开仓后反手平仓
// 三类真实路径，并在每步之后核对跨表不变量，最后再经过一次 Recovery 复核。
func TestFormalExecPG_StateConsistencyInvariants(t *testing.T) {
	e := newExecEnv(t)
	ctx := context.Background()
	keyA, keyB := formalKey(t), formalKey(t)
	a, b := execAddr(keyA), execAddr(keyB)
	e.fund(t, a, execTestFund)
	e.fund(t, b, execTestFund)

	// ---- Phase 1：完全成交（A 卖 100 挂单，B 买 100 吃掉）----
	mk1, tk1 := e.id("inv-mk1"), e.id("inv-tk1")
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyA, mk1, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("phase1 maker: %v", err)
	}
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyB, tk1, true, execTestPrice, 100, 2)); err != nil {
		t.Fatalf("phase1 taker: %v", err)
	}
	e.assertOrderFillConsistency(t, mk1, tk1)
	e.assertUserFinancialConsistency(t, a, "phase1-full-fill")
	e.assertUserFinancialConsistency(t, b, "phase1-full-fill")
	e.assertOutboxTraceability(t, mk1, tk1)

	// ---- Phase 2：部分成交 40/100 后撤单，只释放剩余 60 ----
	mk2, tk2 := e.id("inv-mk2"), e.id("inv-tk2")
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyA, mk2, false, execTestPrice, 100, 3)); err != nil {
		t.Fatalf("phase2 maker: %v", err)
	}
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyB, tk2, true, execTestPrice, 40, 4)); err != nil {
		t.Fatalf("phase2 taker: %v", err)
	}
	e.assertOrderFillConsistency(t, mk2, tk2)
	if err := e.cancel(t, keyA, mk2); err != nil {
		t.Fatalf("phase2 cancel: %v", err)
	}
	e.assertOrderFillConsistency(t, mk2, tk2)
	e.assertUserFinancialConsistency(t, a, "phase2-partial-cancel")
	e.assertUserFinancialConsistency(t, b, "phase2-partial-cancel")
	e.assertOutboxTraceability(t, mk2, tk2)

	// ---- Phase 3：A 反向平仓（B 先卖 100 挂单，A 买 100 吃单，A/B 均平掉 Phase1/2 持仓）----
	mk3, tk3 := e.id("inv-mk3"), e.id("inv-tk3")
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyB, mk3, false, execTestPrice, 140, 5)); err != nil {
		t.Fatalf("phase3 maker: %v", err)
	}
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyA, tk3, true, execTestPrice, 140, 6)); err != nil {
		t.Fatalf("phase3 taker: %v", err)
	}
	e.assertOrderFillConsistency(t, mk3, tk3)
	e.assertUserFinancialConsistency(t, a, "phase3-close")
	e.assertUserFinancialConsistency(t, b, "phase3-close")
	e.assertOutboxTraceability(t, mk3, tk3)

	// ---- Phase 4：Recovery 之后再核对一次，确认恢复不改变已一致的状态 ----
	coord := recoveryDeps(t, e)
	for i := 0; i < 2; i++ {
		report, err := coord.Recover(ctx)
		if err != nil {
			t.Fatalf("recovery %d: %v", i+1, err)
		}
		if report.RecoveredFills != 0 || report.CancelReleaseDone != 0 {
			t.Fatalf("recovery %d must not redo terminal work: %+v", i+1, report)
		}
	}
	for _, id := range []string{mk1, tk1, mk2, tk2, mk3, tk3} {
		e.assertOrderFillConsistency(t, id)
	}
	e.assertUserFinancialConsistency(t, a, "phase4-after-recovery")
	e.assertUserFinancialConsistency(t, b, "phase4-after-recovery")
}
