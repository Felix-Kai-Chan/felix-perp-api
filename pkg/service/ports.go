package service

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/ethereum/go-ethereum/common"
)

// SignatureVerifier 校验用户对订单的 EIP-712 授权，并返回恢复出的签名者。
// 生产实现是 *auth.Verifier；单元测试可注入最小替身。
type SignatureVerifier interface {
	Verify(order *auth.SignedOrder) (common.Address, error)
	// VerifyCancel 验证撤单授权签名并返回恢复出的签名者。
	VerifyCancel(sigHex string, maker common.Address, orderID string, nonce, expiry *big.Int) (common.Address, error)
}

// OrderRepository 是订单 Claim 与订单基础状态的持久化边界。
//
// 约定：
//   - Claim 是订单 ID 的全局原子闸门，成功方获得后续执行资格；
//   - Claim 成功时必须在同一事务内写入订单签名记录，避免出现「订单存在但无签名」；
//   - 所有方法都必须能在进程重启后仅凭数据库状态恢复语义。
type OrderRepository interface {
	Claim(ctx context.Context, order *ClaimedOrder) (claimed bool, err error)
	Load(ctx context.Context, id string) (StoredOrder, bool, error)
	LoadSignature(ctx context.Context, id string) (StoredSignature, bool, error)
	// NonceUsed 判断 (maker, nonce) 是否已被其它订单签名占用，用于 Nonce 重放防护。
	NonceUsed(ctx context.Context, maker, nonce, excludeOrderID string) (bool, error)
	EnsureSignature(ctx context.Context, order *ClaimedOrder) error
	ReleaseClaim(ctx context.Context, id string) (released bool, err error)
	FinalizeClaim(ctx context.Context, id, status string) error
	LoadCancel(ctx context.Context, id string) (StoredOrder, bool, error)
	FillStats(ctx context.Context, orderID string) (FillStats, error)
}

// FillReader 提供订单关联的成交快照，用于幂等响应与查询结果组装。
type FillReader interface {
	FillsByOrder(ctx context.Context, orderID string) ([]types.FillResult, error)
}

// FillFactReader 查询 Store 已提交的稳定 FillEventID 与数据库 Fill ID。
type FillFactReader interface {
	FillFactsByEventID(ctx context.Context, eventIDs []string) (map[string]int64, error)
}

// OrderExecutionPort 是 Claim 成功之后的订单执行阶段（Risk → Margin → Matching → Lifecycle）。
// 正式 Service 把入口职责与执行职责分开，使入口幂等可以在执行阶段就绪前先独立验收。
type OrderExecutionPort interface {
	Execute(ctx context.Context, order *ClaimedOrder) (*types.OrderResult, error)
}

// TradingGate 是下单前的准入判断（隔离状态、市场可用性等）。
// 完整风险策略在后续批次实现，本批次只承载「不满足准入即拒绝」的否决语义。
type TradingGate interface {
	AllowNewOrder(ctx context.Context) error
}

// OrderRisk 是验签后、Claim 前的基础订单风险检查边界。
type OrderRisk interface {
	Check(ctx context.Context, order *ClaimedOrder) error
}

// CancelPort 是正式撤单的最小执行边界：读订单状态、持久化撤单事件、出簿、释放保证金。
//
// 所有方法必须与 Matcher.Match 共享 Store 的订单生命周期锁（Store.LockOrderLifecycle），
// 使 Cancel 与 Match 对同一订单互斥，不得绕过该锁直接修改订单簿或数据库状态。
type CancelPort interface {
	LoadOrder(ctx context.Context, id string) (StoredOrder, bool, error)
	CommitCancelEvent(ctx context.Context, id string) (int64, error)
	IsInBook(orderID string) bool
	RemoveFromBook(orderID string) bool
	ReleaseCancelMargin(ctx context.Context, orderID, idemKey string) error
}

// FillStats 描述一条订单的成交与持仓投影事实。
type FillStats struct {
	OrderID      string
	FillCount    int // fills 表中与该订单关联的行数
	AppliedCount int // position_fill_applied 中已应用的关联 Fill 数
}

// FillStatsRepo 查询订单与 Fill 的投影状态，用于结果协调判断。
type FillStatsRepo interface {
	FillStats(ctx context.Context, orderID string) (FillStats, error)
}

