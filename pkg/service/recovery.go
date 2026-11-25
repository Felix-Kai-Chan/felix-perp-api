package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math/big"
	"strings"
	"sync"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
)

// RecoveryReport 汇报启动恢复的处理结果，可重复运行且幂等。
type RecoveryReport struct {
	RecoveredFills       int // Store.Reconcile 补齐的 Fill 数
	ClaimedOrders        int // 发现的 CLAIMED 订单数
	FinalizedOrders      int // CLAIMED 订单推进到 OPEN/PARTIAL/FILLED 的数量
	RolledBackClaims     int // 无副作用 CLAIMED 订单回滚的数量
	UncertainClaims      int // 执行结果不确定、保持 CLAIMED 的数量
	CancelReleasePending int // CANCELLED 但保证金仍待释放的订单数
	CancelReleaseDone    int // 成功重试释放的数量
}

// RecoveryCoordinator 执行启动恢复：Position 填补、Fill 对账、CLAIMED 订单裁决、
// Cancel 待释放保证金重试。复用现有 Store / Margin / Repository，不重复实现恢复算法。
// 可重复执行，幂等。
type RecoveryCoordinator struct {
	db        *sql.DB
	repo      OrderRepository
	store     *store.Store
	cancel    CancelPort
	margin    *margin.Manager
	locker    Locker
	recovered bool
	mu        sync.Mutex
}

// NewRecoveryCoordinator 构造启动恢复协调器。
func NewRecoveryCoordinator(db *sql.DB, repo OrderRepository, st *store.Store, cancel CancelPort, mgr *margin.Manager, locker Locker) *RecoveryCoordinator {
	return &RecoveryCoordinator{db: db, repo: repo, store: st, cancel: cancel, margin: mgr, locker: locker}
}

// Recovered 标记恢复是否已成功完成；用于启动阶段判断是否允许开放交易写入口。
func (r *RecoveryCoordinator) Recovered() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.recovered
}

