package service

import (
	"context"
	"errors"
	"math/big"
	"testing"

	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
)

// Stage 6B 验收补充测试：FOK 全成交 / 不足整单取消，以及 Nonce 跨订单重放拒绝。
// 这里只新增断言，不修改任何生产逻辑或既有测试断言。

// fokMatchStub 是只实现 FOK 语义的 MatchPort 替身；GTC 的 Match 一旦被 FOK 订单调用即视为缺陷。
type fokMatchStub struct {
	fills      []*obtypes.Fill
	ok         bool
	err        error
	remaining  *big.Int
	matchCalls int
	fokCalls   int
}

func (m *fokMatchStub) Match(taker *obtypes.Order) ([]*obtypes.Fill, error) {
	m.matchCalls++
	return nil, errors.New("GTC Match must not be called for a FOK order")
}

func (m *fokMatchStub) MatchFOK(taker *obtypes.Order) ([]*obtypes.Fill, bool, error) {
	m.fokCalls++
	if m.remaining != nil {
		taker.Qty = new(big.Int).Set(m.remaining)
	}
	if m.err != nil {
		return nil, false, m.err
	}
	return m.fills, m.ok, nil
}

// TestGTCExecution_FOKFullyFilled：可全部成交的 FOK 走全额撮合，不撤单、不释放预留。
func TestGTCExecution_FOKFullyFilled(t *testing.T) {
	order := unitClaimedOrder()
	order.TIF = obtypes.TimeInForceFOK
	fill := &obtypes.Fill{
		EventID: "evt-fok-1", MakerOrderID: "f2-maker", TakerOrderID: order.ID,
		Price: big.NewInt(formalTestPrice), Qty: big.NewInt(10),
		Maker: formalDexAddr, Taker: order.Maker,
	}
	match := &fokMatchStub{fills: []*obtypes.Fill{fill}, ok: true, remaining: big.NewInt(0)}
	facts := &stubFillFacts{facts: map[string]int64{"evt-fok-1": 501}}
	st := &stubExecStore{}
	mb := &stubMargin{}
	exec := NewGTCExecution(mb, match, st, nil, nil, facts)

	res, err := exec.Execute(context.Background(), order)
	if err != nil {
		t.Fatalf("FOK full fill execute: %v", err)
	}
	if res.Status != ExecutionStatusFilled || !res.FullyFilled || res.RemainingQty != "0" {
		t.Fatalf("FOK full fill result wrong: %+v", res)
	}
	if len(res.Fills) != 1 || res.Fills[0].FillID != 501 {
		t.Fatalf("FOK full fill must carry persisted fill id: %+v", res.Fills)
	}
	if match.matchCalls != 0 {
		t.Fatal("FOK order must be executed via MatchFOK, not GTC Match")
	}
	if match.fokCalls != 1 {
		t.Fatalf("FOK order must call MatchFOK exactly once, got %d", match.fokCalls)
	}
	if st.commitCall != 0 {
		t.Fatalf("fully filled FOK must not persist a cancel event, got %d", st.commitCall)
	}
	if mb.releaseCalls != 0 {
		t.Fatalf("fully filled FOK must not release reserve, got %d", mb.releaseCalls)
	}
}

// TestGTCExecution_FOKRejectedWhenNotFullyFillable：流动性不足时整单取消、无 Fill、释放全部预留。
func TestGTCExecution_FOKRejectedWhenNotFullyFillable(t *testing.T) {
	order := unitClaimedOrder()
	order.TIF = obtypes.TimeInForceFOK
	match := &fokMatchStub{ok: false, remaining: big.NewInt(10)}
	st := &stubExecStore{}
	mb := &stubMargin{}
	exec := NewGTCExecution(mb, match, st, nil, nil, nil)

	res, err := exec.Execute(context.Background(), order)
	if err != nil {
		t.Fatalf("FOK reject execute: %v", err)
	}
	if res.Status != ExecutionStatusCancelled {
		t.Fatalf("rejected FOK must be CANCELLED, got %+v", res)
	}
	if len(res.Fills) != 0 {
		t.Fatalf("rejected FOK must not produce fills, got %d", len(res.Fills))
	}
	if match.matchCalls != 0 || match.fokCalls != 1 {
		t.Fatalf("rejected FOK match calls wrong: match=%d fok=%d", match.matchCalls, match.fokCalls)
	}
	if st.commitCall != 1 {
		t.Fatalf("rejected FOK must persist exactly one cancel event, got %d", st.commitCall)
	}
	if mb.releaseCalls != 1 {
		t.Fatalf("rejected FOK must release full reserve once, got %d", mb.releaseCalls)
	}
}

// TestOrderEntry_RejectsNonceReplayBeforeClaim：NonceUsed=true 时必须在 Claim 前拒绝，避免创建任何业务状态。
func TestOrderEntry_RejectsNonceReplayBeforeClaim(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-nonce-replay", true, formalTestPrice, 10, 5)
	repo := &stubRepo{claimResult: true, nonceUsed: true}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, &recordingExecutor{}, nil, nil, nil)

	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrDuplicateNonce) {
		t.Fatalf("want ErrDuplicateNonce, got %v", err)
	}
	if repo.claimCalled != 0 {
		t.Fatalf("nonce replay must be rejected before Claim, claimCalled=%d", repo.claimCalled)
	}
}

