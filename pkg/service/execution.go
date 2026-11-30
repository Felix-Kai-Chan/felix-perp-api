package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
)

// MarginReservePort 是执行器使用的最小资金边界；计算仍由 margin.RequiredMargin 负责。
type MarginReservePort interface {
	Reserve(ctx context.Context, user, orderID string, amount, orderQty *big.Int, idemKey string) error
	ReleaseCancel(ctx context.Context, orderID, idemKey string) error
}

// MatchPort 是现有 Matcher.Match 的最小端口，不复制撮合算法。
type MatchPort interface {
	Match(taker *obtypes.Order) ([]*obtypes.Fill, error)
	MatchFOK(taker *obtypes.Order) ([]*obtypes.Fill, bool, error)
}

// ExecutionPersistencePort 是 Matcher 之外唯一需要的持久化能力。
// Matcher 自己负责 Fill/Add 的提交；Service 只在 STP 终止剩余量时写 Cancel 事件。
type ExecutionPersistencePort interface {
	IsHalted() bool
	Commit(ctx context.Context, ev store.Event) (int64, error)
}

// BasicOrderRisk 是本批次的基础 Risk：市场身份、价格/数量和 maker 身份。
// 价格范围复用 orderbook/pkg/types 的已配置 BTC-PERP 限制，不新增阈值。
type BasicOrderRisk struct{}

func (BasicOrderRisk) Check(ctx context.Context, order *ClaimedOrder) error {
	if order == nil || order.Maker == (common.Address{}) {
		return fmt.Errorf("%w: maker is required", ErrInvalidRequest)
	}
	if order.Symbol != obtypes.DefaultSymbol {
		return fmt.Errorf("%w: unsupported symbol %q", ErrInvalidRequest, order.Symbol)
	}
	if order.Price == nil || order.Qty == nil || order.Price.Sign() <= 0 || order.Qty.Sign() <= 0 {
		return fmt.Errorf("%w: price and qty must be positive", ErrInvalidRequest)
	}
	if err := obtypes.ValidateBTCPerpPrice(order.Price); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	return nil
}

// GTCExecution 负责 Claim 后的 Risk → Reserve → Matcher 编排。
// 它不更新 Position；Store.OnMatch 已按既有事务边界处理 Fill、订单成交量和 Position。
type GTCExecution struct {
	margin     MarginReservePort
	matcher    MatchPort
	store      ExecutionPersistencePort
	book       *book.Orderbook
	fills      FillFactReader
	orderFills FillReader
	clock      func() time.Time
}

// NewGTCExecution 注入现有 Margin、Matcher、Store 和 Orderbook。生产调用应传入真实对象。
func NewGTCExecution(mgr MarginReservePort, m MatchPort, st ExecutionPersistencePort, ob *book.Orderbook, fills FillReader, facts FillFactReader) *GTCExecution {
	return &GTCExecution{margin: mgr, matcher: m, store: st, book: ob, orderFills: fills, fills: facts, clock: time.Now}
}

// NewProductionOrderEntry 组装正式订单入口与本批次真实执行器。
// 它不改变 API 旧 Service 的生产接入；第 4 批再切换 cmd/api。
func NewProductionOrderEntry(verifier SignatureVerifier, repo OrderRepository, fills FillReader, mgr *margin.Manager, m *matcher.Matcher, st *store.Store, ob *book.Orderbook) *OrderEntry {
	if st != nil && mgr != nil {
		st.SetFillMarginHook(mgr)
	}
	var fact FillFactReader
	if fr, ok := fills.(FillFactReader); ok {
		fact = fr
	}
	exec := NewGTCExecution(mgr, m, st, ob, fills, fact)
	entry := NewOrderEntry(verifier, repo, fills, exec, NewHaltGate(st), NewCancelPort(st, ob, repo, mgr), st)
	entry.SetRisk(BasicOrderRisk{})
	return entry
}

