package service

import (
	"context"
	"crypto/ecdsa"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"felix-perp-engine/pkg/signing"
	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/config"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

type testEnv struct {
	svc        *Service
	mgr        *margin.Manager
	ob         *book.Orderbook
	st         *store.Store
	closer     func()
	chainID    *big.Int
	dexAddr    common.Address
	baseToken  common.Address
	quoteToken common.Address
}

func testDSN() string {
	if v := os.Getenv("FELIX_TEST_DSN"); v != "" {
		return v
	}
	return os.Getenv("TEST_DATABASE_URL")
}

func setupEnv(t *testing.T) *testEnv {
	t.Helper()
	dsn := testDSN()
	if dsn == "" {
		t.Skip("no TEST_DATABASE_URL / FELIX_TEST_DSN set; skipping service integration test")
	}

	cfg := &config.Config{
		SQLite:   config.SQLiteConfig{Path: t.TempDir() + "/events.db"},
		Postgres: config.PostgresConfig{DSN: dsn},
		Redis: config.RedisConfig{
			Addr:        "localhost:6379",
			DB:          15,
			SnapshotKey: fmt.Sprintf("felix:ob:test:%d", time.Now().UnixNano()),
		},
		Snapshot: config.SnapshotConfig{IntervalSeconds: 3600, EveryNEvents: 1000000},
	}

	ctx := context.Background()
	ob := book.NewOrderbook()
	st, err := store.New(ctx, cfg, ob)
	if err != nil {
		t.Fatalf("store.New: %v (redis must be reachable on localhost:6379)", err)
	}

	// 清理本测试涉及的业务表，保证独立。
	for _, tbl := range []string{"orders", "fills", "positions", "outbox_events",
		"margin_ledger", "margin_reservations", "position_margin", "account_margin"} {
		if _, err := st.DB().ExecContext(ctx, "DELETE FROM "+tbl); err != nil {
			st.Close()
			t.Fatalf("clean %s: %v", tbl, err)
		}
	}

	mgr, err := margin.New(dsn)
	if err != nil {
		st.Close()
		t.Fatalf("margin.New: %v", err)
	}
	if err := mgr.EnsureSchema(ctx); err != nil {
		mgr.Close()
		st.Close()
		t.Fatalf("margin schema: %v", err)
	}

	m := matcher.NewMatcher(ob)
	m.SetStore(st)

	chainID := big.NewInt(31337)
	dexAddr := common.HexToAddress("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90")
	verifier := auth.NewVerifier(chainID, dexAddr)
	svc := NewService(verifier, mgr, ob, m, st, chainID, dexAddr)

	return &testEnv{
		svc: svc, mgr: mgr, ob: ob, st: st,
		closer:  func() { mgr.Close(); st.Close() },
		chainID: chainID, dexAddr: dexAddr,
		baseToken:  common.HexToAddress("0xcccccccccccccccccccccccccccccccccccccccc"),
		quoteToken: common.HexToAddress("0xdddddddddddddddddddddddddddddddddddddddd"),
	}
}

// signedOrderRequest 构造并签名一个 OrderRequest。
func (e *testEnv) signedOrderRequest(t *testing.T, priv *ecdsa.PrivateKey, clientID string, isLong bool, price, qty, nonce int64) *types.OrderRequest {
	t.Helper()
	maker := crypto.PubkeyToAddress(priv.PublicKey)
	expiry := time.Now().Add(time.Hour).Unix()

	o := &signing.Order{
		Maker:      maker,
		Taker:      common.Address{},
		BaseToken:  e.baseToken,
		QuoteToken: e.quoteToken,
		IsLong:     isLong,
		Price:      big.NewInt(price),
		Qty:        big.NewInt(qty),
		Nonce:      big.NewInt(nonce),
		Expiry:     big.NewInt(expiry),
		FeeRate:    big.NewInt(0),
	}
	sig, err := signing.SignOrder(o, priv, e.chainID, e.dexAddr)
	if err != nil {
		t.Fatalf("sign order: %v", err)
	}

	return &types.OrderRequest{
		ClientOrderID: clientID,
		Symbol:        "BTC-PERP",
		Maker:         maker.Hex(),
		Taker:         common.Address{}.Hex(),
		BaseToken:     e.baseToken.Hex(),
		QuoteToken:    e.quoteToken.Hex(),
		IsLong:        isLong,
		Price:         strconv.FormatInt(price, 10),
		Qty:           strconv.FormatInt(qty, 10),
		Nonce:         strconv.FormatInt(nonce, 10),
		Expiry:        expiry,
		FeeRate:       "0",
		Signature:     "0x" + common.Bytes2Hex(sig),
	}
}

// signCancel 用 priv 对 (maker, orderID, nonce, expiry) 签撤单授权，返回 0x 十六进制签名。
func (e *testEnv) signCancel(t *testing.T, priv *ecdsa.PrivateKey, orderID string, nonce, expiry int64) string {
	t.Helper()
	maker := crypto.PubkeyToAddress(priv.PublicKey)
	digest := auth.CancelDigest(maker, orderID, big.NewInt(nonce), big.NewInt(expiry), e.chainID, e.dexAddr)
	sig, err := crypto.Sign(digest.Bytes(), priv)
	if err != nil {
		t.Fatalf("sign cancel: %v", err)
	}
	sig[64] += 27
	return "0x" + common.Bytes2Hex(sig)
}

// cancel 用 priv 签名并调用 CancelOrder。
func (e *testEnv) cancel(t *testing.T, priv *ecdsa.PrivateKey, orderID string) error {
	t.Helper()
	maker := crypto.PubkeyToAddress(priv.PublicKey)
	nonce := int64(1)
	expiry := time.Now().Add(time.Hour).Unix()
	sig := e.signCancel(t, priv, orderID, nonce, expiry)
	return e.svc.CancelOrder(context.Background(), orderID, maker.Hex(), sig,
		strconv.FormatInt(nonce, 10), strconv.FormatInt(expiry, 10))
}

func (e *testEnv) fund(t *testing.T, addr common.Address, amount int64) {
	t.Helper()
	if err := e.mgr.Deposit(context.Background(), addr.Hex(), big.NewInt(amount), "deposit:"+addr.Hex()); err != nil {
		t.Fatalf("fund: %v", err)
	}
}

func (e *testEnv) balance(t *testing.T, addr common.Address) margin.Account {
	t.Helper()
	acc, err := e.mgr.Balance(context.Background(), addr.Hex())
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	return acc
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	return k
}

// TestPlaceOrder_RestsAndEntersBook —— 正常下单进入撮合（无对手方 → 挂单），Available -> OrderReserved。
func TestPlaceOrder_RestsAndEntersBook(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	maker := newKey(t)
	makerAddr := crypto.PubkeyToAddress(maker.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)

	req := e.signedOrderRequest(t, maker, "maker-1", true /*buy*/, 1000, 100, 1)
	res, err := e.svc.PlaceOrder(ctx, req)
	if err != nil {
		t.Fatalf("place order: %v", err)
	}
	if res.Status != "OPEN" {
		t.Fatalf("expected OPEN, got %s", res.Status)
	}
	if _, ok := e.ob.GetOrder("maker-1"); !ok {
		t.Fatal("order should rest in book")
	}
	required := margin.RequiredMargin(big.NewInt(1000), big.NewInt(100))
	acc := e.balance(t, makerAddr)
	if acc.OrderReserved.Cmp(required) != 0 {
		t.Fatalf("orderReserved=%s want=%s", acc.OrderReserved, required)
	}
	if acc.PositionReserved.Sign() != 0 {
		t.Fatalf("positionReserved should be 0 before fill, got %s", acc.PositionReserved)
	}
}

// TestPlaceOrder_InsufficientMarginRejected —— 余额不足拒绝下单，不进入撮合/DB。
func TestPlaceOrder_InsufficientMarginRejected(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	broke := newKey(t)
	addr := crypto.PubkeyToAddress(broke.PublicKey)
	e.fund(t, addr, 1)

	req := e.signedOrderRequest(t, broke, "broke-1", true, 1000, 100, 1)
	_, err := e.svc.PlaceOrder(ctx, req)
	if err != ErrInsufficientFunds {
		t.Fatalf("expected ErrInsufficientFunds, got %v", err)
	}
	if _, ok := e.ob.GetOrder("broke-1"); ok {
		t.Fatal("order must NOT enter book on insufficient margin")
	}
	var cnt int
	_ = e.st.DB().QueryRowContext(ctx, `SELECT count(*) FROM orders WHERE id='broke-1'`).Scan(&cnt)
	if cnt != 0 {
		t.Fatal("order must NOT be persisted on insufficient margin")
	}
}

// TestPlaceOrder_BadSignatureRejected —— 验签失败拒绝，不进入撮合/DB。
func TestPlaceOrder_BadSignatureRejected(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	signer := newKey(t)
	addr := crypto.PubkeyToAddress(signer.PublicKey)
	e.fund(t, addr, 1_000_000_000)

	req := e.signedOrderRequest(t, signer, "bad-sig-1", true, 1000, 100, 1)
	req.Price = "9999" // 篡改价格，签名失效
	_, err := e.svc.PlaceOrder(ctx, req)
	if err == nil {
		t.Fatal("expected signature failure")
	}
	if _, ok := e.ob.GetOrder("bad-sig-1"); ok {
		t.Fatal("tampered order must NOT enter book")
	}
	var cnt int
	_ = e.st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM orders WHERE id='bad-sig-1'`).Scan(&cnt)
	if cnt != 0 {
		t.Fatal("tampered order must NOT be persisted")
	}
	if acc := e.balance(t, addr); acc.OrderReserved.Sign() != 0 {
		t.Fatalf("no margin should be reserved on failed verification, got %s", acc.OrderReserved)
	}
}

// TestPlaceOrder_FullFill —— maker 挂单，taker 反向吃光。
// 双方 OrderReserved -> 0，PositionReserved -> required，Available 不因成交增加。
func TestPlaceOrder_FullFill(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	takerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	takerAddr := crypto.PubkeyToAddress(takerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)
	e.fund(t, takerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "maker-sell", false, 1000, 100, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}
	res, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, takerKey, "taker-buy", true, 1000, 100, 1))
	if err != nil {
		t.Fatalf("taker place: %v", err)
	}
	if res.Status != "FILLED" {
		t.Fatalf("expected FILLED, got %s", res.Status)
	}
	if len(res.Fills) != 1 || res.Fills[0].Qty != "100" {
		t.Fatalf("expected 1 fill qty=100, got %+v", res.Fills)
	}

	required := margin.RequiredMargin(big.NewInt(1000), big.NewInt(100))
	for name, addr := range map[string]common.Address{"maker": makerAddr, "taker": takerAddr} {
		acc := e.balance(t, addr)
		if acc.OrderReserved.Sign() != 0 {
			t.Fatalf("%s orderReserved should be 0 after full fill, got %s", name, acc.OrderReserved)
		}
		if acc.PositionReserved.Cmp(required) != 0 {
			t.Fatalf("%s positionReserved=%s want=%s", name, acc.PositionReserved, required)
		}
		// Available 应为 balance - required（成交不把保证金退回可用）。
		wantAvail := new(big.Int).Sub(acc.Balance, required)
		if acc.Available.Cmp(wantAvail) != 0 {
			t.Fatalf("%s available=%s want=%s (fill must not increase available)", name, acc.Available, wantAvail)
		}
	}
}

// TestPlaceOrder_PartialFill —— maker 挂 100，taker 吃 40。
func TestPlaceOrder_PartialFill(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	takerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	takerAddr := crypto.PubkeyToAddress(takerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)
	e.fund(t, takerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "m-partial", false, 1000, 100, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}
	res, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, takerKey, "t-partial", true, 1000, 40, 1))
	if err != nil {
		t.Fatalf("taker place: %v", err)
	}
	if res.Status != "FILLED" {
		t.Fatalf("taker fully filled expected FILLED, got %s", res.Status)
	}

	requiredMaker := margin.RequiredMargin(big.NewInt(1000), big.NewInt(100))
	// maker 成交 40/100：OrderReserved=60%，PositionReserved=40%。
	wantMakerOrder := new(big.Int).Mul(requiredMaker, big.NewInt(60))
	wantMakerOrder.Div(wantMakerOrder, big.NewInt(100))
	wantMakerPos := new(big.Int).Sub(requiredMaker, wantMakerOrder)
	mAcc := e.balance(t, makerAddr)
	if mAcc.OrderReserved.Cmp(wantMakerOrder) != 0 {
		t.Fatalf("maker orderReserved=%s want=%s", mAcc.OrderReserved, wantMakerOrder)
	}
	if mAcc.PositionReserved.Cmp(wantMakerPos) != 0 {
		t.Fatalf("maker positionReserved=%s want=%s", mAcc.PositionReserved, wantMakerPos)
	}

	// taker 完全成交：OrderReserved=0，PositionReserved=required。
	requiredTaker := margin.RequiredMargin(big.NewInt(1000), big.NewInt(40))
	tAcc := e.balance(t, takerAddr)
	if tAcc.OrderReserved.Sign() != 0 {
		t.Fatalf("taker orderReserved should be 0, got %s", tAcc.OrderReserved)
	}
	if tAcc.PositionReserved.Cmp(requiredTaker) != 0 {
		t.Fatalf("taker positionReserved=%s want=%s", tAcc.PositionReserved, requiredTaker)
	}
}

// TestCancel_UnfilledOrder —— 撤未成交订单，释放全部 OrderReserved。
func TestCancel_UnfilledOrder(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "cancel-me", true, 1000, 100, 1)); err != nil {
		t.Fatalf("place: %v", err)
	}
	if err := e.cancel(t, makerKey, "cancel-me"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	acc := e.balance(t, makerAddr)
	if acc.OrderReserved.Sign() != 0 {
		t.Fatalf("orderReserved should be 0 after cancel, got %s", acc.OrderReserved)
	}
	if acc.PositionReserved.Sign() != 0 {
		t.Fatalf("positionReserved should be 0, got %s", acc.PositionReserved)
	}
	if _, ok := e.ob.GetOrder("cancel-me"); ok {
		t.Fatal("order should be removed from book")
	}
}

// TestCancel_AfterPartialFill —— 部分成交后撤销剩余，只释放剩余 OrderReserved，PositionReserved 不变。
func TestCancel_AfterPartialFill(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	takerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	takerAddr := crypto.PubkeyToAddress(takerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)
	e.fund(t, takerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "m-pc", false, 1000, 100, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, takerKey, "t-pc", true, 1000, 40, 1)); err != nil {
		t.Fatalf("taker place: %v", err)
	}
	// 撤 maker 剩余 60。
	if err := e.cancel(t, makerKey, "m-pc"); err != nil {
		t.Fatalf("cancel remainder: %v", err)
	}
	required := margin.RequiredMargin(big.NewInt(1000), big.NewInt(100))
	wantPos := new(big.Int).Mul(required, big.NewInt(40))
	wantPos.Div(wantPos, big.NewInt(100))
	acc := e.balance(t, makerAddr)
	if acc.OrderReserved.Sign() != 0 {
		t.Fatalf("maker orderReserved should be 0 after cancelling remainder, got %s", acc.OrderReserved)
	}
	if acc.PositionReserved.Cmp(wantPos) != 0 {
		t.Fatalf("maker positionReserved must stay at filled portion=%s, got %s", wantPos, acc.PositionReserved)
	}
}

// TestPlaceOrder_DuplicateNoDoubleReserve —— 重复提交同一订单不重复冻结。
func TestPlaceOrder_DuplicateNoDoubleReserve(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)

	req := e.signedOrderRequest(t, makerKey, "dup-1", true, 1000, 100, 1)
	if _, err := e.svc.PlaceOrder(ctx, req); err != nil {
		t.Fatalf("first place: %v", err)
	}
	if _, err := e.svc.PlaceOrder(ctx, req); err != nil {
		t.Fatalf("duplicate place should not error: %v", err)
	}
	required := margin.RequiredMargin(big.NewInt(1000), big.NewInt(100))
	if acc := e.balance(t, makerAddr); acc.OrderReserved.Cmp(required) != 0 {
		t.Fatalf("duplicate submit must not double-reserve: orderReserved=%s want=%s", acc.OrderReserved, required)
	}
}

// TestCancel_DuplicateDoesNotDoubleRelease —— 重复撤单不重复释放。
func TestCancel_DuplicateDoesNotDoubleRelease(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "dup-cancel", true, 1000, 100, 1)); err != nil {
		t.Fatalf("place: %v", err)
	}
	if err := e.cancel(t, makerKey, "dup-cancel"); err != nil {
		t.Fatalf("first cancel: %v", err)
	}
	// 第二次撤单：订单已撤销 → ErrAlreadySettled，不重复释放。
	err := e.cancel(t, makerKey, "dup-cancel")
	if err == nil {
		t.Fatal("expected error on duplicate cancel")
	}
	if acc := e.balance(t, makerAddr); acc.OrderReserved.Sign() != 0 {
		t.Fatalf("orderReserved must stay 0 after duplicate cancel, got %s", acc.OrderReserved)
	}
}

// TestCancel_OtherUsersOrderRejected —— 用户用自己私钥签撤单去撤他人订单，必须失败。
func TestCancel_OtherUsersOrderRejected(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	victimKey := newKey(t)
	attackerKey := newKey(t)
	victimAddr := crypto.PubkeyToAddress(victimKey.PublicKey)
	attackerAddr := crypto.PubkeyToAddress(attackerKey.PublicKey)
	e.fund(t, victimAddr, 1_000_000_000)
	e.fund(t, attackerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, victimKey, "victim-order", true, 1000, 100, 1)); err != nil {
		t.Fatalf("victim place: %v", err)
	}

	// 攻击者对自己的地址签撤单，试图撤 victim 的订单。
	nonce := int64(1)
	expiry := time.Now().Add(time.Hour).Unix()
	attackerSig := e.signCancel(t, attackerKey, "victim-order", nonce, expiry)
	err := e.svc.CancelOrder(ctx, "victim-order", attackerAddr.Hex(), attackerSig,
		strconv.FormatInt(nonce, 10), strconv.FormatInt(expiry, 10))
	if err != ErrOrderNotOwned {
		t.Fatalf("expected ErrOrderNotOwned, got %v", err)
	}
	// 订单仍在簿、保证金仍冻结。
	if _, ok := e.ob.GetOrder("victim-order"); !ok {
		t.Fatal("victim order must remain in book")
	}
	if acc := e.balance(t, victimAddr); acc.OrderReserved.Sign() == 0 {
		t.Fatal("victim margin must stay reserved")
	}
}

// TestCancel_ForgedMakerRejected —— 把 maker 参数伪造成 victim，但用攻击者私钥签名，必须失败。
func TestCancel_ForgedMakerRejected(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	victimKey := newKey(t)
	attackerKey := newKey(t)
	victimAddr := crypto.PubkeyToAddress(victimKey.PublicKey)
	e.fund(t, victimAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, victimKey, "victim-order2", true, 1000, 100, 1)); err != nil {
		t.Fatalf("victim place: %v", err)
	}

	// 声称 maker=victim（URL 参数），但用攻击者私钥对 (victim, orderId, ...) 签名 → 恢复出攻击者 != victim。
	nonce := int64(1)
	expiry := time.Now().Add(time.Hour).Unix()
	digest := auth.CancelDigest(victimAddr, "victim-order2", big.NewInt(nonce), big.NewInt(expiry), e.chainID, e.dexAddr)
	sig, err := crypto.Sign(digest.Bytes(), attackerKey)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	sig[64] += 27

	err = e.svc.CancelOrder(ctx, "victim-order2", victimAddr.Hex(), "0x"+common.Bytes2Hex(sig),
		strconv.FormatInt(nonce, 10), strconv.FormatInt(expiry, 10))
	if err == nil {
		t.Fatal("forged maker signature must be rejected")
	}
	if _, ok := e.ob.GetOrder("victim-order2"); !ok {
		t.Fatal("victim order must remain in book after forged cancel")
	}
}

// TestCancel_ExpiredSignatureRejected —— 过期撤单签名失败。
func TestCancel_ExpiredSignatureRejected(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "exp-order", true, 1000, 100, 1)); err != nil {
		t.Fatalf("place: %v", err)
	}
	nonce := int64(1)
	expiry := time.Now().Add(-time.Hour).Unix() // 已过期
	sig := e.signCancel(t, makerKey, "exp-order", nonce, expiry)
	err := e.svc.CancelOrder(ctx, "exp-order", makerAddr.Hex(), sig,
		strconv.FormatInt(nonce, 10), strconv.FormatInt(expiry, 10))
	if err == nil {
		t.Fatal("expired cancel signature must be rejected")
	}
	if _, ok := e.ob.GetOrder("exp-order"); !ok {
		t.Fatal("order must remain in book after expired cancel")
	}
}

// TestCancel_FilledOrderRejected —— 已完全成交的订单不能撤销。
func TestCancel_FilledOrderRejected(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	takerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	takerAddr := crypto.PubkeyToAddress(takerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)
	e.fund(t, takerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "filled-order", false, 1000, 100, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, takerKey, "filled-taker", true, 1000, 100, 1)); err != nil {
		t.Fatalf("taker place: %v", err)
	}
	if err := e.cancel(t, makerKey, "filled-order"); err != ErrAlreadySettled {
		t.Fatalf("expected ErrAlreadySettled cancelling filled order, got %v", err)
	}
	// 已成交仓位保证金不能被释放。
	required := margin.RequiredMargin(big.NewInt(1000), big.NewInt(100))
	if acc := e.balance(t, makerAddr); acc.PositionReserved.Cmp(required) != 0 {
		t.Fatalf("filled order positionReserved must stay %s, got %s", required, acc.PositionReserved)
	}
}

// TestHalted_RejectsNewOrders_AndRecovers —— 订单簿隔离后拒绝新订单，恢复后可用。
func TestHalted_RejectsNewOrders_AndRecovers(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	makerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "h-rest", true, 1000, 100, 1)); err != nil {
		t.Fatalf("place resting order: %v", err)
	}

	// 模拟撮合持久化失败后的隔离。
	e.st.Halt("simulated persistence failure")
	if !e.st.IsHalted() {
		t.Fatal("store should be halted")
	}

	// 新订单必须被拒绝，且不进入订单簿、不冻结新保证金。
	before := e.balance(t, makerAddr)
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "h-rejected", true, 1000, 50, 2)); err != ErrTradingHalted {
		t.Fatalf("expected ErrTradingHalted, got %v", err)
	}
	if _, ok := e.ob.GetOrder("h-rejected"); ok {
		t.Fatal("rejected order must not enter book while halted")
	}
	after := e.balance(t, makerAddr)
	if after.OrderReserved.Cmp(before.OrderReserved) != 0 {
		t.Fatalf("halted store must not reserve new margin: before=%s after=%s", before.OrderReserved, after.OrderReserved)
	}

	// 恢复：重建订单簿后解除隔离。
	if err := e.st.Recover(ctx); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if e.st.IsHalted() {
		t.Fatal("store should not be halted after recover")
	}
	// 恢复后可以继续下单。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "h-after", true, 1000, 50, 3)); err != nil {
		t.Fatalf("place after recover: %v", err)
	}
}

// TestMatchPersistenceFailure_Halts —— 真实 PG 写入失败后订单簿进入安全隔离，保证金不被错误释放。
func TestMatchPersistenceFailure_Halts(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	// 临时移除 fills 表，使成交落库失败。
	if _, err := e.st.DB().ExecContext(ctx, `ALTER TABLE fills RENAME TO fills_halt_backup`); err != nil {
		t.Fatalf("rename fills: %v", err)
	}
	t.Cleanup(func() {
		_, _ = e.st.DB().ExecContext(context.Background(), `ALTER TABLE fills_halt_backup RENAME TO fills`)
	})

	makerKey := newKey(t)
	takerKey := newKey(t)
	makerAddr := crypto.PubkeyToAddress(makerKey.PublicKey)
	takerAddr := crypto.PubkeyToAddress(takerKey.PublicKey)
	e.fund(t, makerAddr, 1_000_000_000)
	e.fund(t, takerAddr, 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, makerKey, "pf-maker", false, 1000, 100, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}

	// taker 触发撮合 → fills 落库失败 → 隔离。
	_, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, takerKey, "pf-taker", true, 1000, 100, 1))
	if err != ErrTradingHalted {
		t.Fatalf("expected ErrTradingHalted on persistence failure, got %v", err)
	}
	if !e.st.IsHalted() {
		t.Fatal("store must be halted after fill persistence failure")
	}
	// 资金状态不确定：taker 的保证金不得被释放/迁移到仓位（仍停留在 OrderReserved）。
	tAcc := e.balance(t, takerAddr)
	if tAcc.PositionReserved.Sign() != 0 {
		t.Fatalf("taker positionReserved must not move on uncertain failure, got %s", tAcc.PositionReserved)
	}
	if tAcc.OrderReserved.Sign() == 0 {
		t.Fatal("taker orderReserved should stay reserved (conservative) on uncertain failure")
	}
	// 隔离期间拒绝新订单。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, takerKey, "pf-blocked", true, 1000, 10, 2)); err != ErrTradingHalted {
		t.Fatalf("expected ErrTradingHalted while halted, got %v", err)
	}

	// 恢复 fills 表并重建订单簿。
	if _, err := e.st.DB().ExecContext(ctx, `ALTER TABLE fills_halt_backup RENAME TO fills`); err != nil {
		t.Fatalf("restore fills: %v", err)
	}
	if err := e.st.Recover(ctx); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if e.st.IsHalted() {
		t.Fatal("store should not be halted after recover")
	}
}

// ---------- Stage 5B-1：订单幂等 / STP / 订单状态 ----------

func (e *testEnv) orderRow(t *testing.T, id string) (status, filledQty string, ok bool) {
	t.Helper()
	var s, fq string
	err := e.st.DB().QueryRowContext(context.Background(),
		`SELECT status, filled_qty::text FROM orders WHERE id=$1`, id).Scan(&s, &fq)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false
	}
	if err != nil {
		t.Fatalf("orderRow %s: %v", id, err)
	}
	return s, fq, true
}

func (e *testEnv) orderCount(t *testing.T, id string) int {
	t.Helper()
	var n int
	if err := e.st.DB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM orders WHERE id=$1`, id).Scan(&n); err != nil {
		t.Fatalf("orderCount %s: %v", id, err)
	}
	return n
}