// Recover 执行完整启动恢复。任一关键步骤失败即返回错误，不修改 recovered 标记，
// 调用方据此拒绝启动交易写入口。
func (r *RecoveryCoordinator) Recover(ctx context.Context) (RecoveryReport, error) {
	var report RecoveryReport

	// 1) 持仓恢复：补齐已提交但未投影的 Fill → Position（幂等）。
	if err := r.store.RecoverPositions(ctx); err != nil {
		return report, fmt.Errorf("recover positions: %w", err)
	}

	// 2) Fill <-> Position 对账：幂等补齐未应用的 Fill；孤立 applied 记录会导致 Halt 并返回错误。
	n, err := r.store.Reconcile(ctx)
	if err != nil {
		return report, fmt.Errorf("reconcile fills: %w", err)
	}
	report.RecoveredFills = n

	// 3) CLAIMED 订单裁决：依据真实数据库事实，不一律当作失败订单清理。
	claimed, err := r.listClaimedOrders(ctx)
	if err != nil {
		return report, fmt.Errorf("list claimed orders: %w", err)
	}
	report.ClaimedOrders = len(claimed)

	r.locker.LockOrderLifecycle()
	defer r.locker.UnlockOrderLifecycle()

	for _, rec := range claimed {
		stats, err := r.repo.FillStats(ctx, rec.ID)
		if err != nil {
			return report, fmt.Errorf("fill stats for %s: %w", rec.ID, err)
		}

		switch {
		case stats.FillCount == 0:
			// 无任何成交：判断是否进入订单簿 / 是否仍有预留保证金。
			inBook := r.cancel.IsInBook(rec.ID)
			hasReserve, err := r.hasOpenReservation(ctx, rec.ID)
			if err != nil {
				return report, fmt.Errorf("check reservation for %s: %w", rec.ID, err)
			}

			switch {
			case inBook:
				// 已进入订单簿：推进为 OPEN，不重复撮合、不删除 Claim。
				if err := r.repo.FinalizeClaim(ctx, rec.ID, OrderStatusOpen); err != nil {
					return report, fmt.Errorf("finalize %s to OPEN: %w", rec.ID, err)
				}
				report.FinalizedOrders++
			case hasReserve:
				// 有预留但无成交且未入簿：执行结果不确定，保持 CLAIMED，保留供后续处理。
				report.UncertainClaims++
			default:
				// 无执行副作用：安全回滚 Claim 并释放可能残留的预留。
				if _, err := r.repo.ReleaseClaim(ctx, rec.ID); err != nil {
					return report, fmt.Errorf("rollback claim %s: %w", rec.ID, err)
				}
				if err := r.cancel.ReleaseCancelMargin(ctx, rec.ID, fmt.Sprintf(margin.IdemReleaseCancel, rec.ID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
					return report, fmt.Errorf("release reserve for rolled-back %s: %w", rec.ID, err)
				}
				report.RolledBackClaims++
			}

		default:
			// 已有成交：保留成交事实，禁止重新撮合。根据 DB filled_qty 与 original_qty 推进终态。
			original, ok := new(big.Int).SetString(strings.TrimSpace(rec.Qty), 10)
			if !ok {
				return report, fmt.Errorf("invalid original qty for %s: %q", rec.ID, rec.Qty)
			}
			filled, ok := new(big.Int).SetString(strings.TrimSpace(rec.FilledQty), 10)
			if !ok {
				return report, fmt.Errorf("invalid filled qty for %s: %q", rec.ID, rec.FilledQty)
			}
			status := NextStatusAfterFill(original, filled)
			if status == OrderStatusClaimed {
				// 有成交但状态仍为 CLAIMED 且无有效累计量：数据不一致，保持安全。
				report.UncertainClaims++
				continue
			}
			if err := r.repo.FinalizeClaim(ctx, rec.ID, status); err != nil {
				return report, fmt.Errorf("finalize %s to %s: %w", rec.ID, status, err)
			}
			report.FinalizedOrders++
		}
	}

	// 存在执行结果不确定的 CLAIMED 订单时，必须 fail-closed：不开放交易写入口，保持订单处于 CLAIMED，
	// 等待人工确认后再处理，绝不盲目释放保证金或改写状态。
	if report.UncertainClaims > 0 {
		return report, fmt.Errorf("%w: %d CLAIMED order(s) have uncertain execution outcome; trading entry must remain closed", ErrExecutionUncertain, report.UncertainClaims)
	}

	// 4) Cancel 待释放保证金：订单已 CANCELLED 但 margin_reservations 仍 OPEN。
	pending, err := r.listCancelReleasePending(ctx)
	if err != nil {
		return report, fmt.Errorf("list cancel release pending: %w", err)
	}
	report.CancelReleasePending = len(pending)
	for _, id := range pending {
		if err := r.cancel.ReleaseCancelMargin(ctx, id, fmt.Sprintf(margin.IdemReleaseCancel, id)); err != nil {
			if errors.Is(err, margin.ErrAlreadyReleased) {
				// 并发/重复已释放：幂等，不计入失败。
				continue
			}
			return report, fmt.Errorf("retry release cancel for %s: %w", id, err)
		}
		report.CancelReleaseDone++
	}

	r.mu.Lock()
	r.recovered = true
	r.mu.Unlock()

	log.Printf("Recovery done: claimed=%d finalized=%d rolled_back=%d uncertain=%d fill_recovered=%d cancel_release_pending=%d cancel_release_done=%d",
		report.ClaimedOrders, report.FinalizedOrders, report.RolledBackClaims, report.UncertainClaims,
		report.RecoveredFills, report.CancelReleasePending, report.CancelReleaseDone)
	return report, nil
}

// listClaimedOrders 读取所有仍处于 CLAIMED 的订单（进程重启后的恢复入口）。
func (r *RecoveryCoordinator) listClaimedOrders(ctx context.Context) ([]StoredOrder, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, user_addr, side, price::text, COALESCE(original_qty, qty)::text, status, filled_qty::text, expiry
		FROM orders WHERE status=$1`, OrderStatusClaimed)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredOrder
	for rows.Next() {
		var rec StoredOrder
		if err := rows.Scan(&rec.ID, &rec.UserAddr, &rec.Side, &rec.Price, &rec.Qty, &rec.Status, &rec.FilledQty, &rec.Expiry); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// hasOpenReservation 判断订单是否仍有 OPEN 的保证金预留。
func (r *RecoveryCoordinator) hasOpenReservation(ctx context.Context, orderID string) (bool, error) {
	var status string
	err := r.db.QueryRowContext(ctx, `SELECT status FROM margin_reservations WHERE order_id=$1 AND status='OPEN'`, orderID).Scan(&status)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return status == "OPEN", nil
}

// listCancelReleasePending 读取已 CANCELLED 但保证金预留仍 OPEN 的订单（跨重启重试入口）。
func (r *RecoveryCoordinator) listCancelReleasePending(ctx context.Context) ([]string, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT mr.order_id
		FROM margin_reservations mr
		JOIN orders o ON o.id = mr.order_id
		WHERE mr.status='OPEN' AND o.status=$1`, OrderStatusCancelled)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
