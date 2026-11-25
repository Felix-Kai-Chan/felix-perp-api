package service

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	"github.com/ethereum/go-ethereum/common"
)

// Locker 是订单生命周期锁：Cancel 与 Match 必须共享此锁，保证对同一订单只有一个确定成功者。
type Locker interface {
	LockOrderLifecycle()
	UnlockOrderLifecycle()
}

// cancelPort 是 CancelPort 的生产实现：复用现有 Store / Orderbook / Margin 及其事务边界。
type cancelPort struct {
	repo  OrderRepository
	store *store.Store
	book  *book.Orderbook
	mgr   *margin.Manager
}

var _ CancelPort = (*cancelPort)(nil)

func (p *cancelPort) LoadOrder(ctx context.Context, id string) (StoredOrder, bool, error) {
	return p.repo.LoadCancel(ctx, id)
}

func (p *cancelPort) CommitCancelEvent(ctx context.Context, id string) (int64, error) {
	_, err := p.store.Commit(ctx, store.CancelEventOf(id))
	return 0, err
}

func (p *cancelPort) IsInBook(orderID string) bool {
	_, ok := p.book.GetOrder(orderID)
	return ok
}

func (p *cancelPort) RemoveFromBook(orderID string) bool {
	return p.book.CancelOrder(orderID)
}

func (p *cancelPort) ReleaseCancelMargin(ctx context.Context, orderID, idemKey string) error {
	return p.mgr.ReleaseCancel(ctx, orderID, idemKey)
}

// CancelOrder 是正式撤单入口：验证签名与归属 → 生命周期状态检查 → 持久化撤单事件 → 出簿 → 释放未成交保证金。
// 整个读→提交→出簿→释放过程在订单生命周期锁内，与 Matcher.Match 互斥。
func (e *OrderEntry) CancelOrder(ctx context.Context, orderID, makerHex, sigHex, nonceStr, expiryStr string) error {
	if strings.TrimSpace(orderID) == "" {
		return fmt.Errorf("%w: order id required", ErrInvalidRequest)
	}
	if !common.IsHexAddress(makerHex) {
		return fmt.Errorf("%w: invalid maker address", ErrInvalidRequest)
	}
	maker := common.HexToAddress(makerHex)
	nonce, ok := new(big.Int).SetString(strings.TrimSpace(nonceStr), 10)
	if !ok {
		return fmt.Errorf("%w: invalid nonce", ErrInvalidRequest)
	}
	expiry, ok := new(big.Int).SetString(strings.TrimSpace(expiryStr), 10)
	if !ok {
		return fmt.Errorf("%w: invalid expiry", ErrInvalidRequest)
	}

	if e.verifier == nil {
		return fmt.Errorf("%w: signature verifier not wired", ErrExecutionNotReady)
	}
	if e.cancel == nil || e.locker == nil {
		return fmt.Errorf("%w: cancel port not wired", ErrExecutionNotReady)
	}

	// 撤单签名验证：证明请求者持有 maker 私钥，且授权限定到该订单（orderID/nonce/expiry/chainId/dex）。
	if _, err := e.verifier.VerifyCancel(sigHex, maker, orderID, nonce, expiry); err != nil {
		return fmt.Errorf("%w: %v", ErrSignatureInvalid, err)
	}

	e.locker.LockOrderLifecycle()
	defer e.locker.UnlockOrderLifecycle()

	rec, found, err := e.cancel.LoadOrder(ctx, orderID)
	if err != nil {
		return fmt.Errorf("load order for cancel: %w", err)
	}
	if !found {
		return ErrOrderNotFound
	}
	// 以数据库记录的下单 maker 为准，不信任客户端声明；不泄露其他用户订单的细节。
	if !strings.EqualFold(rec.UserAddr, maker.Hex()) {
		return ErrOrderNotOwned
	}

	switch {
	case rec.Status == OrderStatusFilled:
		// FILLED 是终态，不可撤销，也不能由撤单覆盖。
		return ErrAlreadySettled
	case rec.Status == OrderStatusCancelled:
		// 已撤销订单重复撤单幂等：再次尝试释放（幂等），视为成功。
		if err := e.cancel.ReleaseCancelMargin(ctx, orderID, fmt.Sprintf(margin.IdemReleaseCancel, orderID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
			return fmt.Errorf("%w: release margin on repeat cancel: %v", ErrCancelReleasePending, err)
		}
		return nil
	case rec.Status == OrderStatusClaimed:
		return fmt.Errorf("%w: id=%s", ErrOrderInProgress, orderID)
	}

	if rec.Status != OrderStatusOpen && rec.Status != OrderStatusPartial {
		return fmt.Errorf("%w: unknown order status %q", ErrInvalidRequest, rec.Status)
	}

	// 出簿前确认订单仍在订单簿（生命周期锁内无撮合并发）。
	if !e.cancel.IsInBook(orderID) {
		// DB 记录 OPEN/PARTIAL 但订单簿不可见：状态冲突，拒绝盲目改状态，保留供 Recovery。
		return fmt.Errorf("%w: id=%s", ErrOrderStateUnavailable, orderID)
	}

	// 先持久化撤单事件（同一 PG 事务内把 orders.status 置 CANCELLED 并写 outbox）。
	// 失败时不改内存订单簿，避免内存与 PG 分叉。
	if _, err := e.cancel.CommitCancelEvent(ctx, orderID); err != nil {
		return fmt.Errorf("persist cancel: %w", err)
	}

	// 持久化成功后再从订单簿移除。
	if !e.cancel.RemoveFromBook(orderID) {
		// 极端竞态：PG 已标记 CANCELLED，但订单簿已不包含该订单；记为不确定，停机等待恢复。
		return fmt.Errorf("%w: id=%s", ErrExecutionUncertain, orderID)
	}

	// 只释放剩余未成交部分的 OrderReserved -> Available（幂等，不触及已成交仓位的 PositionReserved）。
	if err := e.cancel.ReleaseCancelMargin(ctx, orderID, fmt.Sprintf(margin.IdemReleaseCancel, orderID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
		// 撤单事实已持久化，不能伪装成完全成功；释放可幂等重试。
		return fmt.Errorf("%w: id=%s, release error: %v", ErrCancelReleasePending, orderID, err)
	}
	return nil
}

var (
	_ Locker    = (*store.Store)(nil)
	_ HaltState = (*store.Store)(nil)
)

var _ = errors.Is

// NewCancelPort 构造正式撤单端口：复用现有 Store / Orderbook / Margin。
func NewCancelPort(st *store.Store, ob *book.Orderbook, repo OrderRepository, mgr *margin.Manager) CancelPort {
	return &cancelPort{repo: repo, store: st, book: ob, mgr: mgr}
}
