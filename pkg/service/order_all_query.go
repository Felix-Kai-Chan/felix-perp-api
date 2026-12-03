package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/types"
)

// ListAllOrderFilter 是 Orders 页面全量只读列表的筛选条件。
// 空字段表示不过滤；Statuses 为多选（OR）。
type ListAllOrderFilter struct {
	OrderID  string   // 订单 ID（client_order_id）模糊匹配
	Wallet   string   // 钱包地址（大小写不敏感精确匹配）
	Statuses []string // OPEN/PARTIAL/FILLED/CANCELLED 多选
	Side     string   // BUY / SELL
	Role     string   // MAKER / TAKER / BOTH / UNFILLED
	StartAt  string   // created_at 起始（RFC3339）
	EndAt    string   // created_at 结束（RFC3339）
	// Symbol 固定为 BTC-PERP（单标的），不参与 SQL，保留字段仅用于契约完整。
	Symbol string
}

func (f ListAllOrderFilter) normalizedRole() (string, error) {
	r := strings.ToUpper(strings.TrimSpace(f.Role))
	switch r {
	case "", "MAKER", "TAKER", "BOTH", "UNFILLED":
		return r, nil
	default:
		return "", fmt.Errorf("%w: invalid role %q", ErrInvalidRequest, f.Role)
	}
}

func (f ListAllOrderFilter) normalizedSide() (string, error) {
	s := strings.ToUpper(strings.TrimSpace(f.Side))
	switch s {
	case "", "BUY", "SELL":
		return s, nil
	default:
		return "", fmt.Errorf("%w: invalid side %q", ErrInvalidRequest, f.Side)
	}
}

func (f ListAllOrderFilter) normalizedStatuses() ([]string, error) {
	out := make([]string, 0, len(f.Statuses))
	for _, raw := range f.Statuses {
		for _, s := range strings.Split(raw, ",") {
			s = strings.ToUpper(strings.TrimSpace(s))
			if s == "" {
				continue
			}
			switch s {
			case OrderStatusOpen, OrderStatusPartial, OrderStatusFilled, OrderStatusCancelled:
				out = append(out, s)
			default:
				return nil, fmt.Errorf("%w: invalid status %q", ErrInvalidRequest, s)
			}
		}
	}
	return out, nil
}

// roleFromFillFlags 依据「该订单是否作为 maker / taker 出现在成交中」推断角色。
// 没有任何成交 → UNFILLED（既非 maker 也非 taker）。
func roleFromFillFlags(hasMaker, hasTaker bool) string {
	switch {
	case hasMaker && hasTaker:
		return "BOTH"
	case hasMaker:
		return "MAKER"
	case hasTaker:
		return "TAKER"
	default:
		return "UNFILLED"
	}
}

// tifLabel 把 order_signatures.tif 的枚举码映射为展示用的 TIF 名称。
func tifLabel(code string) string {
	switch strings.TrimSpace(code) {
	case "1":
		return "IOC"
	case "2":
		return "FOK"
	default:
		return "GTC"
	}
}

func isoTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// ListAllOrders 返回跨全部钱包的订单列表（只读），支持多条件筛选与 (created_at,id) 游标分页。
// 每张订单只输出一行：maker/taker 角色由 fills 聚合推断（子查询 GROUP BY order_id），
// 因此一笔订单关联多笔 Fill 也不会重复展示。
func (q *OrderQueryService) ListAllOrders(ctx context.Context, f ListAllOrderFilter, cursor string, limit int) ([]types.AllOrderView, string, error) {
	if q.db == nil {
		return nil, "", ErrInvalidRequest
	}
	limit = normalizeQueryLimit(limit)
	role, err := f.normalizedRole()
	if err != nil {
		return nil, "", err
	}
	side, err := f.normalizedSide()
	if err != nil {
		return nil, "", err
	}
	statuses, err := f.normalizedStatuses()
	if err != nil {
		return nil, "", err
	}

	args := make([]any, 0, 8)
	where := "WHERE 1=1"
	placeholder := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}

	if id := strings.TrimSpace(f.OrderID); id != "" {
		where += " AND o.id ILIKE " + placeholder("%"+id+"%")
	}
	if w := strings.TrimSpace(f.Wallet); w != "" {
		where += " AND lower(o.user_addr) = lower(" + placeholder(w) + ")"
	}
	if len(statuses) > 0 {
		ph := make([]string, 0, len(statuses))
		for _, s := range statuses {
			ph = append(ph, placeholder(s))
		}
		where += " AND o.status IN (" + strings.Join(ph, ",") + ")"
	}
	if side != "" {
		where += " AND lower(o.side) = lower(" + placeholder(side) + ")"
	}
	switch role {
	case "MAKER":
		where += " AND COALESCE(fr.has_maker,false) = true AND COALESCE(fr.has_taker,false) = false"
	case "TAKER":
		where += " AND COALESCE(fr.has_taker,false) = true AND COALESCE(fr.has_maker,false) = false"
	case "BOTH":
		where += " AND COALESCE(fr.has_maker,false) = true AND COALESCE(fr.has_taker,false) = true"
	case "UNFILLED":
		where += " AND COALESCE(fr.has_maker,false) = false AND COALESCE(fr.has_taker,false) = false"
	}
	if s := strings.TrimSpace(f.StartAt); s != "" {
		t, perr := time.Parse(time.RFC3339, s)
		if perr != nil {
			return nil, "", fmt.Errorf("%w: invalid start_time", ErrInvalidRequest)
		}
		where += " AND o.created_at >= " + placeholder(t)
	}
	if s := strings.TrimSpace(f.EndAt); s != "" {
		t, perr := time.Parse(time.RFC3339, s)
		if perr != nil {
			return nil, "", fmt.Errorf("%w: invalid end_time", ErrInvalidRequest)
		}
		where += " AND o.created_at <= " + placeholder(t)
	}
	if cursor != "" {
		createdAt, id, cerr := decodeOrderCursor(cursor)
		if cerr != nil {
			return nil, "", cerr
		}
		tArg := placeholder(createdAt)
		idArg := placeholder(id)
		where += fmt.Sprintf(" AND (o.created_at,o.id) < (%s::timestamptz,%s)", tArg, idArg)
	}
	limitArg := placeholder(limit + 1)

	const fillRoleCTE = `WITH fr AS (
		SELECT oid, bool_or(mk) AS has_maker, bool_or(tk) AS has_taker, max(cat) AS last_fill_at
		FROM (
			SELECT maker_order_id AS oid, true AS mk, false AS tk, created_at AS cat FROM fills
			UNION ALL
			SELECT taker_order_id AS oid, false AS mk, true AS tk, created_at AS cat FROM fills
		) x
		GROUP BY oid
	)
	`

	query := fillRoleCTE + `SELECT o.id,o.user_addr,o.side,o.price::text,
		COALESCE(o.original_qty,o.qty)::text,o.filled_qty::text,o.status,o.created_at,
		COALESCE(s.tif,'0'),COALESCE(fr.has_maker,false),COALESCE(fr.has_taker,false),fr.last_fill_at
		FROM orders o
		LEFT JOIN fr ON fr.oid = o.id
		LEFT JOIN order_signatures s ON s.id = o.id
		` + where + ` ORDER BY o.created_at DESC,o.id DESC LIMIT ` + limitArg

	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	result := make([]types.AllOrderView, 0, limit+1)
	type cursorRec struct {
		t  time.Time
		id string
	}
	raw := make([]cursorRec, 0, limit+1)
	for rows.Next() {
		var (
			v          types.AllOrderView
			price      string
			original   string
			filled     string
			created    time.Time
			tifCode    string
			hasMaker   bool
			hasTaker   bool
			lastFillAt sql.NullTime
			sideRaw    string
		)
		if err := rows.Scan(&v.OrderID, &v.Wallet, &sideRaw, &price, &original, &filled, &v.Status,
			&created, &tifCode, &hasMaker, &hasTaker, &lastFillAt); err != nil {
			return nil, "", err
		}
		v.Side = strings.ToUpper(strings.TrimSpace(sideRaw))
		v.Price = price
		v.OriginalQty = original
		v.FilledQty = filled
		v.RemainingQty = remainingQty(original, filled).String()
		v.Role = roleFromFillFlags(hasMaker, hasTaker)
		v.Symbol = "BTC-PERP"
		v.TIF = tifLabel(tifCode)
		v.CreatedAt = isoTime(created)
		updated := created
		if lastFillAt.Valid && lastFillAt.Time.After(updated) {
			updated = lastFillAt.Time
		}
		v.UpdatedAt = isoTime(updated)
		result = append(result, v)
		raw = append(raw, cursorRec{created, v.OrderID})
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(result) > limit {
		result = result[:limit]
		last := raw[limit-1]
		next = encodeOrderCursor(last.t, last.id)
	}
	return result, next, nil
}

