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
	Signature     string `json:"signature"`
}

// FillResult 单笔成交的输出。
type FillResult struct {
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
	Fills         []FillResult `json:"fills,omitempty"`
}

// Validate 做基本字段校验（验签前的轻量检查）。
func (r *OrderRequest) Validate() error {
	if strings.TrimSpace(r.ClientOrderID) == "" {
		return errors.New("client_order_id required")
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
	if err := obtypes.ValidateBTCPerpPrice(price); err != nil {
		return err
	}
	qty, ok := new(big.Int).SetString(r.Qty, 10)
	if !ok || qty.Sign() <= 0 {
		return errors.New("qty must be a positive decimal integer")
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
		Maker:      common.HexToAddress(r.Maker),
		Taker:      common.HexToAddress(r.Taker),
		BaseToken:  common.HexToAddress(r.BaseToken),
		QuoteToken: common.HexToAddress(r.QuoteToken),
		IsLong:     r.IsLong,
		Price:      price,
		Qty:        qty,
		Nonce:      nonce,
		Expiry:     big.NewInt(r.Expiry),
		FeeRate:    feeRate,
		Signature:  sig,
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