// ResultStore 是结果协调所需的 Store 最小能力：复用现有补齐与对账入口，不重复实现。
type ResultStore interface {
	RecoverPositions(ctx context.Context) error
	Reconcile(ctx context.Context) (int, error)
}

// ResultCoordinator 协调 Fill → Position → Margin 的结果边界。
//
// 边界声明：Store.OnMatch 已在各自事务内完成 Fill 持久化、订单成交量/状态推进、
// Margin Fill Hook（OrderReserved→PositionReserved）与 Position 投影；
// ResultCoordinator 只负责识别并补齐 Store 尚未完成的投影，不再对同一 Fill 重复应用。
type ResultCoordinator struct {
	store ResultStore
	stats FillStatsRepo
}

// NewResultCoordinator 基于现有 Store 构造结果协调器。
func NewResultCoordinator(st ResultStore, fs FillStatsRepo) *ResultCoordinator {
	return &ResultCoordinator{store: st, stats: fs}
}

// ReconcileFills 复用 Store.Reconcile：补齐已提交但未投影的 Fill；幂等。
func (c *ResultCoordinator) ReconcileFills(ctx context.Context) (int, error) {
	if c.store == nil {
		return 0, ErrExecutionNotReady
	}
	return c.store.Reconcile(ctx)
}

// RecoverPositions 复用 Store.RecoverPositions：仅处理 position_fill_applied 尚未标记的 Fill。
func (c *ResultCoordinator) RecoverPositions(ctx context.Context) error {
	if c.store == nil {
		return ErrExecutionNotReady
	}
	return c.store.RecoverPositions(ctx)
}

// OrderFillState 读取订单与 Fill 的投影一致性快照（不修改任何状态）。
func (c *ResultCoordinator) OrderFillState(ctx context.Context, orderID string) (*FillStats, error) {
	if c.stats == nil {
		return nil, ErrExecutionNotReady
	}
	stats, err := c.stats.FillStats(ctx, orderID)
	if err != nil {
		return nil, err
	}
	return &stats, nil
}

// OrderFillConsistency 校验 DB 订单事实与执行结果是否一致，并检查 filled_qty 的单调/上界不变量。
// 任一项无法用 DB 事实解释时返回 ErrExecutionUncertain，调用方不得据此改写状态或释放资金。
func OrderFillConsistency(rec StoredOrder, result *types.OrderResult) error {
	if result == nil {
		return fmt.Errorf("%w: nil result", ErrExecutionUncertain)
	}
	dbFilled, ok := new(big.Int).SetString(strings.TrimSpace(rec.FilledQty), 10)
	if !ok {
		return fmt.Errorf("%w: order %s has unreadable filled_qty %q", ErrExecutionUncertain, rec.ID, rec.FilledQty)
	}
	resFilled, ok := new(big.Int).SetString(strings.TrimSpace(result.FilledQty), 10)
	if result.FilledQty != "" && !ok {
		return fmt.Errorf("%w: result filled_qty %q is unreadable", ErrExecutionUncertain, result.FilledQty)
	}
	if !ok {
		resFilled = big.NewInt(0)
	}
	if dbFilled.Cmp(resFilled) != 0 {
		return fmt.Errorf("%w: order %s filled_qty mismatch (db=%s result=%s)", ErrExecutionUncertain, rec.ID, rec.FilledQty, result.FilledQty)
	}
	original, ok := new(big.Int).SetString(strings.TrimSpace(rec.Qty), 10)
	if !ok {
		return fmt.Errorf("%w: order %s has unreadable original qty %q", ErrExecutionUncertain, rec.ID, rec.Qty)
	}
	if dbFilled.Cmp(original) > 0 {
		return fmt.Errorf("%w: order %s filled_qty %s exceeds original %s", ErrExecutionUncertain, rec.ID, dbFilled, original)
	}
	switch {
	case rec.Status == OrderStatusFilled && result.Status != OrderStatusFilled:
		return fmt.Errorf("%w: db FILLED but result %s", ErrExecutionUncertain, result.Status)
	case rec.Status == OrderStatusCancelled && result.Status != OrderStatusCancelled && result.Status != OrderStatusFilled:
		return fmt.Errorf("%w: db CANCELLED but result %s", ErrExecutionUncertain, result.Status)
	case result.Status == OrderStatusCancelled && rec.Status != OrderStatusCancelled:
		return fmt.Errorf("%w: result CANCELLED but db status %s", ErrExecutionUncertain, rec.Status)
	}
	return nil
}
