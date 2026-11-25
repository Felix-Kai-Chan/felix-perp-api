package service

import (
	"fmt"

	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
)

// TimeInForce 不在 EIP-712 Order 结构内。
//
// 已核实的签名边界（三处完全一致）：
//   - 用户签名：felix-perp-engine/pkg/signing 的 Order EIP-712 类型
//     Order(address maker,address taker,address baseToken,address quoteToken,
//     bool isLong,uint256 price,uint256 qty,uint256 nonce,uint256 expiry,uint256 feeRate)
//   - Go 验签：felix-perp-api/pkg/auth 的 SignedOrder 与 signing.HashOrder
//   - 链上校验：felix-perp-contracts/src/Types.sol 的 struct Order
//
// 因此 TIF 是「未被签名授权的执行策略」：签名者只授权了价格、数量、方向与有效期，
// 没有授权「未成交部分是挂单还是立即撤销」。若服务端接受客户端自选 TIF，任何中转方
// 都可以在用户签名之后改变订单的实际执行方式。
//
// 当前协议下唯一被签名语义明确隐含的策略是默认（GTC：签名限价单在价格与数量约束内
// 挂单等待成交）。因此正式入口只接受默认策略，其余策略在 Claim 之前拒绝。
// 若要支持客户端选择 IOC，必须同时扩展 EIP-712 类型与合约校验字段，属于协议变更，
// 不在服务端单方面打开。
const (
	// SignatureAuthorizedTimeInForce 是当前签名协议唯一可授权的执行策略。
	SignatureAuthorizedTimeInForce = obtypes.TimeInForceGTC
)

// authorizedTimeInForce 校验客户端请求的 TIF 是否在签名可授权范围内。
// 空值按 Validate 的规范化结果（GTC）处理。
func authorizedTimeInForce(raw string) error {
	if raw == "" {
		return nil
	}
	if obtypes.TimeInForce(raw) == SignatureAuthorizedTimeInForce {
		return nil
	}
	return fmt.Errorf("%w: tif=%q, signature authorizes %q only",
		ErrTIFNotAuthorized, raw, SignatureAuthorizedTimeInForce)
}
