// Package service bot_config 提供 Bot 运行参数的持久化与校验。
//
// 设计说明：
//   - 表 bot_configs 以 bot_id (W/X/Y/Z) 为主键，价格/数量统一以
//     十进制整数字符串（1e18 口径，与 felix-perp-bots config.Load 口径一致）持久化，
//     避免浮点精度丢失。
//   - 密钥、钱包地址、RPC 等不入库，仍留在 .env.bot-*；本表只承载前端可修改的
//     阈值与触发参数。
//   - 校验逻辑与 felix-perp-bots/internal/config 保持一致（max>=min、启用触发需
//     填全字段），使前端下发的配置可直接被 bot 进程热加载使用。
package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
)

// BotIDSet 当前允许管理的 Bot 身份集合。
var BotIDSet = map[string]struct{}{"W": {}, "X": {}, "Y": {}, "Z": {}}

var validTriggerDirections = map[string]struct{}{
	"BELOW_OR_EQUAL": {},
	"ABOVE_OR_EQUAL": {},
}

var validTriggerOrderTypes = map[string]struct{}{
	"MARKET": {},
	"LIMIT":  {},
}

// BotConfig 对齐 felix-perp-bots/internal/config.Config 的可编辑字段。
type BotConfig struct {
	BotID               string `json:"bot_id"`
	Enabled             bool   `json:"enabled"`
	BuyTriggerEnabled   bool   `json:"buy_trigger_enabled"`
	BuyTriggerPrice     string `json:"buy_trigger_price,omitempty"`
	BuyTriggerDirection string `json:"buy_trigger_direction,omitempty"`
	BuyTriggerOrderType string `json:"buy_trigger_order_type,omitempty"`
	BuyLimitPrice       string `json:"buy_limit_price,omitempty"`
	BuyOrderQty         string `json:"buy_order_qty,omitempty"`
	SellTriggerEnabled  bool   `json:"sell_trigger_enabled,omitempty"`
	SellTriggerPrice    string `json:"sell_trigger_price,omitempty"`
	SellTriggerDirection string `json:"sell_trigger_direction,omitempty"`
	SellTriggerOrderType string `json:"sell_trigger_order_type,omitempty"`
	SellLimitPrice      string `json:"sell_limit_price,omitempty"`
	SellOrderQty        string `json:"sell_order_qty,omitempty"`
	MinOrderQty         string `json:"min_order_qty,omitempty"`
	MaxOrderQty         string `json:"max_order_qty,omitempty"`
	MinOrderPrice       string `json:"min_order_price,omitempty"`
	MaxOrderPrice       string `json:"max_order_price,omitempty"`
	UpdatedAt           string `json:"updated_at"`
}

// toBig 把十进制字符串转为 *big.Int；空字符串返回 nil,nil；非法返回错误。
func toBig(v string) (*big.Int, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	n, ok := new(big.Int).SetString(v, 10)
	if !ok {
		return nil, fmt.Errorf("not a decimal integer: %q", v)
	}
	return n, nil
}

