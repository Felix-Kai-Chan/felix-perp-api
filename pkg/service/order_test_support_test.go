package service

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"math/big"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"felix-perp-engine/pkg/signing"
	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const formalTestPrice int64 = 10_000_000_000_000

// serviceTestDatabase 是测试使用的 PostgreSQL 数据库名，由每个集成测试在连接时硬校验。
const serviceTestDatabase = "felix_perp_test"

var (
	formalChainID   = big.NewInt(31337)
	formalDexAddr   = common.HexToAddress("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90")
	formalBaseToken = common.HexToAddress("0xc1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1")
	formalQuoteTok  = common.HexToAddress("0xd1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1")
)

func formalKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	return k
}

// formalSignedRequest 构造并签名一个订单请求；expiry 默认一小时后。
func formalSignedRequest(t *testing.T, key *ecdsa.PrivateKey, clientID string, isLong bool, price, qty, nonce int64) *types.OrderRequest {
	t.Helper()
	return formalSignedRequestWithExpiry(t, key, clientID, isLong, price, qty, nonce, time.Now().Add(time.Hour).Unix())
}

func formalSignedRequestWithExpiry(t *testing.T, key *ecdsa.PrivateKey, clientID string, isLong bool, price, qty, nonce, expiry int64) *types.OrderRequest {
	t.Helper()
	maker := crypto.PubkeyToAddress(key.PublicKey)
	o := &signing.Order{
		Maker:      maker,
		Taker:      common.Address{},
		BaseToken:  formalBaseToken,
		QuoteToken: formalQuoteTok,
		IsLong:     isLong,
		Price:      big.NewInt(price),
		Qty:        big.NewInt(qty),
		Nonce:      big.NewInt(nonce),
		Expiry:     big.NewInt(expiry),
		FeeRate:    big.NewInt(0),
	}
	sig, err := signing.SignOrder(o, key, formalChainID, formalDexAddr)
	if err != nil {
		t.Fatalf("sign order: %v", err)
	}
	return &types.OrderRequest{
		ClientOrderID: clientID,
		Symbol:        "BTC-PERP",
		Maker:         maker.Hex(),
		Taker:         common.Address{}.Hex(),
		BaseToken:     formalBaseToken.Hex(),
		QuoteToken:    formalQuoteTok.Hex(),
		IsLong:        isLong,
		Price:         strconv.FormatInt(price, 10),
		Qty:           strconv.FormatInt(qty, 10),
		Nonce:         strconv.FormatInt(nonce, 10),
		Expiry:        expiry,
		FeeRate:       "0",
		Signature:     "0x" + common.Bytes2Hex(sig),
	}
}

// formalSignedRequestTIF 按指定 TIF 签名订单（TIF 已纳入 EIP-712 载荷）。
func formalSignedRequestTIF(t *testing.T, key *ecdsa.PrivateKey, clientID string, isLong bool, price, qty, nonce int64, tif string) *types.OrderRequest {
	t.Helper()
	maker := crypto.PubkeyToAddress(key.PublicKey)
	code := int64(0)
	switch tif {
	case "IOC":
		code = 1
	case "FOK":
		code = 2
	}
	expiry := time.Now().Add(time.Hour).Unix()
	o := &signing.Order{
		Maker:       maker,
		Taker:       common.Address{},
		BaseToken:   formalBaseToken,
		QuoteToken:  formalQuoteTok,
		IsLong:      isLong,
		Price:       big.NewInt(price),
		Qty:         big.NewInt(qty),
		Nonce:       big.NewInt(nonce),
		Expiry:      big.NewInt(expiry),
		FeeRate:     big.NewInt(0),
		TimeInForce: big.NewInt(code),
	}
	sig, err := signing.SignOrder(o, key, formalChainID, formalDexAddr)
	if err != nil {
		t.Fatalf("sign order: %v", err)
	}
	return &types.OrderRequest{
		ClientOrderID: clientID,
		Symbol:        "BTC-PERP",
		Maker:         maker.Hex(),
		Taker:         common.Address{}.Hex(),
		BaseToken:     formalBaseToken.Hex(),
		QuoteToken:    formalQuoteTok.Hex(),
		IsLong:        isLong,
		Price:         strconv.FormatInt(price, 10),
		Qty:           strconv.FormatInt(qty, 10),
		Nonce:         strconv.FormatInt(nonce, 10),
		Expiry:        expiry,
		FeeRate:       "0",
		TimeInForce:   tif,
		Signature:     "0x" + common.Bytes2Hex(sig),
	}
}

// formalSignedTIFRequest 以指定 TIF 签署订单（TIF 已纳入 EIP-712 签名载荷）。
func formalSignedTIFRequest(t *testing.T, key *ecdsa.PrivateKey, clientID string, isLong bool, price, qty, nonce int64, tif obtypes.TimeInForce) *types.OrderRequest {
	t.Helper()
	expiry := time.Now().Add(time.Hour).Unix()
	maker := crypto.PubkeyToAddress(key.PublicKey)
	code := big.NewInt(0)
	switch tif {
	case obtypes.TimeInForceIOC:
		code = big.NewInt(1)
	case obtypes.TimeInForceFOK:
		code = big.NewInt(2)
	}
	o := &signing.Order{
		Maker:       maker,
		Taker:       common.Address{},
		BaseToken:   formalBaseToken,
		QuoteToken:  formalQuoteTok,
		IsLong:      isLong,
		Price:       big.NewInt(price),
		Qty:         big.NewInt(qty),
		Nonce:       big.NewInt(nonce),
		Expiry:      big.NewInt(expiry),
		FeeRate:     big.NewInt(0),
		TimeInForce: code,
	}
	sig, err := signing.SignOrder(o, key, formalChainID, formalDexAddr)
	if err != nil {
		t.Fatalf("sign order: %v", err)
	}
	return &types.OrderRequest{
		ClientOrderID: clientID,
		Symbol:        "BTC-PERP",
		Maker:         maker.Hex(),
		Taker:         common.Address{}.Hex(),
		BaseToken:     formalBaseToken.Hex(),
		QuoteToken:    formalQuoteTok.Hex(),
		IsLong:        isLong,
		Price:         strconv.FormatInt(price, 10),
		Qty:           strconv.FormatInt(qty, 10),
		Nonce:         strconv.FormatInt(nonce, 10),
		Expiry:        expiry,
		FeeRate:       "0",
		TimeInForce:   string(tif),
		Signature:     "0x" + common.Bytes2Hex(sig),
	}
}