// Execute 按签名载荷中的 TIF 执行：GTC 保留既有逻辑；IOC 成交后余量撤销并释放；
// FOK 必须全部成交，否则整单取消并释放全部预留。
func (e *GTCExecution) Execute(ctx context.Context, order *ClaimedOrder) (*types.OrderResult, error) {
	if order == nil {
		return nil, ErrInvalidRequest
	}
	if e.margin == nil || e.matcher == nil || e.store == nil {
		return nil, ErrExecutionNotReady
	}
	if e.store.IsHalted() {
		return nil, ErrTradingHalted
	}

	required := margin.RequiredMargin(order.Price, order.Qty)
	if err := e.margin.Reserve(ctx, order.Maker.Hex(), order.ID, required, order.Qty, fmt.Sprintf(margin.IdemReserve, order.ID)); err != nil {
		if errors.Is(err, margin.ErrInsufficientMargin) {
			return nil, ErrInsufficientFunds
		}
		return nil, fmt.Errorf("reserve margin: %w", err)
	}

	obOrder := &obtypes.Order{
		ID:        order.ID,
		User:      order.Maker,
		Symbol:    order.Symbol,
		Side:      executionSide(order.IsLong),
		Price:     new(big.Int).Set(order.Price),
		Qty:       new(big.Int).Set(order.Qty),
		Expiry:    order.Expiry,
		TIF:       order.TIF,
		Status:    obtypes.StatusOpen,
		CreatedAt: e.clock(),
	}

	switch order.TIF {
	case obtypes.TimeInForceIOC:
		return e.executeIOC(ctx, order, obOrder, required)
	case obtypes.TimeInForceFOK:
		return e.executeFOK(ctx, order, obOrder, required)
	default: // GTC 及未来向后兼容的策略：按既有逻辑执行。
		return e.executeGTC(ctx, order, obOrder, required)
	}
}

