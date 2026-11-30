package service

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
)

var marginErrInsufficient = margin.ErrInsufficientMargin

type stubMargin struct {
	reserveCalls int
	releaseCalls int
	reserveErr   error
	releaseErr   error
}

func (m *stubMargin) Reserve(ctx context.Context, user, orderID string, amount, orderQty *big.Int, idemKey string) error {
	m.reserveCalls++
	return m.reserveErr
}

func (m *stubMargin) ReleaseCancel(ctx context.Context, orderID, idemKey string) error {
	m.releaseCalls++
	return m.releaseErr
}

type stubMatch struct {
	calls int
	fills []*obtypes.Fill
	err   error
	stp   bool
	qty   *big.Int
	after func()
}

func (m *stubMatch) MatchFOK(taker *obtypes.Order) ([]*obtypes.Fill, bool, error) {
	m.calls++
	if m.qty != nil {
		taker.Qty = new(big.Int).Set(m.qty)
	}
	if m.err != nil {
		return nil, false, m.err
	}
	// 默认语义：能完全吃掉。
	return m.fills, true, nil
}

func (m *stubMatch) Match(taker *obtypes.Order) ([]*obtypes.Fill, error) {
	m.calls++
	if m.qty != nil {
		taker.Qty = new(big.Int).Set(m.qty)
	}
	if m.stp {
		taker.Status = obtypes.StatusCancelled
	}
	if m.after != nil {
		m.after()
	}
	return m.fills, m.err
}

type stubExecStore struct {
	halted     bool
	commitErr  error
	commitCall int
}

func (s *stubExecStore) IsHalted() bool { return s.halted }
func (s *stubExecStore) Commit(ctx context.Context, ev store.Event) (int64, error) {
	s.commitCall++
	return 0, s.commitErr
}

type stubFillFacts struct {
	facts map[string]int64
	err   error
}

func (f *stubFillFacts) FillFactsByEventID(ctx context.Context, ids []string) (map[string]int64, error) {
	if f.err != nil {
		return nil, f.err
	}
	out := map[string]int64{}
	for _, id := range ids {
		if v, ok := f.facts[id]; ok {
			out[id] = v
		}
	}
	return out, nil
}

func unitClaimedOrder() *ClaimedOrder {
	return &ClaimedOrder{
		ID:     "f2-unit-1",
		Maker:  formalDexAddr,
		IsLong: true,
		Price:  big.NewInt(formalTestPrice),
		Qty:    big.NewInt(10),
		Expiry: 4102444800,
		Symbol: obtypes.DefaultSymbol,
		TIF:    obtypes.TimeInForceGTC,
	}
}

func TestGTCExecution_IOCExecutesAndReleasesRemainder(t *testing.T) {
	order := unitClaimedOrder()
	order.TIF = obtypes.TimeInForceIOC
	st := &stubExecStore{}
	mb := &stubMargin{}
	match := &stubMatch{}
	exec := NewGTCExecution(mb, match, st, nil, nil, nil)

	res, err := exec.Execute(context.Background(), order)
	if err != nil {
		t.Fatalf("IOC execute: %v", err)
	}
	if res.Status != ExecutionStatusCancelled {
		t.Fatalf("want Cancelled, got %+v", res)
	}
	if st.commitCall != 1 {
		t.Fatalf("want 1 cancel commit, got %d", st.commitCall)
	}
	if mb.releaseCalls != 1 {
		t.Fatalf("want 1 full-reserve release, got %d", mb.releaseCalls)
	}
}

func TestGTCExecution_IOCSTPPersistsCancellation(t *testing.T) {
	order := unitClaimedOrder()
	order.TIF = obtypes.TimeInForceIOC
	storePort := &stubExecStore{}
	marginPort := &stubMargin{}
	match := &stubMatch{stp: true, qty: big.NewInt(10)}
	exec := NewGTCExecution(marginPort, match, storePort, nil, nil, nil)

	got, err := exec.Execute(context.Background(), order)
	if err != nil {
		t.Fatalf("IOC STP execute: %v", err)
	}
	if got.Status != ExecutionStatusCancelled || !got.StoppedBySTP || got.EnteredBook {
		t.Fatalf("IOC STP result wrong: %+v", got)
	}
	// 回归点：IOC 撞 STP 时必须持久化一条取消事件，把 orders 行从 CLAIMED 落成
	// CANCELLED，与返回一致；否则 OrderFillConsistency 会报 "result CANCELLED but
	// db status CLAIMED"（500）。此前该分支漏了 commit，正是线上 IOC 500 的根因。
	if storePort.commitCall != 1 {
		t.Fatalf("IOC STP must persist exactly one cancel event, got %d", storePort.commitCall)
	}
	if marginPort.releaseCalls != 1 {
		t.Fatalf("IOC STP must release remainder once, got %d", marginPort.releaseCalls)
	}
}

