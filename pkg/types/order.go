// Package types 定义 API 层的请求/响应 DTO。
package types

import (
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/chantrumps/felix-perp-api/pkg/auth"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
)

// OrderRequest 是 POST /api/orders 的请求体。
// 用户通过 MetaMask eth_signTypedData_v4 签署完整的 EIP-712 Order，将
// 字段与 signature 一起发送。价格/数量采用十进制字符串，避免 JSON number 精度损失。
type OrderRequest struct {
	ClientOrderID string `json:"client_order_id"`
	Symbol        string `json:"symbol"`
	Maker         string `json:"maker"`
	Taker         string `json:"taker"`
	BaseToken     string `json:"base_token"`
	QuoteToken    string `json:"quote_token"`
	IsLong        bool   `json:"is_long"`
	Price         string `json:"price"`
	Qty           string `json:"qty"`
	Nonce         string `json:"nonce"`
	Expiry        int64  `json:"expiry"`
	FeeRate       string `json:"fee_rate"`
	// TimeInForce off-chain matching policy; NOT part of EIP-712 signature.
	TimeInForce string `json:"tif,omitempty"`
	Signature   string `json:"signature"`
}

// FillResult 单笔成交的输出。
type FillResult struct {
	EventID      string `json:"event_id,omitempty"`
	FillID       int64  `json:"fill_id,omitempty"`
	MakerOrderID string `json:"maker_order_id"`
	TakerOrderID string `json:"taker_order_id"`
	Maker        string `json:"maker"`
	Taker        string `json:"taker"`
	Price        string `json:"price"`
	Qty          string `json:"qty"`
}

// OrderResult 下单响应。
type OrderResult struct {
	ClientOrderID string       `json:"client_order_id"`
	Status        string       `json:"status"`
	OriginalQty   string       `json:"original_qty,omitempty"`
	FilledQty     string       `json:"filled_qty,omitempty"`
	RemainingQty  string       `json:"remaining_qty,omitempty"`
	EnteredBook   bool         `json:"entered_book,omitempty"`
	FullyFilled   bool         `json:"fully_filled,omitempty"`
	StoppedBySTP  bool         `json:"stopped_by_stp,omitempty"`
	Fills         []FillResult `json:"fills,omitempty"`
}

// OrderView 是用户订单查询视图。RemainingQty 由 original_qty-filled_qty 推导。
type OrderView struct {
	OrderID      string `json:"order_id"`
	UserAddr     string `json:"user_addr"`
	Side         string `json:"side"`
	Price        string `json:"price"`
	OriginalQty  string `json:"original_qty"`
	FilledQty    string `json:"filled_qty"`
	RemainingQty string `json:"remaining_qty"`
	Status       string `json:"status"`
	CreatedAt    string `json:"created_at"`
}

// FillView 是用户成交查询视图。手续费未返回：当前 fills/order_signatures
// 的关联不能可靠还原每笔成交的实际手续费金额。
type FillView struct {
	FillID       int64   `json:"fill_id"`
	MakerOrderID string  `json:"maker_order_id"`
	TakerOrderID string  `json:"taker_order_id"`
	MakerUser    string  `json:"maker_user"`
	TakerUser    string  `json:"taker_user"`
	Price        string  `json:"price"`
	Qty          string  `json:"qty"`
	CreatedAt    string  `json:"created_at"`
	SettledAt    *string `json:"settled_at,omitempty"`
}

// SettlementView 是单笔 Fill 的链下/链上结算追踪视图。
type SettlementView struct {
	FillID      int64   `json:"fill_id"`
	Status      string  `json:"status"`
	TxHash      *string `json:"tx_hash,omitempty"`
	BlockNumber *int64  `json:"block_number,omitempty"`
	ConfirmedAt *string `json:"confirmed_at,omitempty"`
	Settled     bool    `json:"settled"`
}