func formalVerifier() *auth.Verifier {
	return auth.NewVerifier(formalChainID, formalDexAddr)
}

// ---------- 单元测试用最小替身（不接触数据库） ----------

type stubVerifier struct {
	recovered common.Address
	err       error
}

func (v *stubVerifier) Verify(order *auth.SignedOrder) (common.Address, error) {
	if v.err != nil {
		return common.Address{}, v.err
	}
	if v.recovered == (common.Address{}) && order != nil {
		return order.Maker, nil
	}
	return v.recovered, nil
}

func (v *stubVerifier) VerifyCancel(sigHex string, maker common.Address, orderID string, nonce, expiry *big.Int) (common.Address, error) {
	if v.err != nil {
		return common.Address{}, v.err
	}
	return maker, nil
}

type stubRepo struct {
	claimCalled     int32
	releaseCalled   int32
	ensureCalled    int32
	finalizeCalled  int32
	finalizedStatus string
	claimResult     bool
	claimErr        error
	releaseResult   bool
	releaseErr      error
	stored          StoredOrder
	storedOK        bool
	storedSig       StoredSignature
	storedSigOK     bool
	ensureErr       error
	loadErr         error
	loadCalled      int32
	lastClaimed     *ClaimedOrder
	fillCount       int
	appliedCount    int
	nonceUsed       bool
	nonceErr        error
}

func (r *stubRepo) Claim(ctx context.Context, o *ClaimedOrder) (bool, error) {
	atomic.AddInt32(&r.claimCalled, 1)
	if r.claimResult {
		oc := *o
		oc.Price = new(big.Int).Set(o.Price)
		oc.Qty = new(big.Int).Set(o.Qty)
		oc.Nonce = new(big.Int).Set(o.Nonce)
		r.lastClaimed = &oc
	}
	return r.claimResult, r.claimErr
}

func (r *stubRepo) Load(ctx context.Context, id string) (StoredOrder, bool, error) {
	if r.loadErr != nil {
		return StoredOrder{}, false, r.loadErr
	}
	if r.lastClaimed != nil && r.lastClaimed.ID == id {
		o := r.lastClaimed
		return StoredOrder{
			ID:        o.ID,
			UserAddr:  o.Maker.Hex(),
			Side:      sideString(o.IsLong),
			Price:     o.Price.String(),
			Qty:       o.Qty.String(),
			Status:    OrderStatusClaimed,
			FilledQty: "0",
			Expiry:    o.Expiry,
		}, true, nil
	}
	return r.stored, r.storedOK, nil
}

func (r *stubRepo) LoadSignature(ctx context.Context, id string) (StoredSignature, bool, error) {
	return r.storedSig, r.storedSigOK, nil
}

func (r *stubRepo) EnsureSignature(ctx context.Context, o *ClaimedOrder) error {
	atomic.AddInt32(&r.ensureCalled, 1)
	return r.ensureErr
}

func (r *stubRepo) FinalizeClaim(ctx context.Context, id, status string) error {
	atomic.AddInt32(&r.finalizeCalled, 1)
	r.finalizedStatus = status
	return nil
}

func (r *stubRepo) ReleaseClaim(ctx context.Context, id string) (bool, error) {
	atomic.AddInt32(&r.releaseCalled, 1)
	return r.releaseResult, r.releaseErr
}

func (r *stubRepo) LoadCancel(ctx context.Context, id string) (StoredOrder, bool, error) {
	atomic.AddInt32(&r.loadCalled, 1)
	return r.Load(ctx, id)
}

func (r *stubRepo) NonceUsed(ctx context.Context, maker, nonce, excludeOrderID string) (bool, error) {
	return r.nonceUsed, r.nonceErr
}

func (r *stubRepo) FillStats(ctx context.Context, orderID string) (FillStats, error) {
	return FillStats{OrderID: orderID, FillCount: r.fillCount, AppliedCount: r.appliedCount}, nil
}

type stubFills struct {
	fills []types.FillResult
	err   error
}

func (f *stubFills) FillsByOrder(ctx context.Context, orderID string) ([]types.FillResult, error) {
	return f.fills, f.err
}

type recordingExecutor struct {
	calls   int32
	err     error
	capture *ClaimedOrder
}

func (e *recordingExecutor) Execute(ctx context.Context, o *ClaimedOrder) (*types.OrderResult, error) {
	atomic.AddInt32(&e.calls, 1)
	e.capture = o
	if e.err != nil {
		return nil, e.err
	}
	return &types.OrderResult{ClientOrderID: o.ID, Status: "OPEN"}, nil
}

type stubHalt struct{ halted bool }

func (h *stubHalt) IsHalted() bool { return h.halted }

type stubGate struct{ err error }

func (g *stubGate) AllowNewOrder(ctx context.Context) error { return g.err }

func formalTestID(prefix string, n int) string {
	return fmt.Sprintf("%s%d", prefix, n)
}