// TestFormalExecPG_FOKFullyFilled：真实 PG 路径下，FOK 可从挂单盘口全部吃掉，双方 Fill/Position/Margin 一致。
func TestFormalExecPG_FOKFullyFilled(t *testing.T) {
	e := newExecEnv(t)
	ctx := context.Background()
	keyA, keyB := formalKey(t), formalKey(t)
	a, b := execAddr(keyA), execAddr(keyB)
	e.fund(t, a, execTestFund)
	e.fund(t, b, execTestFund)

	mk, tk := e.id("fok-full-mk"), e.id("fok-full-tk")
	// maker 以 GTC 卖出 100 挂单
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyA, mk, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("fok maker rest: %v", err)
	}
	// taker 以签名授权的 FOK 买入 100，应全额成交
	res, err := e.entry.PlaceOrder(ctx, formalSignedRequestTIF(t, keyB, tk, true, execTestPrice, 100, 2, string(obtypes.TimeInForceFOK)))
	if err != nil {
		t.Fatalf("fok full fill: %v", err)
	}
	if res.Status != ExecutionStatusFilled || res.FilledQty != "100" || res.RemainingQty != "0" {
		t.Fatalf("fok full fill result wrong: %+v", res)
	}
	if status, filled, _ := e.orderRow(t, tk); status != OrderStatusFilled || filled != "100" {
		t.Fatalf("fok taker row=%s/%s want FILLED/100", status, filled)
	}
	if side, qty, ok := positionOf(e, b.Hex()); !ok || side != "LONG" || qty != "100" {
		t.Fatalf("taker position=%s/%s ok=%v want LONG/100", side, qty, ok)
	}
	if side, qty, ok := positionOf(e, a.Hex()); !ok || side != "SHORT" || qty != "100" {
		t.Fatalf("maker position=%s/%s ok=%v want SHORT/100", side, qty, ok)
	}
	if _, ok := e.ob.GetOrder(tk); ok {
		t.Fatal("fully filled FOK taker must not rest in book")
	}
	if _, ok := e.ob.GetOrder(mk); ok {
		t.Fatal("fully consumed maker must leave book")
	}
	e.assertOrderFillConsistency(t, mk, tk)
	e.assertUserFinancialConsistency(t, a, "fok-full")
	e.assertUserFinancialConsistency(t, b, "fok-full")
}

// TestFormalExecPG_FOKInsufficientLiquidityCancelsWholeOrder：盘口不足时 FOK 整单取消，
// 不产生任何 Fill/Position，预留全部释放，maker 盘口不被消耗。
func TestFormalExecPG_FOKInsufficientLiquidityCancelsWholeOrder(t *testing.T) {
	e := newExecEnv(t)
	ctx := context.Background()
	keyA, keyB := formalKey(t), formalKey(t)
	a, b := execAddr(keyA), execAddr(keyB)
	e.fund(t, a, execTestFund)
	e.fund(t, b, execTestFund)

	mk, tk := e.id("fok-short-mk"), e.id("fok-short-tk")
	// maker 只挂 40
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyA, mk, false, execTestPrice, 40, 1)); err != nil {
		t.Fatalf("fok maker rest: %v", err)
	}
	// taker FOK 买入 100，盘口不足 → 整单取消
	res, err := e.entry.PlaceOrder(ctx, formalSignedRequestTIF(t, keyB, tk, true, execTestPrice, 100, 2, string(obtypes.TimeInForceFOK)))
	if err != nil {
		t.Fatalf("fok reject: %v", err)
	}
	if res.Status != ExecutionStatusCancelled {
		t.Fatalf("insufficient FOK must be CANCELLED, got %+v", res)
	}
	if e.fillCount(t, tk) != 0 {
		t.Fatalf("rejected FOK must not persist fills, got %d", e.fillCount(t, tk))
	}
	if _, _, ok := positionOf(e, b.Hex()); ok {
		t.Fatal("rejected FOK must not create a taker position")
	}
	acc := e.balance(t, b)
	if acc.OrderReserved.Sign() != 0 || acc.PositionReserved.Sign() != 0 {
		t.Fatalf("rejected FOK must release all reserve: order=%s pos=%s", acc.OrderReserved, acc.PositionReserved)
	}
	if acc.Available.Cmp(acc.Balance) != 0 {
		t.Fatalf("rejected FOK available=%s must equal balance=%s", acc.Available, acc.Balance)
	}
	// maker 的 40 必须原样保留在盘口、未被误吞。
	rested, ok := e.ob.GetOrder(mk)
	if !ok || rested.Qty.String() != "40" {
		t.Fatalf("rejected FOK must leave maker liquidity intact, got %+v ok=%v", rested, ok)
	}
	if _, _, ok := positionOf(e, a.Hex()); ok {
		t.Fatal("rejected FOK must not create a maker position")
	}
	e.assertUserFinancialConsistency(t, b, "fok-reject")
}

// TestOrderEntryPG_NonceReplayAcrossOrdersRejected：同一 maker+nonce 换订单 ID 重放必须在落库前被拒绝。
func TestOrderEntryPG_NonceReplayAcrossOrdersRejected(t *testing.T) {
	e := newExecEnv(t)
	ctx := context.Background()
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)

	first, replay := e.id("nonce-first"), e.id("nonce-replay")
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, key, first, true, execTestPrice, 10, 777)); err != nil {
		t.Fatalf("first order: %v", err)
	}
	// 同一 maker + nonce，不同订单 ID → 重放，必须拒绝。
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, key, replay, true, execTestPrice, 10, 777)); !errors.Is(err, ErrDuplicateNonce) {
		t.Fatalf("want ErrDuplicateNonce, got %v", err)
	}
	if e.orderIDExists(t, replay) {
		t.Fatal("nonce replay must not persist a second order")
	}
	if !e.orderIDExists(t, first) {
		t.Fatal("original order must remain after rejected replay")
	}
}