func TestGTCExecution_ReserveBeforeMatch(t *testing.T) {
	marginPort := &stubMargin{reserveErr: marginErrInsufficient}
	match := &stubMatch{}
	exec := NewGTCExecution(marginPort, match, &stubExecStore{}, nil, nil, nil)

	_, err := exec.Execute(context.Background(), unitClaimedOrder())
	if !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("want ErrInsufficientFunds, got %v", err)
	}
	if marginPort.reserveCalls != 1 {
		t.Fatalf("reserve must be attempted once, got %d", marginPort.reserveCalls)
	}
	if match.calls != 0 {
		t.Fatal("matching must never run when reserve fails")
	}
}

func TestGTCExecution_RestsWhenNoLiquidity(t *testing.T) {
	match := &stubMatch{qty: big.NewInt(10)}
	exec := NewGTCExecution(&stubMargin{}, match, &stubExecStore{}, nil, nil, nil)

	got, err := exec.Execute(context.Background(), unitClaimedOrder())
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got.Status != ExecutionStatusOpen || got.RemainingQty != "10" || !got.EnteredBook {
		t.Fatalf("no-liquidity GTC must rest: %+v", got)
	}
}

func TestGTCExecution_FullFillResult(t *testing.T) {
	fill := &obtypes.Fill{
		EventID: "evt-1", MakerOrderID: "f2-maker", TakerOrderID: "f2-unit-1",
		Price: big.NewInt(formalTestPrice), Qty: big.NewInt(10),
		Maker: formalDexAddr, Taker: formalDexAddr,
	}
	match := &stubMatch{fills: []*obtypes.Fill{fill}, qty: big.NewInt(0)}
	facts := &stubFillFacts{facts: map[string]int64{"evt-1": 77}}
	exec := NewGTCExecution(&stubMargin{}, match, &stubExecStore{}, nil, nil, facts)

	got, err := exec.Execute(context.Background(), unitClaimedOrder())
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got.Status != ExecutionStatusFilled || !got.FullyFilled || got.RemainingQty != "0" {
		t.Fatalf("full fill result wrong: %+v", got)
	}
	if len(got.Fills) != 1 || got.Fills[0].FillID != 77 {
		t.Fatalf("fill facts must be attached: %+v", got.Fills)
	}
}

func TestGTCExecution_PartialFillResultRestsRemainder(t *testing.T) {
	fill := &obtypes.Fill{
		EventID: "evt-2", MakerOrderID: "f2-maker", TakerOrderID: "f2-unit-1",
		Price: big.NewInt(formalTestPrice), Qty: big.NewInt(4),
		Maker: formalDexAddr, Taker: formalDexAddr,
	}
	match := &stubMatch{fills: []*obtypes.Fill{fill}, qty: big.NewInt(6)}
	facts := &stubFillFacts{facts: map[string]int64{"evt-2": 88}}
	exec := NewGTCExecution(&stubMargin{}, match, &stubExecStore{}, nil, nil, facts)

	got, err := exec.Execute(context.Background(), unitClaimedOrder())
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got.Status != ExecutionStatusPartial || got.RemainingQty != "6" || !got.EnteredBook || got.FilledQty != "4" {
		t.Fatalf("partial fill result wrong: %+v", got)
	}
}

func TestGTCExecution_STPReleasesRemainder(t *testing.T) {
	marginPort := &stubMargin{}
	storePort := &stubExecStore{}
	match := &stubMatch{stp: true, qty: big.NewInt(10)}
	exec := NewGTCExecution(marginPort, match, storePort, nil, nil, nil)

	got, err := exec.Execute(context.Background(), unitClaimedOrder())
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if got.Status != ExecutionStatusCancelled || !got.StoppedBySTP || got.EnteredBook {
		t.Fatalf("STP result wrong: %+v", got)
	}
	if storePort.commitCall != 1 {
		t.Fatalf("STP must persist exactly one cancel event, got %d", storePort.commitCall)
	}
	if marginPort.releaseCalls != 1 {
		t.Fatalf("STP must release remainder once, got %d", marginPort.releaseCalls)
	}
}

func TestGTCExecution_MatcherErrorWithoutSideEffectsReleases(t *testing.T) {
	marginPort := &stubMargin{}
	exec := NewGTCExecution(marginPort, &stubMatch{err: errors.New("boom")}, &stubExecStore{}, nil, &stubFills{}, nil)

	_, err := exec.Execute(context.Background(), unitClaimedOrder())
	if !errors.Is(err, ErrMatchNoSideEffects) {
		t.Fatalf("want ErrMatchNoSideEffects, got %v", err)
	}
	if marginPort.releaseCalls != 1 {
		t.Fatalf("clean matcher failure must release reserve once, got %d", marginPort.releaseCalls)
	}
}

