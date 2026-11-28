package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/chantrumps/felix-perp-api/pkg/types"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
)

// ClaimedOrder 是一次成功 Claim 的订单事实快照，交给执行阶段消费。
// 它只包含签名覆盖的字段与执行策略，不允许执行阶段重新解释或改写。
type ClaimedOrder struct {
	ID          string
	Maker       common.Address
	Taker       common.Address
	BaseToken   common.Address
	QuoteToken  common.Address
	IsLong      bool
	Price       *big.Int // internal orderbook scale (1e8 price, legacy qty)
	Qty         *big.Int // internal orderbook scale
	SignedPrice *big.Int // original EIP-712 price (1e18)
	SignedQty   *big.Int // original EIP-712 qty (1e18)
	Nonce       *big.Int
	Expiry      int64
	Symbol      string
	TIF         obtypes.TimeInForce
	FeeRate     *big.Int
	Signature   []byte
}

// StoredOrder 是 orders 行的只读快照，用于幂等参数比较与响应组装。
type StoredOrder struct {
	ID        string
	UserAddr  string
	Side      string
	Price     string
	Qty       string
	Status    string
	FilledQty string
	Expiry    int64
}

// StoredSignature 是 order_signatures 行的只读快照，用于签名级幂等比较。
type StoredSignature struct {
	Maker  string
	IsLong bool
	Price  string
	Qty    string
	Nonce  string
	Expiry int64
	Tif    uint8
}

// OrderEntry 是正式 Service 的订单入口：参数校验 → 验签 → TIF 授权检查 → 订单 ID Claim
// → 幂等判定 → 交给执行阶段。入口本身不冻结保证金、不撮合、不撤单。
type OrderEntry struct {
	verifier SignatureVerifier
	repo     OrderRepository
	fills    FillReader
	exec     OrderExecutionPort
	gate     TradingGate
	risk     OrderRisk
	cancel   CancelPort
	locker   Locker
}

// NewOrderEntry 组装订单入口。exec 为 nil 表示执行阶段尚未接入：
// 新订单在 Claim 之后会被安全回滚并返回 ErrExecutionNotReady，不会留下空订单。
func NewOrderEntry(verifier SignatureVerifier, repo OrderRepository, fills FillReader, exec OrderExecutionPort, gate TradingGate, cancel CancelPort, locker Locker, risks ...OrderRisk) *OrderEntry {
	entry := &OrderEntry{verifier: verifier, repo: repo, fills: fills, exec: exec, gate: gate, cancel: cancel, locker: locker}
	if len(risks) > 0 {
		entry.risk = risks[0]
	}
	return entry
}

// SetRisk 注入签名验证后的订单风险检查器。风险检查发生在 Claim 之前。
func (e *OrderEntry) SetRisk(risk OrderRisk) { e.risk = risk }