// executeGTC 保留第 6A 批已验收的 GTC 执行流程：成交后剩余量挂回本方盘口，
// 仅在 STP/异常时取消剩余量并释放对应预留保证金。
func (e *GTCExecution) executeGTC(ctx context.Context, order *ClaimedOrder, obOrder *obtypes.Order, required *big.Int) (*types.OrderResult, error) {
	fills, err := e.matcher.Match(obOrder)
	if err != nil {
		if e.store.IsHalted() || errors.Is(err, matcher.ErrStoreHalted) {
			return nil, fmt.Errorf("%w: %v", ErrExecutionUncertain, err)
		}
		if e.book != nil {
			if _, present := e.book.GetOrder(order.ID); present {
				return nil, fmt.Errorf("%w: matcher error after order entered book: %v", ErrExecutionUncertain, err)
			}
		}
		if e.fills != nil {
			facts, perr := e.fills.FillFactsByEventID(ctx, []string{
				obtypes.ComputeFillEventID(order.ID, 0),
			})
			if perr != nil || len(facts) > 0 {
				return nil, fmt.Errorf("%w: matcher error with fill state uncertain: %v (read=%v)", ErrExecutionUncertain, err, perr)
			}
		}
		if rerr := e.margin.ReleaseCancel(ctx, order.ID, fmt.Sprintf(margin.IdemReleaseCancel, order.ID)); rerr != nil && !errors.Is(rerr, margin.ErrAlreadyReleased) {
			return nil, fmt.Errorf("%w: match error=%v, release error=%v", ErrExecutionUncertain, err, rerr)
		}
		return nil, fmt.Errorf("%w: %v", ErrMatchNoSideEffects, err)
	}

	result := buildExecutionResult(order, obOrder, fills)
	if e.book != nil && obOrder.Status != obtypes.StatusCancelled && result.RemainingQty != "0" {
		rested, present := e.book.GetOrder(order.ID)
		wantRemaining, ok := new(big.Int).SetString(result.RemainingQty, 10)
		if !present || !ok || rested.Qty == nil || rested.Qty.Cmp(wantRemaining) != 0 {
			return nil, fmt.Errorf("%w: matcher returned remaining order not found in book", ErrExecutionUncertain)
		}
	}
	if e.book != nil && obOrder.Status == obtypes.StatusCancelled {
		if _, present := e.book.GetOrder(order.ID); present {
			return nil, fmt.Errorf("%w: STP taker unexpectedly remained in book", ErrExecutionUncertain)
		}
	}
	if e.fills != nil && len(result.Fills) > 0 {
		eventIDs := make([]string, 0, len(result.Fills))
		for _, fill := range result.Fills {
			eventIDs = append(eventIDs, fill.EventID)
		}
		facts, ferr := e.fills.FillFactsByEventID(ctx, eventIDs)
		if ferr != nil {
			return nil, fmt.Errorf("read persisted fill facts: %w", ferr)
		}
		for i := range result.Fills {
			fillID, ok := facts[result.Fills[i].EventID]
			if !ok {
				return nil, fmt.Errorf("%w: matcher returned fill %s without a persisted database row", ErrExecutionUncertain, result.Fills[i].EventID)
			}
			result.Fills[i].FillID = fillID
		}
	}
	if obOrder.Status == obtypes.StatusCancelled {
		if _, err := e.store.Commit(ctx, store.CancelEventOf(order.ID)); err != nil {
			return nil, fmt.Errorf("%w: persist STP cancellation: %v", ErrExecutionUncertain, err)
		}
		if err := e.margin.ReleaseCancel(ctx, order.ID, fmt.Sprintf(margin.IdemReleaseCancel, order.ID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
			return nil, fmt.Errorf("%w: release STP remainder: %v", ErrExecutionUncertain, err)
		}
		result.Status = ExecutionStatusCancelled
		result.StoppedBySTP = true
		result.EnteredBook = false
	} else if result.RemainingQty == "0" {
		result.Status = ExecutionStatusFilled
		result.FullyFilled = true
	} else if result.FillCount > 0 {
		result.Status = ExecutionStatusPartial
		result.EnteredBook = true
	} else {
		result.Status = ExecutionStatusOpen
		result.EnteredBook = true
	}
	return result.ToOrderResult(), nil
}

// executeIOC：按签名策略执行即时成交或撤销。成交后余量不挂单，
// 需持久化取消事件并释放剩余预留保证金；全额成交时状态为 FILLED。
func (e *GTCExecution) executeIOC(ctx context.Context, order *ClaimedOrder, obOrder *obtypes.Order, required *big.Int) (*types.OrderResult, error) {
	fills, err := e.matcher.Match(obOrder)
	if err != nil {
		if e.store.IsHalted() || errors.Is(err, matcher.ErrStoreHalted) {
			return nil, fmt.Errorf("%w: %v", ErrExecutionUncertain, err)
		}
		if e.book != nil {
			if _, present := e.book.GetOrder(order.ID); present {
				return nil, fmt.Errorf("%w: matcher error after order entered book: %v", ErrExecutionUncertain, err)
			}
		}
		if e.fills != nil {
			facts, perr := e.fills.FillFactsByEventID(ctx, []string{obtypes.ComputeFillEventID(order.ID, 0)})
			if perr != nil || len(facts) > 0 {
				return nil, fmt.Errorf("%w: matcher error with fill state uncertain: %v (read=%v)", ErrExecutionUncertain, err, perr)
			}
		}
		if rerr := e.margin.ReleaseCancel(ctx, order.ID, fmt.Sprintf(margin.IdemReleaseCancel, order.ID)); rerr != nil && !errors.Is(rerr, margin.ErrAlreadyReleased) {
			return nil, fmt.Errorf("%w: match error=%v, release error=%v", ErrExecutionUncertain, err, rerr)
		}
		return nil, fmt.Errorf("%w: %v", ErrMatchNoSideEffects, err)
	}

	result := buildExecutionResult(order, obOrder, fills)
	if e.fills != nil && len(result.Fills) > 0 {
		eventIDs := make([]string, 0, len(result.Fills))
		for _, fill := range result.Fills {
			eventIDs = append(eventIDs, fill.EventID)
		}
		facts, ferr := e.fills.FillFactsByEventID(ctx, eventIDs)
		if ferr != nil {
			return nil, fmt.Errorf("read persisted fill facts: %w", ferr)
		}
		for i := range result.Fills {
			fillID, ok := facts[result.Fills[i].EventID]
			if !ok {
				return nil, fmt.Errorf("%w: matcher returned fill %s without a persisted database row", ErrExecutionUncertain, result.Fills[i].EventID)
			}
			result.Fills[i].FillID = fillID
		}
	}

	// IOC：余量全部取消，释放剩余预留。
	if obOrder.Status == obtypes.StatusCancelled {
		// STP 终止的 taker：必须先把 orders 行从 CLAIMED 落成 CANCELLED，
		// 与接口返回的 CANCELLED 一致，否则 OrderFillConsistency 会判定
		// "result CANCELLED but db status CLAIMED" 为不确定执行（500）。
		// 这与 executeGTC 的 STP 分支保持对称：先持久化取消事件，再释放预留。
		if _, err := e.store.Commit(ctx, store.CancelEventOf(order.ID)); err != nil {
			return nil, fmt.Errorf("%w: persist STP cancellation: %v", ErrExecutionUncertain, err)
		}
		if err := e.margin.ReleaseCancel(ctx, order.ID, fmt.Sprintf(margin.IdemReleaseCancel, order.ID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
			return nil, fmt.Errorf("%w: release STP remainder: %v", ErrExecutionUncertain, err)
		}
		result.Status = ExecutionStatusCancelled
		result.StoppedBySTP = true
		result.EnteredBook = false
	} else if result.RemainingQty == "0" {
		result.Status = ExecutionStatusFilled
		result.FullyFilled = true
	} else if result.FillCount > 0 {
		if _, err := e.store.Commit(ctx, store.CancelEventOf(order.ID)); err != nil {
			return nil, fmt.Errorf("%w: persist IOC cancellation: %v", ErrExecutionUncertain, err)
		}
		if err := e.margin.ReleaseCancel(ctx, order.ID, fmt.Sprintf(margin.IdemReleaseCancel, order.ID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
			return nil, fmt.Errorf("%w: release IOC remainder: %v", ErrExecutionUncertain, err)
		}
		result.Status = ExecutionStatusCancelled
		result.EnteredBook = false
	} else {
		if _, err := e.store.Commit(ctx, store.CancelEventOf(order.ID)); err != nil {
			return nil, fmt.Errorf("%w: persist IOC cancellation: %v", ErrExecutionUncertain, err)
		}
		if err := e.margin.ReleaseCancel(ctx, order.ID, fmt.Sprintf(margin.IdemReleaseCancel, order.ID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
			return nil, fmt.Errorf("%w: release IOC full reserve: %v", ErrExecutionUncertain, err)
		}
		result.Status = ExecutionStatusCancelled
		result.EnteredBook = false
	}
	return result.ToOrderResult(), nil
}

// executeFOK：全部成交或完全不成交。未能完全吃掉时不产生任何 Fill，
// 整单取消并释放全部预留保证金。
func (e *GTCExecution) executeFOK(ctx context.Context, order *ClaimedOrder, obOrder *obtypes.Order, required *big.Int) (*types.OrderResult, error) {
	fills, ok, err := e.matcher.MatchFOK(obOrder)
	if err != nil {
		if e.store.IsHalted() || errors.Is(err, matcher.ErrStoreHalted) {
			return nil, fmt.Errorf("%w: %v", ErrExecutionUncertain, err)
		}
		if rerr := e.margin.ReleaseCancel(ctx, order.ID, fmt.Sprintf(margin.IdemReleaseCancel, order.ID)); rerr != nil && !errors.Is(rerr, margin.ErrAlreadyReleased) {
			return nil, fmt.Errorf("%w: match error=%v, release error=%v", ErrExecutionUncertain, err, rerr)
		}
		return nil, fmt.Errorf("%w: %v", ErrMatchNoSideEffects, err)
	}
	if !ok {
		if _, err := e.store.Commit(ctx, store.CancelEventOf(order.ID)); err != nil {
			return nil, fmt.Errorf("%w: persist FOK cancellation: %v", ErrExecutionUncertain, err)
		}
		if err := e.margin.ReleaseCancel(ctx, order.ID, fmt.Sprintf(margin.IdemReleaseCancel, order.ID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
			return nil, fmt.Errorf("%w: release FOK full reserve: %v", ErrExecutionUncertain, err)
		}
		return &types.OrderResult{
			ClientOrderID: order.ID, Status: ExecutionStatusCancelled,
		}, nil
	}

	result := buildExecutionResult(order, obOrder, fills)
	if e.fills != nil && len(result.Fills) > 0 {
		eventIDs := make([]string, 0, len(result.Fills))
		for _, fill := range result.Fills {
			eventIDs = append(eventIDs, fill.EventID)
		}
		facts, ferr := e.fills.FillFactsByEventID(ctx, eventIDs)
		if ferr != nil {
			return nil, fmt.Errorf("read persisted fill facts: %w", ferr)
		}
		for i := range result.Fills {
			fillID, ok := facts[result.Fills[i].EventID]
			if !ok {
				return nil, fmt.Errorf("%w: matcher returned fill %s without a persisted database row", ErrExecutionUncertain, result.Fills[i].EventID)
			}
			result.Fills[i].FillID = fillID
		}
	}
	result.Status = ExecutionStatusFilled
	result.FullyFilled = true
	return result.ToOrderResult(), nil
}

func executionSide(isLong bool) obtypes.Side {
	if isLong {
		return obtypes.SideBuy
	}
	return obtypes.SideSell
}

func buildExecutionResult(order *ClaimedOrder, taker *obtypes.Order, fills []*obtypes.Fill) *ExecutionResult {
	filled := big.NewInt(0)
	out := &ExecutionResult{
		OrderID: order.ID, ClientOrderID: order.ID, Maker: order.Maker.Hex(),
		Side: taker.Side.String(), Symbol: order.Symbol, Price: order.Price.String(),
		Qty: order.Qty.String(), TIF: order.TIF, Fills: make([]FillExecution, 0, len(fills)),
	}
	for _, f := range fills {
		if f == nil || f.Qty == nil {
			continue
		}
		filled.Add(filled, f.Qty)
		out.Fills = append(out.Fills, FillExecution{
			EventID: f.EventID, MakerOrderID: f.MakerOrderID, TakerOrderID: f.TakerOrderID,
			Price: f.Price.String(), Qty: f.Qty.String(), Maker: f.Maker.Hex(), Taker: f.Taker.Hex(),
		})
	}
	remaining := new(big.Int).Set(taker.Qty)
	out.FilledQty = filled.String()
	out.RemainingQty = remaining.String()
	out.FillCount = len(out.Fills)
	return out
}