func (e *testEnv) fillCount(t *testing.T, id string) int {
	t.Helper()
	var n int
	if err := e.st.DB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1`, id).Scan(&n); err != nil {
		t.Fatalf("fillCount %s: %v", id, err)
	}
	return n
}

// TestPlaceOrder_IDConflict_DifferentParams —— 同订单 ID 参数不同/用户不同，明确拒绝，不覆盖。
func TestPlaceOrder_IDConflict_DifferentParams(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	keyA := newKey(t)
	keyB := newKey(t)
	addrA := crypto.PubkeyToAddress(keyA.PublicKey)
	e.fund(t, addrA, 1_000_000_000)
	e.fund(t, crypto.PubkeyToAddress(keyB.PublicKey), 1_000_000_000)

	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyA, "conflict-1", true, 1000, 10, 1)); err != nil {
		t.Fatalf("first place: %v", err)
	}
	// 同 ID + 同用户但参数（qty）不同 -> 拒绝。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyA, "conflict-1", true, 1000, 20, 2)); !errors.Is(err, ErrOrderIDConflict) {
		t.Fatalf("different params: want ErrOrderIDConflict, got %v", err)
	}
	// 同 ID + 不同用户 -> 拒绝。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyB, "conflict-1", true, 1000, 10, 3)); !errors.Is(err, ErrOrderIDConflict) {
		t.Fatalf("different user: want ErrOrderIDConflict, got %v", err)
	}
	if n := e.orderCount(t, "conflict-1"); n != 1 {
		t.Fatalf("order row count: want 1, got %d", n)
	}
	// 只有第一笔的冻结，不因冲突请求重复冻结。
	required := margin.RequiredMargin(big.NewInt(1000), big.NewInt(10))
	if acc := e.balance(t, addrA); acc.OrderReserved.Cmp(required) != 0 {
		t.Fatalf("orderReserved: want %s, got %s", required, acc.OrderReserved)
	}
}

// TestPlaceOrder_ConcurrentDuplicateSingleOrder —— 并发重复提交同一订单，只创建一条订单、一次冻结、不重复撮合。
func TestPlaceOrder_ConcurrentDuplicateSingleOrder(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()

	key := newKey(t)
	addr := crypto.PubkeyToAddress(key.PublicKey)
	e.fund(t, addr, 1_000_000_000)
	req := e.signedOrderRequest(t, key, "concurrent-dup", true, 1000, 10, 1)

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = e.svc.PlaceOrder(context.Background(), req)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		// 极端竞态下可能返回 ErrOrderNotFound（claim 冲突但记录暂不可见），但绝不应重复创建/撮合。
		if err != nil && !errors.Is(err, ErrOrderNotFound) {
			t.Fatalf("concurrent place[%d] unexpected error: %v", i, err)
		}
	}
	if c := e.orderCount(t, "concurrent-dup"); c != 1 {
		t.Fatalf("concurrent duplicate must create exactly 1 order row, got %d", c)
	}
	if c := e.fillCount(t, "concurrent-dup"); c != 0 {
		t.Fatalf("resting order should have 0 fills, got %d", c)
	}
	required := margin.RequiredMargin(big.NewInt(1000), big.NewInt(10))
	if acc := e.balance(t, addr); acc.OrderReserved.Cmp(required) != 0 {
		t.Fatalf("concurrent duplicate must not double-reserve: orderReserved=%s want=%s", acc.OrderReserved, required)
	}
}

// TestPlaceOrder_SelfTradeCancelRemainder —— 同用户 maker/taker：不产生 Fill，取消 taker 剩余并释放其冻结。
func TestPlaceOrder_SelfTradeCancelRemainder(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	key := newKey(t)
	addr := crypto.PubkeyToAddress(key.PublicKey)
	e.fund(t, addr, 1_000_000_000)

	// maker：同用户卖出 10 @1000（挂单）。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, key, "self-mk", false, 1000, 10, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}
	// taker：同一用户买入 10 @1000 -> 自成交防护，取消剩余。
	res, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, key, "self-tk", true, 1000, 10, 2))
	if err != nil {
		t.Fatalf("self-trade place: %v", err)
	}
	if res.Status != "CANCELLED" {
		t.Fatalf("self-trade taker status: want CANCELLED, got %s", res.Status)
	}
	if len(res.Fills) != 0 || e.fillCount(t, "self-tk") != 0 {
		t.Fatalf("self-trade must not create fills")
	}
	if _, ok := e.ob.GetOrder("self-tk"); ok {
		t.Fatalf("cancelled taker must not rest in book")
	}
	if st, fq, ok := e.orderRow(t, "self-tk"); !ok || st != "CANCELLED" || fq != "0" {
		t.Fatalf("self-tk row: want CANCELLED/0, got status=%s filled=%s ok=%v", st, fq, ok)
	}
	if st, _, ok := e.orderRow(t, "self-mk"); !ok || st != "OPEN" {
		t.Fatalf("self-mk row: want OPEN, got status=%s ok=%v", st, ok)
	}
	// taker 冻结应全部释放，仅剩 maker 的冻结。
	required := margin.RequiredMargin(big.NewInt(1000), big.NewInt(10))
	if acc := e.balance(t, addr); acc.OrderReserved.Cmp(required) != 0 {
		t.Fatalf("after STP only maker reservation should remain: orderReserved=%s want=%s", acc.OrderReserved, required)
	}
	if acc := e.balance(t, addr); acc.PositionReserved.Sign() != 0 {
		t.Fatalf("self-trade must not move margin to position: positionReserved=%s", acc.PositionReserved)
	}
}

// TestPlaceOrder_SelfTradeAfterLegalFill —— 先与不同用户成交，再遇同用户 maker：保留合法成交，只取消剩余。
func TestPlaceOrder_SelfTradeAfterLegalFill(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	keyU := newKey(t) // 用户 U（既挂单又主动买）
	keyB := newKey(t) // 用户 B（另一个 maker）
	addrU := crypto.PubkeyToAddress(keyU.PublicKey)
	addrB := crypto.PubkeyToAddress(keyB.PublicKey)
	e.fund(t, addrU, 1_000_000_000)
	e.fund(t, addrB, 1_000_000_000)

	// 卖盘 FIFO：B 卖 4 @1000，随后 U 卖 6 @1000。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyB, "s-b", false, 1000, 4, 1)); err != nil {
		t.Fatalf("B maker: %v", err)
	}
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyU, "s-u", false, 1000, 6, 2)); err != nil {
		t.Fatalf("U maker: %v", err)
	}
	// U 买 10 @1000：先吃 B 的 4，再遇自己的卖单 -> 取消剩余 6。
	res, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyU, "b-u", true, 1000, 10, 3))
	if err != nil {
		t.Fatalf("U taker: %v", err)
	}
	if res.Status != "CANCELLED" {
		t.Fatalf("status: want CANCELLED, got %s", res.Status)
	}
	if len(res.Fills) != 1 || res.Fills[0].MakerOrderID != "s-b" || res.Fills[0].Qty != "4" {
		t.Fatalf("want exactly 1 legal fill with s-b qty=4, got %+v", res.Fills)
	}
	// 订单状态与累计成交量。
	if st, fq, _ := e.orderRow(t, "s-b"); st != "FILLED" || fq != "4" {
		t.Fatalf("s-b: want FILLED/4, got %s/%s", st, fq)
	}
	if st, fq, _ := e.orderRow(t, "b-u"); st != "CANCELLED" || fq != "4" {
		t.Fatalf("b-u: want CANCELLED/4, got %s/%s", st, fq)
	}
	if st, fq, _ := e.orderRow(t, "s-u"); st != "OPEN" || fq != "0" {
		t.Fatalf("s-u: want OPEN/0, got %s/%s", st, fq)
	}
	// 资金：U 的 taker 成交 4 转为仓位保证金、剩余 6 释放；U 另有 s-u 的 6 冻结。
	uAcc := e.balance(t, addrU)
	wantUOrderReserved := margin.RequiredMargin(big.NewInt(1000), big.NewInt(6))
	wantUPositionReserved := margin.RequiredMargin(big.NewInt(1000), big.NewInt(4))
	if uAcc.OrderReserved.Cmp(wantUOrderReserved) != 0 {
		t.Fatalf("U orderReserved: want %s, got %s", wantUOrderReserved, uAcc.OrderReserved)
	}
	if uAcc.PositionReserved.Cmp(wantUPositionReserved) != 0 {
		t.Fatalf("U positionReserved: want %s, got %s", wantUPositionReserved, uAcc.PositionReserved)
	}
	bAcc := e.balance(t, addrB)
	if bAcc.OrderReserved.Sign() != 0 || bAcc.PositionReserved.Cmp(wantUPositionReserved) != 0 {
		t.Fatalf("B buckets: want orderReserved=0 positionReserved=%s, got %s/%s",
			wantUPositionReserved, bAcc.OrderReserved, bAcc.PositionReserved)
	}
}

// TestOrderStatus_PartialAndFilled —— 部分成交 PARTIAL、累计成交量正确、全部成交 FILLED、撤单 CANCELLED。
func TestOrderStatus_PartialAndFilled(t *testing.T) {
	e := setupEnv(t)
	defer e.closer()
	ctx := context.Background()

	keyM := newKey(t)
	keyT := newKey(t)
	e.fund(t, crypto.PubkeyToAddress(keyM.PublicKey), 1_000_000_000)
	e.fund(t, crypto.PubkeyToAddress(keyT.PublicKey), 1_000_000_000)

	// maker 挂 10。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyM, "m-10", false, 1000, 10, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}
	if st, fq, _ := e.orderRow(t, "m-10"); st != "OPEN" || fq != "0" {
		t.Fatalf("resting maker: want OPEN/0, got %s/%s", st, fq)
	}
	// taker 买 4 -> maker PARTIAL/4，taker FILLED/4。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyT, "t-4", true, 1000, 4, 1)); err != nil {
		t.Fatalf("taker4: %v", err)
	}
	if st, fq, _ := e.orderRow(t, "m-10"); st != "PARTIAL" || fq != "4" {
		t.Fatalf("maker after partial: want PARTIAL/4, got %s/%s", st, fq)
	}
	if st, fq, _ := e.orderRow(t, "t-4"); st != "FILLED" || fq != "4" {
		t.Fatalf("taker4: want FILLED/4, got %s/%s", st, fq)
	}
	// taker 再买 6 -> maker 累计 10 -> FILLED。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyT, "t-6", true, 1000, 6, 2)); err != nil {
		t.Fatalf("taker6: %v", err)
	}
	if st, fq, _ := e.orderRow(t, "m-10"); st != "FILLED" || fq != "10" {
		t.Fatalf("maker after full: want FILLED/10, got %s/%s", st, fq)
	}
	// 新挂单后撤单 -> CANCELLED。
	if _, err := e.svc.PlaceOrder(ctx, e.signedOrderRequest(t, keyM, "m-cancel", true, 900, 5, 3)); err != nil {
		t.Fatalf("cancelable place: %v", err)
	}
	if err := e.cancel(t, keyM, "m-cancel"); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if st, fq, _ := e.orderRow(t, "m-cancel"); st != "CANCELLED" || fq != "0" {
		t.Fatalf("cancelled order: want CANCELLED/0, got %s/%s", st, fq)
	}
}
