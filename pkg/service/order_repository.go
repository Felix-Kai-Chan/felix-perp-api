package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"

	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
)

// pgOrderRepository 是 OrderRepository 的 PostgreSQL 实现。
// 它不实现撮合或资金逻辑，只负责订单 ID 的原子 Claim、订单快照读取与签名记录的原子写入。
type pgOrderRepository struct {
	db *sql.DB
}

// NewPGOrderRepository 基于既有 orders / order_signatures 表构造订单仓储。
func NewPGOrderRepository(db *sql.DB) OrderRepository {
	return &pgOrderRepository{db: db}
}

// Claim 以 orders.id 主键做全局原子 Claim，并在 Claim 成功时同事务写入签名记录。
// 事务保证：不存在「订单存在但签名缺失」的中间状态；Claim 失败时不写任何签名。
func (r *pgOrderRepository) Claim(ctx context.Context, o *ClaimedOrder) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		INSERT INTO orders (id, user_addr, side, price, qty, status, expiry, original_qty, filled_qty)
		VALUES ($1,$2,$3,$4,$5,'CLAIMED',$6,$7,0)
		ON CONFLICT (id) DO NOTHING`,
		o.ID, o.Maker.Hex(), sideString(o.IsLong), o.Price.String(), o.Qty.String(), o.Expiry, o.Qty.String())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	claimed := n == 1
	if claimed {
		if err := insertSignatureTx(ctx, tx, o); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return claimed, nil
}

// Load 读取订单行快照；不存在时返回 ok=false。
func (r *pgOrderRepository) Load(ctx context.Context, id string) (StoredOrder, bool, error) {
	var rec StoredOrder
	err := r.db.QueryRowContext(ctx, `
		SELECT id, user_addr, side, price::text, COALESCE(original_qty, qty)::text, status, filled_qty::text, expiry
		FROM orders WHERE id=$1`, id).
		Scan(&rec.ID, &rec.UserAddr, &rec.Side, &rec.Price, &rec.Qty, &rec.Status, &rec.FilledQty, &rec.Expiry)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StoredOrder{}, false, nil
		}
		return StoredOrder{}, false, err
	}
	return rec, true, nil
}

// LoadSignature 读取订单签名记录快照；不存在时返回 ok=false。
func (r *pgOrderRepository) LoadSignature(ctx context.Context, id string) (StoredSignature, bool, error) {
	var rec StoredSignature
	err := r.db.QueryRowContext(ctx, `
		SELECT maker, is_long, price, qty, nonce, expiry, COALESCE(tif,'0')
		FROM order_signatures WHERE id=$1`, id).
		Scan(&rec.Maker, &rec.IsLong, &rec.Price, &rec.Qty, &rec.Nonce, &rec.Expiry, &rec.Tif)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return StoredSignature{}, false, nil
		}
		return StoredSignature{}, false, err
	}
	return rec, true, nil
}

// NonceUsed 查询同一 maker 的 nonce 是否已被其它订单占用。
// order_signatures 上有 UNIQUE(maker, nonce) 索引兜底并发；
// 这里的查询用于在 Claim 之前给出确定的业务错误。
func (r *pgOrderRepository) NonceUsed(ctx context.Context, maker, nonce, excludeOrderID string) (bool, error) {
	var used bool
	if err := r.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM order_signatures WHERE maker=$1 AND nonce=$2 AND id<>$3)`,
		maker, nonce, excludeOrderID).Scan(&used); err != nil {
		return false, err
	}
	return used, nil
}

// EnsureSignature 在参数已确认一致时补齐缺失的签名记录（不覆盖既有记录）。
func (r *pgOrderRepository) EnsureSignature(ctx context.Context, o *ClaimedOrder) error {
	_, err := r.db.ExecContext(ctx, insertSignatureSQL,
		o.ID, o.Maker.Hex(), o.Taker.Hex(), tokenHex(o, true), tokenHex(o, false),
		o.IsLong, o.SignedPrice.String(), o.SignedQty.String(), o.Nonce.String(), o.Expiry,
		o.FeeRate.String(), strconv.Itoa(tifCode(o.TIF)), signatureHex(o.Signature))
	return err
}

