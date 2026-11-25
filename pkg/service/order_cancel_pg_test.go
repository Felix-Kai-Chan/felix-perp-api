package service

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math/big"
	"sync"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// cancelSig 用真实 EIP-712 撤单授权签名（与生产 VerifyCancel 校验路径一致）。
func cancelSig(t *testing.T, key *ecdsa.PrivateKey, orderID string, nonce, expiry int64) string {
	t.Helper()
	maker := crypto.PubkeyToAddress(key.PublicKey)
	digest := auth.CancelDigest(maker, orderID, big.NewInt(nonce), big.NewInt(expiry), formalChainID, formalDexAddr)
	sig, err := crypto.Sign(digest.Bytes(), key)
	if err != nil {
		t.Fatalf("sign cancel: %v", err)
	}
	sig[64] += 27
	return "0x" + common.Bytes2Hex(sig)
}

func (e *execEnv) cancel(t *testing.T, key *ecdsa.PrivateKey, orderID string) error {
	t.Helper()
	nonce := int64(1)
	expiry := time.Now().Add(time.Hour).Unix()
	return e.entry.CancelOrder(context.Background(), orderID, crypto.PubkeyToAddress(key.PublicKey).Hex(),
		cancelSig(t, key, orderID, nonce, expiry), "1", big.NewInt(expiry).String())
}

func (e *execEnv) reservationStatus(t *testing.T, orderID string) (status, reserved string) {
	t.Helper()
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT status, reserved_amount::text FROM margin_reservations WHERE order_id=$1`, orderID).Scan(&status, &reserved); err != nil {
		t.Fatalf("reservation row %s: %v", orderID, err)
	}
	return
}

func (e *execEnv) releaseLedgerCount(t *testing.T, orderID string) int {
	t.Helper()
	var n int
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM margin_ledger WHERE order_id=$1 AND kind=$2`, orderID, margin.KindReleaseCancel).Scan(&n); err != nil {
		t.Fatalf("ledger count: %v", err)
	}
	return n
}

func TestFormalCancelPG_OpenRestingOrderCancelledAndReleased(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	id := e.id("cancel-open")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("place: %v", err)
	}
	if _, ok := e.ob.GetOrder(id); !ok {
		t.Fatal("precondition: order must rest in book")
	}
	if err := e.cancel(t, key, id); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	status, filled, _ := e.orderRow(t, id)
	if status != OrderStatusCancelled {
		t.Fatalf("order must be CANCELLED, got %s", status)
	}
	if filled != "0" {
		t.Fatalf("cancelled order must keep filled_qty=0, got %s", filled)
	}
	if _, ok := e.ob.GetOrder(id); ok {
		t.Fatal("cancelled order must leave the book")
	}
	acc := e.balance(t, addr)
	if acc.OrderReserved.Sign() != 0 {
		t.Fatalf("orderReserved must be released, got %s", acc.OrderReserved)
	}
	if acc.Available.Cmp(acc.Balance) != 0 {
		t.Fatalf("available must return to balance: available=%s balance=%s", acc.Available, acc.Balance)
	}
	if st, reserved := e.reservationStatus(t, id); st != "CLOSED" || reserved != "0" {
		t.Fatalf("reservation must be CLOSED with 0 reserved, got %s/%s", st, reserved)
	}
	// 重复撤单：幂等，不得新增释放账目。
	if err := e.cancel(t, key, id); err != nil {
		t.Fatalf("repeat cancel must be idempotent: %v", err)
	}
	if n := e.releaseLedgerCount(t, id); n != 1 {
		t.Fatalf("repeat cancel must not double release, ledger rows=%d", n)
	}
	if acc2 := e.balance(t, addr); acc2.Available.Cmp(acc.Available) != 0 {
		t.Fatalf("repeat cancel must not change available: %s -> %s", acc.Available, acc2.Available)
	}
}

