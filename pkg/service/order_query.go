package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jackc/pgx/v5/pgconn"
)

// OrderQueryService 是正式 Service 的只读入口：订单、成交与结算状态查询。
// 它只读取 orders / fills / relayer 视图，不参与下单、撮合或资金变更。
type OrderQueryService struct {
	db *sql.DB
}

// NewOrderQueryService 基于业务 PostgreSQL 连接构造查询服务。
func NewOrderQueryService(db *sql.DB) *OrderQueryService {
	return &OrderQueryService{db: db}
}

// ListUserOrders 返回指定用户的订单，按创建时间倒序，支持状态筛选与游标分页。
func (q *OrderQueryService) ListUserOrders(ctx context.Context, user, status, cursor string, limit int) ([]types.OrderView, string, error) {
	if q.db == nil || !common.IsHexAddress(user) {
		return nil, "", fmt.Errorf("%w: invalid user address", ErrInvalidRequest)
	}
	limit = normalizeQueryLimit(limit)
	args := []any{common.HexToAddress(user).Hex()}
	where := `WHERE user_addr=$1`
	if status != "" {
		switch status {
		case "OPEN", "PARTIAL", "FILLED", "CANCELLED":
		default:
			return nil, "", fmt.Errorf("%w: invalid status", ErrInvalidRequest)
		}
		args = append(args, status)
		where += fmt.Sprintf(" AND status=$%d", len(args))
	}
	if cursor != "" {
		createdAt, id, err := decodeOrderCursor(cursor)
		if err != nil {
			return nil, "", err
		}
		args = append(args, createdAt, id)
		where += fmt.Sprintf(" AND (created_at,id)<($%d::timestamptz,$%d)", len(args)-1, len(args))
	}
	args = append(args, limit+1)
	limitArg := len(args)
	rows, err := q.db.QueryContext(ctx, `SELECT id,user_addr,side,price::text,
		COALESCE(original_qty,qty)::text,filled_qty::text,status,created_at
		FROM orders `+where+` ORDER BY created_at DESC,id DESC LIMIT $`+strconv.Itoa(limitArg), args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	result := make([]types.OrderView, 0, limit+1)
	raw := make([]struct {
		t  time.Time
		id string
	}, 0, limit+1)
	for rows.Next() {
		var v types.OrderView
		var original, filled string
		var created time.Time
		if err := rows.Scan(&v.OrderID, &v.UserAddr, &v.Side, &v.Price, &original, &filled, &v.Status, &created); err != nil {
			return nil, "", err
		}
		v.OriginalQty, v.FilledQty = original, filled
		v.RemainingQty = remainingQty(original, filled).String()
		v.CreatedAt = created.UTC().Format(time.RFC3339Nano)
		result = append(result, v)
		raw = append(raw, struct {
			t  time.Time
			id string
		}{created, v.OrderID})
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(result) > limit {
		result, raw = result[:limit], raw[:limit]
		last := raw[len(raw)-1]
		next = encodeOrderCursor(last.t, last.id)
	}
	return result, next, nil
}

// GetOrder 返回属于该用户的单笔订单，不泄露其他用户的订单。
func (q *OrderQueryService) GetOrder(ctx context.Context, orderID, user string) (*types.OrderView, error) {
	if q.db == nil || strings.TrimSpace(orderID) == "" || !common.IsHexAddress(user) {
		return nil, ErrOrderNotFound
	}
	var v types.OrderView
	var original, filled string
	var created time.Time
	err := q.db.QueryRowContext(ctx, `SELECT id,user_addr,side,price::text,
		COALESCE(original_qty,qty)::text,filled_qty::text,status,created_at
		FROM orders WHERE id=$1 AND user_addr=$2`, orderID, common.HexToAddress(user).Hex()).
		Scan(&v.OrderID, &v.UserAddr, &v.Side, &v.Price, &original, &filled, &v.Status, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, err
	}
	v.OriginalQty, v.FilledQty = original, filled
	v.RemainingQty = remainingQty(original, filled).String()
	v.CreatedAt = created.UTC().Format(time.RFC3339Nano)
	return &v, nil
}

// ListUserFills 返回用户作为 maker 或 taker 的成交，按成交 id 倒序游标分页。
func (q *OrderQueryService) ListUserFills(ctx context.Context, user, orderID, cursor string, limit int) ([]types.FillView, string, error) {
	if q.db == nil || !common.IsHexAddress(user) {
		return nil, "", fmt.Errorf("%w: invalid user address", ErrInvalidRequest)
	}
	limit = normalizeQueryLimit(limit)
	lastID, err := decodeFillCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	args := []any{common.HexToAddress(user).Hex(), limit + 1}
	where := `(maker_user=$1 OR taker_user=$1)`
	if orderID != "" {
		args = append(args, orderID)
		where += fmt.Sprintf(" AND (maker_order_id=$%d OR taker_order_id=$%d)", len(args), len(args))
	}
	if lastID > 0 {
		args = append(args, lastID)
		where += fmt.Sprintf(" AND id<$%d", len(args))
	}
	rows, err := q.db.QueryContext(ctx, `SELECT id,maker_order_id,taker_order_id,COALESCE(maker_user,''),COALESCE(taker_user,''),price::text,qty::text,created_at,settled_at FROM fills WHERE `+where+` ORDER BY id DESC LIMIT $2`, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	result := make([]types.FillView, 0, limit+1)
	for rows.Next() {
		var v types.FillView
		var created time.Time
		var settled sql.NullTime
		if err := rows.Scan(&v.FillID, &v.MakerOrderID, &v.TakerOrderID, &v.MakerUser, &v.TakerUser, &v.Price, &v.Qty, &created, &settled); err != nil {
			return nil, "", err
		}
		v.CreatedAt = created.UTC().Format(time.RFC3339Nano)
		if settled.Valid {
			s := settled.Time.UTC().Format(time.RFC3339Nano)
			v.SettledAt = &s
		}
		result = append(result, v)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(result) > limit {
		result = result[:limit]
		next = strconv.FormatInt(result[len(result)-1].FillID, 10)
	}
	return result, next, nil
}

// GetFillSettlement 读取成交的链上结算状态；结算表缺失时返回未知而不是失败。
func (q *OrderQueryService) GetFillSettlement(ctx context.Context, fillID int64) (*types.SettlementView, error) {
	if q.db == nil || fillID <= 0 {
		return nil, ErrFillNotFound
	}
	var exists bool
	if err := q.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM fills WHERE id=$1)`, fillID).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrFillNotFound
	}
	v := &types.SettlementView{FillID: fillID, Status: "UNKNOWN"}
	var status string
	var txHash sql.NullString
	var block sql.NullInt64
	var confirmed sql.NullTime
	err := q.db.QueryRowContext(ctx, `SELECT COALESCE(j.status, CASE WHEN fs.fill_id IS NOT NULL THEN 'CONFIRMED' ELSE 'PENDING' END),COALESCE(j.tx_hash,fs.tx_hash),COALESCE(j.block_number,fs.block_number),COALESCE(j.confirmed_at,fs.confirmed_at),CASE WHEN fs.fill_id IS NOT NULL THEN true ELSE false END FROM relayer_jobs j FULL OUTER JOIN fill_settlements fs ON fs.fill_id=j.fill_id WHERE COALESCE(j.fill_id,fs.fill_id)=$1`, fillID).
		Scan(&status, &txHash, &block, &confirmed, &v.Settled)
	if err != nil {
		if isUndefinedTableErr(err) || errors.Is(err, sql.ErrNoRows) {
			return v, nil
		}
		return nil, err
	}
	v.Status = status
	if txHash.Valid {
		v.TxHash = &txHash.String
	}
	if block.Valid {
		v.BlockNumber = &block.Int64
	}
	if confirmed.Valid {
		x := confirmed.Time.UTC().Format(time.RFC3339Nano)
		v.ConfirmedAt = &x
	}
	if v.Status == "CONFIRMED" {
		v.Settled = true
	}
	return v, nil
}

// FillFactsByEventID 读取 Matcher 刚提交的稳定成交事实，供执行结果携带持久化 Fill ID。
// FillStats 返回订单的成交行数与已投影持仓行数（只读，用于结果协调判断）。
func (q *OrderQueryService) FillStats(ctx context.Context, orderID string) (FillStats, error) {
	fs := FillStats{OrderID: orderID}
	if q.db == nil || strings.TrimSpace(orderID) == "" {
		return fs, nil
	}
	if err := q.db.QueryRowContext(ctx, `
		SELECT count(*) FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1`, orderID).Scan(&fs.FillCount); err != nil {
		return fs, err
	}
	if err := q.db.QueryRowContext(ctx, `
		SELECT count(*) FROM position_fill_applied
		WHERE fill_id IN (SELECT id FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1)`, orderID).Scan(&fs.AppliedCount); err != nil {
		return fs, err
	}
	return fs, nil
}

func (q *OrderQueryService) FillFactsByEventID(ctx context.Context, eventIDs []string) (map[string]int64, error) {
	out := make(map[string]int64, len(eventIDs))
	if q.db == nil || len(eventIDs) == 0 {
		return out, nil
	}
	for _, eventID := range eventIDs {
		var id int64
		if err := q.db.QueryRowContext(ctx, `SELECT id FROM fills WHERE fill_event_id=$1`, eventID).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return nil, err
		}
		out[eventID] = id
	}
	return out, nil
}

// FillsByOrder 返回该订单关联的全部成交（幂等响应用）。
func (q *OrderQueryService) FillsByOrder(ctx context.Context, orderID string) ([]types.FillResult, error) {
	if q.db == nil || strings.TrimSpace(orderID) == "" {
		return nil, nil
	}
	rows, err := q.db.QueryContext(ctx, `
		SELECT maker_order_id, taker_order_id, maker_user, taker_user, price::text, qty::text
		FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1 ORDER BY id`, orderID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []types.FillResult
	for rows.Next() {
		var fr types.FillResult
		if err := rows.Scan(&fr.MakerOrderID, &fr.TakerOrderID, &fr.Maker, &fr.Taker, &fr.Price, &fr.Qty); err != nil {
			return nil, err
		}
		out = append(out, fr)
	}
	return out, rows.Err()
}

func remainingQty(original, filled string) *big.Int {
	o, ok := new(big.Int).SetString(original, 10)
	if !ok {
		o = big.NewInt(0)
	}
	f, ok := new(big.Int).SetString(filled, 10)
	if !ok {
		f = big.NewInt(0)
	}
	r := new(big.Int).Sub(o, f)
	if r.Sign() < 0 {
		r.SetInt64(0)
	}
	return r
}

func isUndefinedTableErr(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "42P01"
}

var _ FillReader = (*OrderQueryService)(nil)

// ListSettlements 返回 relayer 结算作业（最新先行），支持 (updated_at,fill_id) 游标分页，
// 可翻页查询全部记录。next_cursor 为空表示已到末页。
func (q *OrderQueryService) ListSettlements(ctx context.Context, cursor string, limit int) ([]types.SettlementJobView, string, error) {
	if limit <= 0 || limit > 500 {
		limit = 50
	}
	curTime, curID, err := decodeSettlementCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	args := []any{limit + 1}
	where := ""
	if !curTime.IsZero() {
		args = append(args, curTime, curID)
		where = fmt.Sprintf(" WHERE (updated_at,fill_id) < ($%d::timestamptz,$%d)", len(args)-1, len(args))
	}
	rows, err := q.db.QueryContext(ctx, `
		SELECT fill_id, status, tx_hash, block_number, price, qty, maker, taker, last_error, updated_at
		FROM relayer_jobs`+where+`
		ORDER BY updated_at DESC, fill_id DESC
		LIMIT $1`, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]types.SettlementJobView, 0, limit+1)
	type rawRec struct {
		updated time.Time
		fillID  int64
	}
	raw := make([]rawRec, 0, limit+1)
	for rows.Next() {
		var v types.SettlementJobView
		var block sql.NullInt64
		var tx, lastErr sql.NullString
		var updated time.Time
		if err := rows.Scan(&v.FillID, &v.Status, &tx, &block, &v.Price, &v.Qty, &v.Maker, &v.Taker, &lastErr, &updated); err != nil {
			return nil, "", err
		}
		if tx.Valid {
			v.TxHash = tx.String
		}
		if block.Valid {
			n := block.Int64
			v.BlockNumber = &n
		}
		if lastErr.Valid {
			v.LastError = lastErr.String
		}
		v.UpdatedAt = updated.Format(time.RFC3339)
		out = append(out, v)
		raw = append(raw, rawRec{updated, v.FillID})
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := raw[limit-1]
		next = encodeSettlementCursor(last.updated, last.fillID)
	}
	return out, next, nil
}

// SettlementStats 返回 relayer 作业状态分布。
func (q *OrderQueryService) SettlementStats(ctx context.Context) (types.SettlementStats, error) {
	stats := types.SettlementStats{}
	rows, err := q.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM relayer_jobs GROUP BY status`)
	if err != nil {
		return stats, err
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return stats, err
		}
		stats.Total += n
		switch status {
		case "PENDING":
			stats.Pending += n
		case "SUBMITTED":
			stats.Submitted += n
		case "CONFIRMED":
			stats.Confirmed += n
		case "FAILED":
			stats.Failed += n
		}
	}
	return stats, rows.Err()
}
