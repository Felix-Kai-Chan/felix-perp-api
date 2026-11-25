package service

import (
	"github.com/chantrumps/felix-perp-api/pkg/types"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
)

const (
	ExecutionStatusOpen      = "OPEN"
	ExecutionStatusPartial   = "PARTIAL"
	ExecutionStatusFilled    = "FILLED"
	ExecutionStatusCancelled = "CANCELLED"
)

// ExecutionResult 是正式 Service 的订单执行事实，不代表链上结算已完成。
type ExecutionResult struct {
	OrderID       string
	ClientOrderID string
	Maker         string
	Side          string
	Symbol        string
	Price         string
	Qty           string // 原始订单数量
	Status        string // OPEN/PARTIAL/FILLED/CANCELLED
	TIF           obtypes.TimeInForce
	FilledQty     string
	RemainingQty  string
	EnteredBook   bool
	FullyFilled   bool
	StoppedBySTP  bool
	FillCount     int
	Fills         []FillExecution
}

// FillExecution 是 Matcher 返回并由 Store 持久化的成交明细。
type FillExecution struct {
	EventID      string
	FillID       int64
	MakerOrderID string
	TakerOrderID string
	Price        string
	Qty          string
	Maker        string
	Taker        string
}

// ToOrderResult 保持既有 HTTP 响应契约，同时输出真实 Fill。
func (r *ExecutionResult) ToOrderResult() *types.OrderResult {
	out := &types.OrderResult{
		ClientOrderID: r.ClientOrderID,
		Status:        r.Status,
		OriginalQty:   r.Qty,
		FilledQty:     r.FilledQty,
		RemainingQty:  r.RemainingQty,
		EnteredBook:   r.EnteredBook,
		FullyFilled:   r.FullyFilled,
		StoppedBySTP:  r.StoppedBySTP,
	}
	for _, f := range r.Fills {
		out.Fills = append(out.Fills, types.FillResult{
			EventID:      f.EventID,
			FillID:       f.FillID,
			MakerOrderID: f.MakerOrderID,
			TakerOrderID: f.TakerOrderID,
			Maker:        f.Maker,
			Taker:        f.Taker,
			Price:        f.Price,
			Qty:          f.Qty,
		})
	}
	return out
}