func TestFormalCancelPG_PartialFillReleasesRemainderOnly(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	maker, taker := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, maker, execTestFund)
	e.fund(t, taker, execTestFund)
	makerID := e.id("cancel-partial-maker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, e.id("cancel-partial-taker"), true, execTestPrice, 40, 1)); err != nil {
		t.Fatalf("taker: %v", err)
	}
	status, filled, _ := e.orderRow(t, makerID)
	if status != OrderStatusPartial || filled != "40" {
		t.Fatalf("precondition: maker must be PARTIAL 40, got %s/%s", status, filled)
	}

	if err := e.cancel(t, makerKey, makerID); err != nil {
		t.Fatalf("cancel partial: %v", err)
	}
	status, filled, _ = e.orderRow(t, makerID)
	if status != OrderStatusCancelled || filled != "40" {
		t.Fatalf("maker must be CANCELLED keeping filled 40, got %s/%s", status, filled)
	}
	if _, ok := e.ob.GetOrder(makerID); ok {
		t.Fatal("cancelled remainder must leave the book")
	}
	// 只剩已成交部分的 PositionReserved；未成交 60 的 OrderReserved 必须释放。
	filledMargin := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(40))
	acc := e.balance(t, maker)
	if acc.OrderReserved.Sign() != 0 {
		t.Fatalf("remaining orderReserved must be 0, got %s", acc.OrderReserved)
	}
	if acc.PositionReserved.Cmp(filledMargin) != 0 {
		t.Fatalf("positionReserved must equal filled-part margin %s, got %s", filledMargin, acc.PositionReserved)
	}
	if got, want := acc.Available, new(big.Int).Sub(acc.Balance, filledMargin); got.Cmp(want) != 0 {
		t.Fatalf("available=%s want=%s", got, want)
	}
}

func TestFormalCancelPG_FilledOrderRejected(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	e.fund(t, execAddr(makerKey), execTestFund)
	e.fund(t, execAddr(takerKey), execTestFund)
	makerID := e.id("cancel-filled-maker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, e.id("cancel-filled-taker"), true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("taker: %v", err)
	}
	if err := e.cancel(t, makerKey, makerID); !errors.Is(err, ErrAlreadySettled) {
		t.Fatalf("want ErrAlreadySettled, got %v", err)
	}
	status, filled, _ := e.orderRow(t, makerID)
	if status != OrderStatusFilled || filled != "100" {
		t.Fatalf("FILLED must stay FILLED, got %s/%s", status, filled)
	}
	if n := e.releaseLedgerCount(t, makerID); n != 0 {
		t.Fatalf("filled order must not produce release ledger rows, got %d", n)
	}
}

func TestFormalCancelPG_NotFoundAndUserIsolation(t *testing.T) {
	e := newExecEnv(t)
	ownerKey, otherKey := formalKey(t), formalKey(t)
	e.fund(t, execAddr(ownerKey), execTestFund)
	id := e.id("cancel-iso")

	if err := e.cancel(t, ownerKey, id); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("want ErrOrderNotFound, got %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, ownerKey, id, true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("place: %v", err)
	}
	if err := e.cancel(t, otherKey, id); !errors.Is(err, ErrOrderNotOwned) {
		t.Fatalf("want ErrOrderNotOwned, got %v", err)
	}
	status, _, _ := e.orderRow(t, id)
	if status != OrderStatusOpen {
		t.Fatalf("other user's cancel must not change order, got %s", status)
	}
	if _, ok := e.ob.GetOrder(id); !ok {
		t.Fatal("order must remain in book")
	}
}

func TestFormalCancelPG_ConcurrentDuplicateCancel(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	id := e.id("cancel-conc")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("place: %v", err)
	}

	const n = 6
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = e.cancel(t, key, id)
		}(i)
	}
	close(start)
	wg.Wait()

	for i, err := range errs {
		if err != nil && !errors.Is(err, ErrCancelReleasePending) {
			t.Fatalf("cancel %d: %v", i, err)
		}
	}
	status, _, _ := e.orderRow(t, id)
	if status != OrderStatusCancelled {
		t.Fatalf("final status must be CANCELLED, got %s", status)
	}
	if n := e.releaseLedgerCount(t, id); n != 1 {
		t.Fatalf("concurrent cancel must release exactly once, ledger rows=%d", n)
	}
	if acc := e.balance(t, addr); acc.OrderReserved.Sign() != 0 {
		t.Fatalf("orderReserved must be 0, got %s", acc.OrderReserved)
	}
}

