package service

import "context"

// 正式风险层在后续批次实现（价格保护、限额、市场状态等）。
// 本批次只落地一个必须存在的否决语义：订单簿不可信时不得开新单。
// 完整风险策略接入时应扩展 TradingGate 的实现，而不是在此复制资金或撮合逻辑。

// HaltState 是订单簿安全隔离状态的最小只读视图（由 store 侧提供）。
type HaltState interface {
	IsHalted() bool
}

// HaltGate 在订单簿处于安全隔离时拒绝新订单。
type HaltGate struct {
	state HaltState
}

// NewHaltGate 构造隔离门禁；state 为 nil 时不做拦截。
func NewHaltGate(state HaltState) *HaltGate {
	return &HaltGate{state: state}
}

// AllowNewOrder 实现 TradingGate。
func (g *HaltGate) AllowNewOrder(ctx context.Context) error {
	if g.state == nil {
		return nil
	}
	if g.state.IsHalted() {
		return ErrTradingHalted
	}
	return nil
}

var _ TradingGate = (*HaltGate)(nil)
