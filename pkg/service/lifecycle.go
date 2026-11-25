package service

import (
	"fmt"
	"math/big"
)

// OrderStatus 订单生命周期状态（链下业务状态，不代表链上结算）。
const (
	// OrderStatusClaimed 已取得订单执行权，执行结果尚未最终确认。
	OrderStatusClaimed = "CLAIMED"
	// OrderStatusOpen 已进入订单簿，尚未成交。
	OrderStatusOpen = "OPEN"
	// OrderStatusPartial 已成交一部分，仍有剩余数量。
	OrderStatusPartial = "PARTIAL"
	// OrderStatusFilled 全部成交。
	OrderStatusFilled = "FILLED"
	// OrderStatusCancelled 剩余数量已取消。
	OrderStatusCancelled = "CANCELLED"
)

// OrderStatusLabel 合法状态集合（含下单路径特有的 CLAIMED）。
var OrderStatusLabel = map[string]bool{
	OrderStatusClaimed:   true,
	OrderStatusOpen:      true,
	OrderStatusPartial:   true,
	OrderStatusFilled:    true,
	OrderStatusCancelled: true,
}

// IsTerminal 判断订单是否进入终态。终态不可被普通更新覆盖。
func IsTerminal(status string) bool {
	return status == OrderStatusFilled || status == OrderStatusCancelled
}

// CanCancel 判断该状态的订单是否允许进入撤单流程。
func CanCancel(status string) bool {
	switch status {
	case OrderStatusOpen, OrderStatusPartial:
		return true
	case OrderStatusFilled, OrderStatusCancelled:
		return false
	case OrderStatusClaimed:
		return false // 执行中，状态尚未确定，不可贸然撤销
	default:
		return false
	}
}

// NextStatusAfterFill 根据原始数量与累计成交量决定订单的新状态。
// filledQty 必须以数据库事实（orders.filled_qty）为准，不能由内存推断。
func NextStatusAfterFill(originalQty, filledQty *big.Int) string {
	switch {
	case filledQty.Cmp(originalQty) >= 0:
		return OrderStatusFilled
	default:
		return OrderStatusPartial
	}
}

// ValidateFinalizeClaim 检查 CLAIMED 订单最终状态的合法性：只允许 CLAIMED → OPEN/PARTIAL/FILLED。
func ValidateFinalizeClaim(current, desired string) error {
	if current != OrderStatusClaimed {
		return fmt.Errorf("%w: order not in CLAIMED state (current=%s)", ErrInvalidTransition, current)
	}
	switch desired {
	case OrderStatusOpen, OrderStatusPartial, OrderStatusFilled:
		return nil
	default:
		return fmt.Errorf("%w: invalid desired status %q from CLAIMED", ErrInvalidTransition, desired)
	}
}

// ValidateCancelTransition 检查撤单状态转换：OPEN/PARTIAL → CANCELLED。
func ValidateCancelTransition(current string) error {
	if !CanCancel(current) {
		return fmt.Errorf("%w: cannot cancel order in status %q", ErrInvalidTransition, current)
	}
	return nil
}