// PlaceOrder 是正式下单入口。同一订单 ID 的请求全库只有一次业务效果。
func (e *OrderEntry) PlaceOrder(ctx context.Context, req *types.OrderRequest) (*types.OrderResult, error) {
	if req == nil {
		return nil, fmt.Errorf("%w: nil order request", ErrInvalidRequest)
	}
	if e.verifier == nil || e.repo == nil {
		return nil, fmt.Errorf("%w: order entry not wired", ErrExecutionNotReady)
	}

	// Validate 会规范化 TIF / symbol，因此在副本上进行：入口不得修改调用方的请求对象，
	// 否则同一请求被并发提交时会产生数据竞争。
	cmd := *req
	if err := cmd.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	if e.gate != nil {
		if err := e.gate.AllowNewOrder(ctx); err != nil {
			return nil, err
		}
	}

	signed, err := cmd.ToSignedOrder()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	recovered, err := e.verifier.Verify(signed)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSignatureInvalid, err)
	}

	// TIF 已包含在签名载荷内：执行策略只能来自被签名的字段，且必须与请求一致。
	// 任何签名后修改 TIF 的尝试都会在上面的验签阶段失败；此处再做一次显式一致性检查，
	// 并在 Claim 之前拒绝非法策略，确保不创建任何业务状态。
	tif, err := authorizedTimeInForce(signed.TimeInForce, cmd.TimeInForce)
	if err != nil {
		return nil, err
	}

	internalPrice, internalQty, err := toInternalOrderUnits(signed.Price, signed.Qty)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	order := &ClaimedOrder{
		ID:          cmd.ClientOrderID,
		Maker:       recovered,
		Taker:       signed.Taker,
		BaseToken:   signed.BaseToken,
		QuoteToken:  signed.QuoteToken,
		IsLong:      signed.IsLong,
		Price:       internalPrice,
		Qty:         internalQty,
		SignedPrice: new(big.Int).Set(signed.Price),
		SignedQty:   new(big.Int).Set(signed.Qty),
		Nonce:       signed.Nonce,
		Expiry:      signed.Expiry.Int64(),
		Symbol:      cmd.Symbol,
		TIF:         tif,
		FeeRate:     signed.FeeRate,
		Signature:   signed.Signature,
	}

	if e.risk != nil {
		if err := e.risk.Check(ctx, order); err != nil {
			return nil, err
		}
	}

	// Nonce 重放防护：同一签名者的 nonce 只能产生一个订单（不同订单 ID 复用同一 nonce 视为重放）。
	used, err := e.repo.NonceUsed(ctx, recovered.Hex(), signed.Nonce.String(), order.ID)
	if err != nil {
		return nil, fmt.Errorf("check nonce replay: %w", err)
	}
	if used {
		return nil, fmt.Errorf("%w: maker=%s nonce=%s", ErrDuplicateNonce, recovered.Hex(), signed.Nonce.String())
	}

	claimed, err := e.repo.Claim(ctx, order)
	if err != nil {
		return nil, fmt.Errorf("claim order: %w", err)
	}
	if !claimed {
		return e.resolveDuplicate(ctx, order)
	}

	if e.exec == nil {
		// 执行阶段未接入：回滚 Claim，保持「要么完整下单、要么无任何订单」。
		if _, rerr := e.repo.ReleaseClaim(ctx, order.ID); rerr != nil {
			return nil, fmt.Errorf("rollback claim: %w", rerr)
		}
		return nil, ErrExecutionNotReady
	}
	result, err := e.exec.Execute(ctx, order)
	if errors.Is(err, ErrInsufficientFunds) || errors.Is(err, ErrMatchNoSideEffects) {
		if _, releaseErr := e.repo.ReleaseClaim(ctx, order.ID); releaseErr != nil {
			return nil, fmt.Errorf("%w: release rejected order claim: %v", ErrExecutionUncertain, releaseErr)
		}
	}
	if err != nil {
		return nil, err
	}
	if result == nil {
		return nil, fmt.Errorf("%w: executor returned nil result", ErrExecutionUncertain)
	}
	// Lifecycle 协调：以数据库事实核对执行结果，并只把 CLAIMED 推进到撮合产生的状态。
	rec, ok, err := e.repo.Load(ctx, order.ID)
	if err != nil {
		return nil, fmt.Errorf("%w: load executed order: %v", ErrExecutionUncertain, err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: order %s row missing after execution", ErrExecutionUncertain, order.ID)
	}
	if err := OrderFillConsistency(rec, result); err != nil {
		return nil, err
	}
	if err := e.repo.FinalizeClaim(ctx, order.ID, result.Status); err != nil {
		return nil, fmt.Errorf("%w: finalize claim: %v", ErrExecutionUncertain, err)
	}
	return result, nil
}

// Order signatures use 1e18 price/quantity units for FelixDealer. The matching
// engine retains its established 1e8 price representation; conversion is exact
// and happens only at this API execution boundary.
var orderUnitScale = big.NewInt(1e10)

func toInternalOrderUnits(price18, qty18 *big.Int) (*big.Int, *big.Int, error) {
	if price18 == nil || qty18 == nil {
		return nil, nil, errors.New("nil signed price or qty")
	}
	legacyPriceLimit := big.NewInt(1_000_000_000_000_000)
	if price18.Cmp(legacyPriceLimit) < 0 {
		return new(big.Int).Set(price18), new(big.Int).Set(qty18), nil
	}
	if qty18.Cmp(legacyPriceLimit) < 0 {
		return nil, nil, errors.New("mixed legacy and 1e18 order units")
	}
	price, priceRem := new(big.Int).QuoRem(price18, orderUnitScale, new(big.Int))
	qty, qtyRem := new(big.Int).QuoRem(qty18, orderUnitScale, new(big.Int))
	if priceRem.Sign() != 0 || qtyRem.Sign() != 0 {
		return nil, nil, errors.New("signed price and qty must be exact 1e18-to-internal conversions")
	}
	if price.Sign() <= 0 || qty.Sign() <= 0 {
		return nil, nil, errors.New("signed price and qty must remain positive after conversion")
	}
	return price, qty, nil
}