// Cancel 与 Match 并发：只可能有一个终局，且绝不出现「既撤销又成交」。
func TestFormalCancelPG_CancelVersusMatchRace(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	makerAddr := execAddr(makerKey)
	e.fund(t, makerAddr, execTestFund)
	e.fund(t, execAddr(takerKey), execTestFund)
	makerID := e.id("cancel-race-maker")
	takerID := e.id("cancel-race-taker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}

	var cancelErr, takerErr error
	var takerStatus string
	var wg sync.WaitGroup
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		cancelErr = e.cancel(t, makerKey, makerID)
	}()
	go func() {
		defer wg.Done()
		<-start
		res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 1))
		takerErr = err
		if res != nil {
			takerStatus = res.Status
		}
	}()
	close(start)
	wg.Wait()

	if takerErr != nil {
		t.Fatalf("taker must not fail: %v", takerErr)
	}
	mStatus, mFilled, _ := e.orderRow(t, makerID)
	cancelOK := cancelErr == nil

	switch {
	case cancelOK:
		// Cancel 先赢：maker 终态 CANCELLED 且没有任何成交；taker 只能挂单。
		if mStatus != OrderStatusCancelled {
			t.Fatalf("cancel won but maker status=%s", mStatus)
		}
		if mFilled != "0" {
			t.Fatalf("cancel won but maker filled=%s", mFilled)
		}
		if takerStatus != OrderStatusOpen {
			t.Fatalf("cancel won; taker must rest OPEN, got %s", takerStatus)
		}
	default:
		// Match 先赢：maker 完全成交，撤单必须被拒绝且不释放资金。
		if !errors.Is(cancelErr, ErrAlreadySettled) {
			t.Fatalf("match won but cancel error=%v", cancelErr)
		}
		if mStatus != OrderStatusFilled || mFilled != "100" {
			t.Fatalf("match won; maker must be FILLED, got %s/%s", mStatus, mFilled)
		}
		if takerStatus != OrderStatusFilled {
			t.Fatalf("match won; taker must be FILLED, got %s", takerStatus)
		}
	}
	// 无论谁赢，maker 的 OrderReserved 都必须归零（成交迁移或撤单释放）。
	if acc := e.balance(t, makerAddr); acc.OrderReserved.Sign() != 0 {
		t.Fatalf("maker orderReserved must be 0 at terminal state, got %s", acc.OrderReserved)
	}
}