// Validate 做基本字段校验（验签前的轻量检查）。
func (r *OrderRequest) Validate() error {
	if strings.TrimSpace(r.ClientOrderID) == "" {
		return errors.New("client_order_id required")
	}
	r.TimeInForce = strings.ToUpper(strings.TrimSpace(r.TimeInForce))
	if r.TimeInForce == "" {
		r.TimeInForce = string(obtypes.TimeInForceGTC)
	}
	switch r.TimeInForce {
	case string(obtypes.TimeInForceGTC), string(obtypes.TimeInForceIOC), string(obtypes.TimeInForceFOK):
	default:
		return fmt.Errorf("unsupported time_in_force %q", r.TimeInForce)
	}
	if strings.TrimSpace(r.Symbol) == "" {
		r.Symbol = obtypes.DefaultSymbol
	}
	if r.Symbol != obtypes.DefaultSymbol {
		return fmt.Errorf("unsupported symbol %q", r.Symbol)
	}
	if !common.IsHexAddress(r.Maker) {
		return errors.New("invalid maker address")
	}
	if r.BaseToken != "" && !common.IsHexAddress(r.BaseToken) {
		return errors.New("invalid base_token")
	}
	if r.QuoteToken != "" && !common.IsHexAddress(r.QuoteToken) {
		return errors.New("invalid quote_token")
	}
	price, ok := new(big.Int).SetString(r.Price, 10)
	if !ok || price.Sign() <= 0 {
		return errors.New("price must be a positive decimal integer")
	}
	if price.Cmp(big.NewInt(1_000_000_000_000_000_000)) >= 0 {
		internalPrice, priceRem := new(big.Int).QuoRem(price, big.NewInt(1e10), new(big.Int))
		if priceRem.Sign() != 0 {
			return errors.New("price must use exact 1e18 order units")
		}
		if err := obtypes.ValidateBTCPerpPrice(internalPrice); err != nil {
			return err
		}
	} else if err := obtypes.ValidateBTCPerpPrice(price); err != nil {
		return err
	}
	qty, ok := new(big.Int).SetString(r.Qty, 10)
	if !ok || qty.Sign() <= 0 {
		return errors.New("qty must be a positive decimal integer")
	}
	if qty.Cmp(big.NewInt(1_000_000_000_000_000_000)) >= 0 {
		_, qtyRem := new(big.Int).QuoRem(qty, big.NewInt(1e10), new(big.Int))
		if qtyRem.Sign() != 0 {
			return errors.New("qty must use exact 1e18 order units")
		}
	}
	if _, ok := new(big.Int).SetString(r.Nonce, 10); !ok {
		return errors.New("invalid nonce")
	}
	if r.Expiry <= 0 {
		return errors.New("invalid expiry")
	}
	return nil
}

// ToSignedOrder 把请求转为 auth.SignedOrder，供 EIP-712 验签使用。
func (r *OrderRequest) ToSignedOrder() (*auth.SignedOrder, error) {
	price, ok := new(big.Int).SetString(r.Price, 10)
	if !ok {
		return nil, errors.New("invalid price")
	}
	qty, ok := new(big.Int).SetString(r.Qty, 10)
	if !ok {
		return nil, errors.New("invalid qty")
	}
	nonce, ok := new(big.Int).SetString(r.Nonce, 10)
	if !ok {
		return nil, errors.New("invalid nonce")
	}
	feeRate, ok := new(big.Int).SetString(r.FeeRate, 10)
	if !ok {
		feeRate = big.NewInt(0)
	}
	sig, err := parseHexSig(r.Signature)
	if err != nil {
		return nil, err
	}

	return &auth.SignedOrder{
		Maker:       common.HexToAddress(r.Maker),
		Taker:       common.HexToAddress(r.Taker),
		BaseToken:   common.HexToAddress(r.BaseToken),
		QuoteToken:  common.HexToAddress(r.QuoteToken),
		IsLong:      r.IsLong,
		Price:       price,
		Qty:         qty,
		Nonce:       nonce,
		Expiry:      big.NewInt(r.Expiry),
		FeeRate:     feeRate,
		TimeInForce: tifCode(r.TimeInForce),
		Signature:   sig,
	}, nil
}

func parseHexSig(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "0x")
	if len(s) != 130 {
		return nil, fmt.Errorf("signature must be 65 bytes (130 hex chars), got %d", len(s))
	}
	return common.Hex2Bytes(s), nil
}