// resolveDuplicate 处理 Claim 冲突：参数一致则幂等返回既有结果，否则明确冲突。
func (e *OrderEntry) resolveDuplicate(ctx context.Context, order *ClaimedOrder) (*types.OrderResult, error) {
	rec, ok, err := e.repo.Load(ctx, order.ID)
	if err != nil {
		return nil, fmt.Errorf("load existing order: %w", err)
	}
	if !ok {
		// Claim 冲突但订单行不可见：宁可返回可重试错误，也不能重新撮合。
		return nil, fmt.Errorf("%w: id=%s", ErrOrderStateUnavailable, order.ID)
	}
	if !storedOrderMatches(rec, order) {
		return nil, fmt.Errorf("%w: id=%s", ErrOrderIDConflict, order.ID)
	}
	if rec.Status == "CLAIMED" {
		return nil, fmt.Errorf("%w: id=%s", ErrOrderInProgress, order.ID)
	}
	sig, hasSig, err := e.repo.LoadSignature(ctx, order.ID)
	if err != nil {
		return nil, fmt.Errorf("load order signature: %w", err)
	}
	if hasSig && !storedSignatureMatches(sig, order) {
		return nil, fmt.Errorf("%w: id=%s", ErrOrderIDConflict, order.ID)
	}
	if !hasSig {
		// 历史订单缺签名记录（旧链路先写签名、后 claim 的等价场景）：参数已一致，补齐签名。
		if err := e.repo.EnsureSignature(ctx, order); err != nil {
			return nil, fmt.Errorf("ensure order signature: %w", err)
		}
	}
	return e.existingResult(ctx, rec)
}

// existingResult 用既有订单行与成交快照组装幂等响应，不触发任何撮合。
func (e *OrderEntry) existingResult(ctx context.Context, rec StoredOrder) (*types.OrderResult, error) {
	result := &types.OrderResult{ClientOrderID: rec.ID, Status: rec.Status}
	if e.fills != nil {
		fills, err := e.fills.FillsByOrder(ctx, rec.ID)
		if err != nil {
			return nil, fmt.Errorf("load order fills: %w", err)
		}
		result.Fills = fills
	}
	return result, nil
}

// storedOrderMatches 判断重复请求是否与既有订单完全一致。
func storedOrderMatches(rec StoredOrder, order *ClaimedOrder) bool {
	if !strings.EqualFold(rec.UserAddr, order.Maker.Hex()) {
		return false
	}
	if rec.Side != sideString(order.IsLong) {
		return false
	}
	if rec.Expiry != order.Expiry {
		return false
	}
	return decimalEqual(rec.Price, order.Price) && decimalEqual(rec.Qty, order.Qty)
}

// storedSignatureMatches 在签名记录存在时做更强的参数一致性比较（含 nonce）。
// 同一订单 ID 但签名内容不同，说明是两个不同的签名订单，必须拒绝。
func storedSignatureMatches(sig StoredSignature, order *ClaimedOrder) bool {
	if !strings.EqualFold(sig.Maker, order.Maker.Hex()) {
		return false
	}
	if sig.IsLong != order.IsLong {
		return false
	}
	// TIF 已进入签名载荷：同一订单 ID 的签名内容必须一致（含 TIF）。
	if sig.Tif != uint8(tifCode(order.TIF)) {
		return false
	}
	if sig.Expiry != order.Expiry {
		return false
	}
	if !decimalEqual(sig.Nonce, order.Nonce) {
		return false
	}
	return decimalEqual(sig.Price, order.SignedPrice) && decimalEqual(sig.Qty, order.SignedQty)
}

func decimalEqual(stored string, want *big.Int) bool {
	if want == nil {
		return false
	}
	got, ok := new(big.Int).SetString(strings.TrimSpace(stored), 10)
	if !ok {
		return false
	}
	return got.Cmp(want) == 0
}

// sideString 把买卖方向映射到 orders.side 存储值（"buy"/"sell"），与 store 侧一致。
func sideString(isLong bool) string {
	if isLong {
		return "buy"
	}
	return "sell"
}

// 与 API 侧 CommandGateway 的下单方法签名保持一致，切换时无需改动 Handler。
var _ interface {
	PlaceOrder(ctx context.Context, req *types.OrderRequest) (*types.OrderResult, error)
} = (*OrderEntry)(nil)