func TestGTCExecution_MatcherErrorWhenHaltedIsUncertain(t *testing.T) {
	marginPort := &stubMargin{}
	storePort := &stubExecStore{}
	match := &stubMatch{err: errors.New("pg down"), after: func() { storePort.halted = true }}
	exec := NewGTCExecution(marginPort, match, storePort, nil, nil, nil)

	_, err := exec.Execute(context.Background(), unitClaimedOrder())
	if !errors.Is(err, ErrExecutionUncertain) {
		t.Fatalf("halted matcher failure must be uncertain, got %v", err)
	}
	if marginPort.releaseCalls != 0 {
		t.Fatal("uncertain failure must NOT release margin")
	}
}

func newBookOrder(id string, user common.Address, side obtypes.Side, price, qty int64) *obtypes.Order {
	return &obtypes.Order{ID: id, User: user, Symbol: obtypes.DefaultSymbol, Side: side, Price: big.NewInt(price), Qty: big.NewInt(qty), Expiry: 4102444800, TIF: obtypes.TimeInForceGTC, Status: obtypes.StatusOpen}
}

func TestGTCExecution_UsesRealMatcherForNoLiquidity(t *testing.T) {
	ob := book.NewOrderbook()
	m := matcher.NewMatcher(ob)
	exec := NewGTCExecution(&stubMargin{}, m, &stubExecStore{}, ob, nil, nil)
	order := unitClaimedOrder()
	result, err := exec.Execute(context.Background(), order)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != ExecutionStatusOpen || !result.EnteredBook {
		t.Fatalf("result=%+v", result)
	}
	if _, ok := ob.GetOrder(order.ID); !ok {
		t.Fatal("real matcher must rest GTC remainder")
	}
}

func TestGTCExecution_UsesRealMatcherForFullFill(t *testing.T) {
	ob := book.NewOrderbook()
	maker := newBookOrder("real-maker", common.HexToAddress("0x1111111111111111111111111111111111111111"), obtypes.SideSell, formalTestPrice, 10)
	if err := ob.AddOrder(maker); err != nil {
		t.Fatal(err)
	}
	m := matcher.NewMatcher(ob)
	exec := NewGTCExecution(&stubMargin{}, m, &stubExecStore{}, ob, nil, nil)
	result, err := exec.Execute(context.Background(), unitClaimedOrder())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != ExecutionStatusFilled || len(result.Fills) != 1 || result.RemainingQty != "0" {
		t.Fatalf("result=%+v", result)
	}
	if _, ok := ob.GetOrder("real-maker"); ok {
		t.Fatal("fully consumed maker must leave book")
	}
	if _, ok := ob.GetOrder("f2-unit-1"); ok {
		t.Fatal("fully filled taker must not rest")
	}
}

func TestGTCExecution_UsesRealMatcherForPartialAndMultipleMakers(t *testing.T) {
	ob := book.NewOrderbook()
	p := formalTestPrice
	for _, maker := range []*obtypes.Order{
		newBookOrder("real-maker-1", common.HexToAddress("0x1111111111111111111111111111111111111111"), obtypes.SideSell, p, 3),
		newBookOrder("real-maker-2", common.HexToAddress("0x2222222222222222222222222222222222222222"), obtypes.SideSell, p, 4),
	} {
		if err := ob.AddOrder(maker); err != nil {
			t.Fatal(err)
		}
	}
	m := matcher.NewMatcher(ob)
	exec := NewGTCExecution(&stubMargin{}, m, &stubExecStore{}, ob, nil, nil)
	order := unitClaimedOrder()
	result, err := exec.Execute(context.Background(), order)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != ExecutionStatusPartial || len(result.Fills) != 2 || result.FilledQty != "7" || result.RemainingQty != "3" {
		t.Fatalf("result=%+v", result)
	}
	rested, ok := ob.GetOrder(order.ID)
	if !ok || rested.Qty.String() != "3" {
		t.Fatalf("expected 3 remaining in book, got %+v", rested)
	}
}

func TestGTCExecution_UsesRealMatcherSTP(t *testing.T) {
	ob := book.NewOrderbook()
	maker := newBookOrder("self-maker", formalDexAddr, obtypes.SideSell, formalTestPrice, 10)
	if err := ob.AddOrder(maker); err != nil {
		t.Fatal(err)
	}
	m := matcher.NewMatcher(ob)
	storePort := &stubExecStore{}
	marginPort := &stubMargin{}
	exec := NewGTCExecution(marginPort, m, storePort, ob, nil, nil)
	result, err := exec.Execute(context.Background(), unitClaimedOrder())
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != ExecutionStatusCancelled || !result.StoppedBySTP || len(result.Fills) != 0 {
		t.Fatalf("result=%+v", result)
	}
	if storePort.commitCall != 1 || marginPort.releaseCalls != 1 {
		t.Fatalf("cancel/release=%d/%d", storePort.commitCall, marginPort.releaseCalls)
	}
	if _, ok := ob.GetOrder("f2-unit-1"); ok {
		t.Fatal("STP taker remainder must not rest")
	}
	if _, ok := ob.GetOrder("self-maker"); !ok {
		t.Fatal("STP maker must remain")
	}
}