// GetOrderDetail 返回单笔订单的完整详情（不含完整签名），并聚合其关联的全部 Fill
// 与每笔 Fill 的链上结算状态。
func (q *OrderQueryService) GetOrderDetail(ctx context.Context, orderID string) (*types.OrderDetailView, error) {
	orderID = strings.TrimSpace(orderID)
	if q.db == nil || orderID == "" {
		return nil, ErrOrderNotFound
	}

	v := &types.OrderDetailView{OrderID: orderID, Symbol: "BTC-PERP"}
	var (
		price, original, filled string
		created                 time.Time
		tifCode                 string
		nonce, feeRate          sql.NullString
		isLong                  sql.NullBool
		expiry                  int64
		sideRaw                 string
	)
	err := q.db.QueryRowContext(ctx, `
		SELECT o.id,o.user_addr,o.side,o.price::text,COALESCE(o.original_qty,o.qty)::text,
		       o.filled_qty::text,o.status,o.created_at,o.expiry,
		       COALESCE(s.tif,'0'),s.nonce,s.fee_rate,s.is_long
		FROM orders o
		LEFT JOIN order_signatures s ON s.id = o.id
		WHERE o.id = $1`, orderID).
		Scan(&v.OrderID, &v.Wallet, &sideRaw, &price, &original, &filled, &v.Status,
			&created, &expiry, &tifCode, &nonce, &feeRate, &isLong)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrOrderNotFound
	}
	if err != nil {
		return nil, err
	}
	v.Side = strings.ToUpper(strings.TrimSpace(sideRaw))
	v.Price = price
	v.OriginalQty = original
	v.FilledQty = filled
	v.RemainingQty = remainingQty(original, filled).String()
	v.TIF = tifLabel(tifCode)
	v.Expiry = expiry
	v.CreatedAt = isoTime(created)
	if nonce.Valid {
		v.Nonce = nonce.String
	}
	if feeRate.Valid {
		v.FeeRate = feeRate.String
	} else {
		v.FeeRate = "0"
	}
	// is_long：优先取签名记录；缺失时按 side 兜底。
	if isLong.Valid {
		v.IsLong = isLong.Bool
	} else {
		v.IsLong = strings.EqualFold(v.Side, "BUY")
	}

	// 关联成交（一对多）。
	fills, hasMaker, hasTaker, ferr := q.loadOrderFills(ctx, orderID)
	if ferr != nil {
		return nil, ferr
	}
	v.Role = roleFromFillFlags(hasMaker, hasTaker)
	v.Fills = fills
	return v, nil
}

func (q *OrderQueryService) loadOrderFills(ctx context.Context, orderID string) ([]types.OrderFillView, bool, bool, error) {
	rows, err := q.db.QueryContext(ctx, `
		SELECT id,maker_order_id,taker_order_id,price::text,qty::text,created_at
		FROM fills
		WHERE maker_order_id=$1 OR taker_order_id=$1
		ORDER BY id`, orderID)
	if err != nil {
		return nil, false, false, err
	}
	type rawFill struct {
		id           int64
		makerOrder   string
		takerOrder   string
		price, qty   string
		created      time.Time
	}
	var raws []rawFill
	for rows.Next() {
		var r rawFill
		if err := rows.Scan(&r.id, &r.makerOrder, &r.takerOrder, &r.price, &r.qty, &r.created); err != nil {
			rows.Close()
			return nil, false, false, err
		}
		raws = append(raws, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, false, err
	}

	hasMaker, hasTaker := false, false
	out := make([]types.OrderFillView, 0, len(raws))
	for _, r := range raws {
		role := "TAKER"
		if r.makerOrder == orderID {
			role = "MAKER"
			hasMaker = true
		}
		if r.takerOrder == orderID {
			hasTaker = true
		}
		fv := types.OrderFillView{
			FillID:    r.id,
			Role:      role,
			Price:     r.price,
			Qty:       r.qty,
			CreatedAt: isoTime(r.created),
		}
		// 每笔成交的链上结算状态（复用既有 GetFillSettlement：未知/缺失时返回 UNKNOWN 而非失败）。
		if st, serr := q.GetFillSettlement(ctx, r.id); serr == nil && st != nil {
			fv.SettlementStat = st.Status
			fv.TxHash = st.TxHash
			fv.BlockNumber = st.BlockNumber
			fv.ConfirmedAt = st.ConfirmedAt
		} else {
			fv.SettlementStat = "UNKNOWN"
		}
		out = append(out, fv)
	}
	return out, hasMaker, hasTaker, nil
}