func TestFormalResultPG_FillPositionAppliedIdempotently(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	makerAddr, takerAddr := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, makerAddr, execTestFund)
	e.fund(t, takerAddr, execTestFund)
	takerID := e.id("result-taker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, e.id("result-maker"), false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("taker: %v", err)
	}

	coord := NewResultCoordinator(e.st, NewOrderQueryService(e.db))
	stats, err := coord.OrderFillState(context.Background(), takerID)
	if err != nil {
		t.Fatalf("fill state: %v", err)
	}
	if stats.FillCount != 1 || stats.AppliedCount != 1 {
		t.Fatalf("fill must be persisted and applied once: %+v", stats)
	}

	// Position 投影：taker LONG 100、maker SHORT 100。
	var takerSide, takerQty string
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT side, qty::text FROM positions WHERE user_addr=$1`, takerAddr.Hex()).Scan(&takerSide, &takerQty); err != nil {
		t.Fatalf("taker position: %v", err)
	}
	if takerSide != "LONG" || takerQty != "100" {
		t.Fatalf("taker position must be LONG 100, got %s/%s", takerSide, takerQty)
	}

	// 重复协调必须幂等：不新增 position_fill_applied，不重复影响持仓。
	for i := 0; i < 3; i++ {
		n, err := coord.ReconcileFills(context.Background())
		if err != nil {
			t.Fatalf("reconcile %d: %v", i, err)
		}
		if n != 0 {
			t.Fatalf("reconcile %d must recover 0 fill, got %d", i, n)
		}
	}
	if err := coord.RecoverPositions(context.Background()); err != nil {
		t.Fatalf("recover positions: %v", err)
	}
	var applied, fills int
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM position_fill_applied WHERE fill_id IN (SELECT id FROM fills WHERE taker_order_id=$1)`, takerID).Scan(&applied); err != nil {
		t.Fatalf("applied count: %v", err)
	}
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM fills WHERE taker_order_id=$1`, takerID).Scan(&fills); err != nil {
		t.Fatalf("fill count: %v", err)
	}
	if applied != fills || fills != 1 {
		t.Fatalf("applied(%d) must equal fills(%d) == 1", applied, fills)
	}
	var qty string
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT qty::text FROM positions WHERE user_addr=$1`, takerAddr.Hex()).Scan(&qty); err != nil {
		t.Fatalf("position qty: %v", err)
	}
	if qty != "100" {
		t.Fatalf("repeat reconcile must not double-apply position, qty=%s", qty)
	}
	// 保证金只迁移一次：PositionReserved == 全额成交保证金，且不重复。
	wantMargin := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))
	acc := e.balance(t, takerAddr)
	if acc.PositionReserved.Cmp(wantMargin) != 0 || acc.OrderReserved.Sign() != 0 {
		t.Fatalf("margin must be migrated exactly once: positionReserved=%s orderReserved=%s", acc.PositionReserved, acc.OrderReserved)
	}
	var migrated int
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM margin_ledger WHERE order_id=$1 AND kind=$2`, takerID, margin.KindFillToPosition).Scan(&migrated); err != nil {
		t.Fatalf("margin ledger: %v", err)
	}
	if migrated != 1 {
		t.Fatalf("margin fill hook must run exactly once, ledger rows=%d", migrated)
	}
}

// Position Hook 失败时：Fill 仍保留、orders 状态反映成交、协调器可识别未应用 Fill。
func TestFormalResultPG_PositionHookFailureKeepsFillAndIsDetectable(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	e.fund(t, execAddr(makerKey), execTestFund)
	e.fund(t, execAddr(takerKey), execTestFund)
	takerID := e.id("posfail-taker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, e.id("posfail-maker"), false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	// 注入持仓应用失败：Store 会 Halt，Fill 已提交但持仓未投影。
	_ = time.Now().UnixNano()
	e.st.SetApplyFailHook(func(user string) error {
		return errors.New("injected position failure")
	})
	_, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 1))
	if err == nil {
		t.Fatal("position failure must surface as an error, not fake success")
	}
	e.st.SetApplyFailHook(nil)

	// Fill 必须仍存在（不能因后续失败被删除）。
	stats, statErr := NewResultCoordinator(e.st, NewOrderQueryService(e.db)).OrderFillState(context.Background(), takerID)
	if statErr != nil {
		t.Fatalf("fill state: %v", statErr)
	}
	if stats.FillCount != 1 {
		t.Fatalf("fill must be preserved after position failure, got %d", stats.FillCount)
	}
	if stats.AppliedCount != 0 {
		t.Fatalf("position must not be applied yet, got %d", stats.AppliedCount)
	}
	// 协调器必须能补齐未应用 Fill。
	coord := NewResultCoordinator(e.st, NewOrderQueryService(e.db))
	if _, err := coord.ReconcileFills(context.Background()); err != nil {
		t.Fatalf("reconcile after failure: %v", err)
	}
	after, err := coord.OrderFillState(context.Background(), takerID)
	if err != nil {
		t.Fatalf("fill state after reconcile: %v", err)
	}
	if after.AppliedCount != 1 {
		t.Fatalf("reconcile must apply pending fill, got applied=%d", after.AppliedCount)
	}
}