// FinalizeClaim 只将仍处于 CLAIMED 的无成交订单状态推进为最终撮合状态。
// Fill/Cancel 已被 Store 原子更新为 PARTIAL/FILLED/CANCELLED 时不覆盖。
// FinalizeClaim 只把仍处于 CLAIMED 的订单推进为撮合产生的状态（OPEN/PARTIAL/FILLED）。
// CANCELLED 由 Store 的撤单/STP 事件负责写入，此处绝不允许 CLAIMED → CANCELLED。
func (r *pgOrderRepository) FinalizeClaim(ctx context.Context, id, status string) error {
	if status == OrderStatusCancelled {
		// 已是 CANCELLED 的订单无需更新；仍为 CLAIMED 时说明执行事实不完整，交由调用方判定不确定。
		return nil
	}
	if status != OrderStatusOpen && status != OrderStatusPartial && status != OrderStatusFilled {
		return fmt.Errorf("%w: invalid final order status %q", ErrInvalidTransition, status)
	}
	_, err := r.db.ExecContext(ctx, `UPDATE orders SET status=$2 WHERE id=$1 AND status='CLAIMED'`, id, status)
	return err
}

// ReleaseClaim 回滚尚未产生成交的 Claim（订单行 + 签名记录同时撤销）。
// 只允许删除 filled_qty=0 且没有任何 fills 的订单；已被撮合的订单绝不能被删除。
func (r *pgOrderRepository) ReleaseClaim(ctx context.Context, id string) (bool, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `
		DELETE FROM orders
		WHERE id=$1 AND filled_qty=0
		  AND NOT EXISTS (SELECT 1 FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1)`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n != 1 {
		return false, tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM order_signatures WHERE id=$1`, id); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

const insertSignatureSQL = `
	INSERT INTO order_signatures
		(id, maker, taker, base_token, quote_token, is_long, price, qty, nonce, expiry, fee_rate, tif, signature)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)
	ON CONFLICT (id) DO NOTHING`

func insertSignatureTx(ctx context.Context, tx *sql.Tx, o *ClaimedOrder) error {
	_, err := tx.ExecContext(ctx, insertSignatureSQL,
		o.ID, o.Maker.Hex(), o.Taker.Hex(), tokenHex(o, true), tokenHex(o, false),
		o.IsLong, o.SignedPrice.String(), o.SignedQty.String(), o.Nonce.String(), o.Expiry,
		o.FeeRate.String(), strconv.Itoa(tifCode(o.TIF)), signatureHex(o.Signature))
	return err
}

// tokenHex 返回 base/quote token 地址字符串。ClaimedOrder 未携带 token 时落空地址，
// 与历史签名记录口径保持可比较（同一订单 ID 的参数比较不依赖 token）。
func tifCode(tif obtypes.TimeInForce) int {
	switch tif {
	case obtypes.TimeInForceIOC:
		return 1
	case obtypes.TimeInForceFOK:
		return 2
	default:
		return 0
	}
}

func tokenHex(o *ClaimedOrder, base bool) string {
	if base {
		return o.BaseToken.Hex()
	}
	return o.QuoteToken.Hex()
}

func signatureHex(sig []byte) string {
	return "0x" + common.Bytes2Hex(sig)
}

// LoadCancel 读取撤单路径所需的订单快照（与 Load 同一查询，语义更明确）。
func (r *pgOrderRepository) LoadCancel(ctx context.Context, id string) (StoredOrder, bool, error) {
	return r.Load(ctx, id)
}

// FillStats 返回订单的成交行数与已投影持仓行数（只读，不修改任何状态）。
func (r *pgOrderRepository) FillStats(ctx context.Context, orderID string) (FillStats, error) {
	fs := FillStats{OrderID: orderID}
	if err := r.db.QueryRowContext(ctx, `
		SELECT count(*) FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1`, orderID).Scan(&fs.FillCount); err != nil {
		return fs, err
	}
	if err := r.db.QueryRowContext(ctx, `
		SELECT count(*) FROM position_fill_applied
		WHERE fill_id IN (SELECT id FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1)`, orderID).Scan(&fs.AppliedCount); err != nil {
		return fs, err
	}
	return fs, nil
}

var _ OrderRepository = (*pgOrderRepository)(nil)