// tifCode 把请求中的 TIF 字符串映射为签名载荷中的枚举码：
// 0=GTC, 1=IOC, 2=FOK。调用前已由 Validate 限定为三种之一。
func tifCode(tif string) uint8 {
	switch tif {
	case string(obtypes.TimeInForceIOC):
		return 1
	case string(obtypes.TimeInForceFOK):
		return 2
	default:
		return 0
	}
}

// AllOrderView 是 Orders 页面列表项（跨全部钱包，只读）。
// Role 由 fills 聚合推断：MAKER / TAKER / BOTH / UNFILLED。
// Order ID 实为 client_order_id（订单业务主键），按真实含义直接展示。
// 金额/价格/数量均为 1e8 精度整数串；符号固定 BTC-PERP。
type AllOrderView struct {
	OrderID      string `json:"order_id"`
	Wallet       string `json:"wallet"`
	Role         string `json:"role"`
	Symbol       string `json:"symbol"`
	Side         string `json:"side"`
	Price        string `json:"price"`
	OriginalQty  string `json:"original_qty"`
	FilledQty    string `json:"filled_qty"`
	RemainingQty string `json:"remaining_qty"`
	Status       string `json:"status"`
	TIF          string `json:"tif"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

// OrderDetailView 是单笔订单的完整详情（不返回完整 signature）。
type OrderDetailView struct {
	OrderID      string          `json:"order_id"`
	Wallet       string          `json:"wallet"`
	Role         string          `json:"role"`
	Symbol       string          `json:"symbol"`
	Side         string          `json:"side"`
	Price        string          `json:"price"`
	OriginalQty  string          `json:"original_qty"`
	FilledQty    string          `json:"filled_qty"`
	RemainingQty string          `json:"remaining_qty"`
	Status       string          `json:"status"`
	TIF          string          `json:"tif"`
	Nonce        string          `json:"nonce"`
	Expiry       int64           `json:"expiry"`
	FeeRate      string          `json:"fee_rate"`
	IsLong       bool            `json:"is_long"`
	CreatedAt    string          `json:"created_at"`
	Fills        []OrderFillView `json:"fills"`
}

// OrderFillView 是订单详情里的一笔关联成交（含链上结算状态）。
// Role 表示本订单在该笔成交中的角色（MAKER / TAKER）。
type OrderFillView struct {
	FillID         int64   `json:"fill_id"`
	Role           string  `json:"role"`
	Price          string  `json:"price"`
	Qty            string  `json:"qty"`
	CreatedAt      string  `json:"created_at"`
	SettlementStat string  `json:"settlement_status"`
	TxHash         *string `json:"tx_hash,omitempty"`
	BlockNumber    *int64  `json:"block_number,omitempty"`
	ConfirmedAt    *string `json:"confirmed_at,omitempty"`
}

// SettlementJobView 是 relayer 结算作业的追踪视图（用于 /api/settlements 列表）。
type SettlementJobView struct {
	FillID      int64  `json:"fill_id"`
	Status      string `json:"status"`
	TxHash      string `json:"tx_hash"`
	BlockNumber *int64 `json:"block_number,omitempty"`
	Price       string `json:"price"`
	Qty         string `json:"qty"`
	Maker       string `json:"maker"`
	Taker       string `json:"taker"`
	LastError   string `json:"last_error,omitempty"`
	UpdatedAt   string `json:"updated_at"`
}

// SettlementStats 是 relayer 作业状态分布。
type SettlementStats struct {
	Pending   int `json:"pending"`
	Submitted int `json:"submitted"`
	Confirmed int `json:"confirmed"`
	Failed    int `json:"failed"`
	Total     int `json:"total"`
}

// ContractAddrs 是链上合约地址概览（用于 /api/relayer）。
type ContractAddrs struct {
	Dex        string `json:"dex"`
	MarkOracle string `json:"mark_oracle"`
	Usdt       string `json:"usdt"`
	Relayer    string `json:"relayer"`
}

// RelayerInfo 是 relayer 链/合约与结算统计概览。
type RelayerInfo struct {
	ChainID   int64           `json:"chain_id"`
	Explorer  string          `json:"explorer"`
	Contracts ContractAddrs   `json:"contracts"`
	Stats     SettlementStats `json:"stats"`
}