// Validate 校验配置合法性，与 bot 侧 ThresholdsError/TriggerConfigError 语义一致。
func (bc *BotConfig) Validate() error {
	var problems []string
	add := func(f, msg string) { problems = append(problems, fmt.Sprintf("%s: %s", f, msg)) }

	if _, ok := BotIDSet[bc.BotID]; !ok {
		add("bot_id", "must be one of W/X/Y/Z")
	}

	// 阈值：若设置则须 >0 且 max>=min
	moq, err := toBig(bc.MinOrderQty)
	if err != nil {
		add("min_order_qty", err.Error())
	}
	mxq, err := toBig(bc.MaxOrderQty)
	if err != nil {
		add("max_order_qty", err.Error())
	}
	if moq != nil && moq.Sign() <= 0 {
		add("min_order_qty", "must be > 0")
	}
	if mxq != nil && mxq.Sign() <= 0 {
		add("max_order_qty", "must be > 0")
	}
	if moq != nil && mxq != nil && mxq.Cmp(moq) < 0 {
		add("max_order_qty", "must be >= min_order_qty")
	}

	mop, err := toBig(bc.MinOrderPrice)
	if err != nil {
		add("min_order_price", err.Error())
	}
	mxp, err := toBig(bc.MaxOrderPrice)
	if err != nil {
		add("max_order_price", err.Error())
	}
	if mop != nil && mop.Sign() <= 0 {
		add("min_order_price", "must be > 0")
	}
	if mxp != nil && mxp.Sign() <= 0 {
		add("max_order_price", "must be > 0")
	}
	if mop != nil && mxp != nil && mxp.Cmp(mop) < 0 {
		add("max_order_price", "must be >= min_order_price")
	}

	// 触发：启用则必填全字段，且限价单须给 limit_price
	buyErrs := validateTrigger(bc.BuyTriggerEnabled, bc.BuyTriggerPrice, bc.BuyTriggerDirection, bc.BuyTriggerOrderType, bc.BuyLimitPrice, bc.BuyOrderQty, "buy")
	sellErrs := validateTrigger(bc.SellTriggerEnabled, bc.SellTriggerPrice, bc.SellTriggerDirection, bc.SellTriggerOrderType, bc.SellLimitPrice, bc.SellOrderQty, "sell")
	problems = append(problems, buyErrs...)
	problems = append(problems, sellErrs...)

	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

func validateTrigger(enabled bool, price, direction, orderType, limitPrice, qty string, side string) []string {
	if !enabled {
		return nil
	}
	var problems []string
	add := func(f, msg string) { problems = append(problems, fmt.Sprintf("%s.%s: %s", side, f, msg)) }

	priceBig, err := toBig(price)
	if err != nil {
		add("trigger_price", err.Error())
	} else if priceBig == nil || priceBig.Sign() <= 0 {
		add("trigger_price", "must be > 0")
	}
	if _, ok := validTriggerDirections[direction]; !ok {
		add("trigger_direction", "must be BELOW_OR_EQUAL or ABOVE_OR_EQUAL")
	}
	if _, ok := validTriggerOrderTypes[orderType]; !ok {
		add("trigger_order_type", "must be MARKET or LIMIT")
	}

	qtyBig, err := toBig(qty)
	if err != nil {
		add("order_qty", err.Error())
	} else if qtyBig == nil || qtyBig.Sign() <= 0 {
		add("order_qty", "must be > 0")
	}

	// MARKET 触发在没有原生市价单时以 IOC 限价单执行，limit_price 为执行上限；
	// LIMIT 触发直接使用 limit_price。两者都必须给出合法的正数限价。
	if lpBig, err := toBig(limitPrice); err != nil {
		add("limit_price", err.Error())
	} else if lpBig == nil || lpBig.Sign() <= 0 {
		add("limit_price", "must be > 0")
	}
	return problems
}

// BotConfigStore 持久化 bot 运行参数。
type BotConfigStore struct {
	db *sql.DB
}

func NewBotConfigStore(db *sql.DB) *BotConfigStore {
	return &BotConfigStore{db: db}
}

// EnsureSchema 幂等建表（与 margin 表独立，既有库安全）。
func (s *BotConfigStore) EnsureSchema(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS bot_configs (
			bot_id               TEXT PRIMARY KEY,
			enabled              BOOLEAN NOT NULL DEFAULT FALSE,
			buy_trigger_enabled  BOOLEAN NOT NULL DEFAULT FALSE,
			buy_trigger_price    NUMERIC,
			buy_trigger_direction TEXT NOT NULL DEFAULT 'BELOW_OR_EQUAL',
			buy_trigger_order_type TEXT NOT NULL DEFAULT 'MARKET',
			buy_limit_price      NUMERIC,
			buy_order_qty        NUMERIC,
			sell_trigger_enabled BOOLEAN NOT NULL DEFAULT FALSE,
			sell_trigger_price   NUMERIC,
			sell_trigger_direction TEXT NOT NULL DEFAULT 'BELOW_OR_EQUAL',
			sell_trigger_order_type TEXT NOT NULL DEFAULT 'MARKET',
			sell_limit_price     NUMERIC,
			sell_order_qty       NUMERIC,
			min_order_qty        NUMERIC,
			max_order_qty        NUMERIC,
			min_order_price      NUMERIC,
			max_order_price      NUMERIC,
			updated_at           TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`)
	if err != nil {
		return fmt.Errorf("create bot_configs: %w", err)
	}
	return nil
}

// SeedDefaults 为 W/X/Y/Z 插入默认行（幂等，不改已有行）。
func (s *BotConfigStore) SeedDefaults(ctx context.Context) error {
	for _, id := range []string{"W", "X", "Y", "Z"} {
		_, err := s.db.ExecContext(ctx, `
			INSERT INTO bot_configs (bot_id, enabled)
			VALUES ($1, FALSE)
			ON CONFLICT (bot_id) DO NOTHING`, id)
		if err != nil {
			return fmt.Errorf("seed bot %s: %w", id, err)
		}
	}
	return nil
}

// Get 返回单个 bot 的配置（未找到返回 sql.ErrNoRows）。
func (s *BotConfigStore) Get(ctx context.Context, botID string) (*BotConfig, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT bot_id, enabled,
			buy_trigger_enabled, buy_trigger_price::text, buy_trigger_direction, buy_trigger_order_type, buy_limit_price::text, buy_order_qty::text,
			sell_trigger_enabled, sell_trigger_price::text, sell_trigger_direction, sell_trigger_order_type, sell_limit_price::text, sell_order_qty::text,
			min_order_qty::text, max_order_qty::text, min_order_price::text, max_order_price::text,
			updated_at::text
		FROM bot_configs WHERE bot_id=$1`, botID)
	return scanBotConfig(row)
}

// List 返回所有 bot 的配置。
func (s *BotConfigStore) List(ctx context.Context) ([]*BotConfig, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT bot_id, enabled,
			buy_trigger_enabled, buy_trigger_price::text, buy_trigger_direction, buy_trigger_order_type, buy_limit_price::text, buy_order_qty::text,
			sell_trigger_enabled, sell_trigger_price::text, sell_trigger_direction, sell_trigger_order_type, sell_limit_price::text, sell_order_qty::text,
			min_order_qty::text, max_order_qty::text, min_order_price::text, max_order_price::text,
			updated_at::text
		FROM bot_configs ORDER BY bot_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*BotConfig{}
	for rows.Next() {
		bc, err := scanBotConfig(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, bc)
	}
	return out, rows.Err()
}

// Upsert 更新单个 bot 的可编辑字段，返回更新后的完整配置。
func (s *BotConfigStore) Upsert(ctx context.Context, botID string, bc *BotConfig) (*BotConfig, error) {
	if _, ok := BotIDSet[botID]; !ok {
		return nil, fmt.Errorf("unknown bot_id: %s", botID)
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE bot_configs
		SET enabled=$1,
			buy_trigger_enabled=$2, buy_trigger_price=NULLIF($3,'')::numeric, buy_trigger_direction=$4, buy_trigger_order_type=$5, buy_limit_price=NULLIF($6,'')::numeric, buy_order_qty=NULLIF($7,'')::numeric,
			sell_trigger_enabled=$8, sell_trigger_price=NULLIF($9,'')::numeric, sell_trigger_direction=$10, sell_trigger_order_type=$11, sell_limit_price=NULLIF($12,'')::numeric, sell_order_qty=NULLIF($13,'')::numeric,
			min_order_qty=NULLIF($14,'')::numeric, max_order_qty=NULLIF($15,'')::numeric, min_order_price=NULLIF($16,'')::numeric, max_order_price=NULLIF($17,'')::numeric,
			updated_at=NOW()
		WHERE bot_id=$18`,
		bc.Enabled,
		bc.BuyTriggerEnabled, bc.BuyTriggerPrice, bc.BuyTriggerDirection, bc.BuyTriggerOrderType, bc.BuyLimitPrice, bc.BuyOrderQty,
		bc.SellTriggerEnabled, bc.SellTriggerPrice, bc.SellTriggerDirection, bc.SellTriggerOrderType, bc.SellLimitPrice, bc.SellOrderQty,
		bc.MinOrderQty, bc.MaxOrderQty, bc.MinOrderPrice, bc.MaxOrderPrice,
		botID)
	if err != nil {
		return nil, fmt.Errorf("upsert bot_configs: %w", err)
	}
	return s.Get(ctx, botID)
}

func scanBotConfig(sc interface{ Scan(...any) error }) (*BotConfig, error) {
	var bc BotConfig
	var buyTP, sellTP, buyLP, sellLP, buyOQ, sellOQ, moq, mxq, mop, mxp *string
	var updatedAt string
	err := sc.Scan(
		&bc.BotID, &bc.Enabled,
		&bc.BuyTriggerEnabled, &buyTP, &bc.BuyTriggerDirection, &bc.BuyTriggerOrderType, &buyLP, &buyOQ,
		&bc.SellTriggerEnabled, &sellTP, &bc.SellTriggerDirection, &bc.SellTriggerOrderType, &sellLP, &sellOQ,
		&moq, &mxq, &mop, &mxp,
		&updatedAt,
	)
	if err != nil {
		return nil, err
	}
	bc.BuyTriggerPrice = orEmpty(buyTP)
	bc.SellTriggerPrice = orEmpty(sellTP)
	bc.BuyLimitPrice = orEmpty(buyLP)
	bc.BuyOrderQty = orEmpty(buyOQ)
	bc.SellLimitPrice = orEmpty(sellLP)
	bc.SellOrderQty = orEmpty(sellOQ)
	bc.MinOrderQty = orEmpty(moq)
	bc.MaxOrderQty = orEmpty(mxq)
	bc.MinOrderPrice = orEmpty(mop)
	bc.MaxOrderPrice = orEmpty(mxp)
	bc.UpdatedAt = updatedAt
	return &bc, nil
}

func orEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
