package service

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"os"
	"strconv"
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
