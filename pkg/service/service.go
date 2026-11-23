// Package service 统一编排订单处理流程（Stage 1A-3）。
//
// 流程：
//   MetaMask Order + Signature
//   → EIP-712 验签（auth）
//   → 用户身份确认（recovered == Maker）
//   → 订单参数及有效期检查
//   → 保证金检查（Available >= 所需保证金）
//   → 保证金预冻结（Reserve：Available → Order Reserved，幂等）
//   → 订单持久化 + Matcher 撮合（book + PG fills，各自事务）
//   → 成交结果处理（同一 PG 事务内把成交部分 Order Reserved → Position Reserved，通过 store.FillMarginHook）
//   → 仓位及保证金更新（store 内完成）
//   → 更新订单状态
//
// Handler 只负责请求/响应；业务逻辑全部进入 Service。
package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
)

// 业务错误，由 API Handler 映射为 HTTP 状态码。
var (
	ErrInvalidRequest    = errors.New("invalid request")
	ErrSignatureInvalid  = errors.New("signature invalid")
	ErrInsufficientFunds = errors.New("insufficient available margin")
	ErrOrderNotFound     = errors.New("order not found")
	ErrOrderNotOwned     = errors.New("order not owned by user")
	ErrMatchFailed       = errors.New("matcher failed")
	ErrAlreadySettled    = errors.New("order already settled")
	// ErrTradingHalted 撮合持久化失败后订单簿进入安全隔离，暂停接受新订单/撤单撮合。
	ErrTradingHalted = errors.New("trading halted: orderbook unavailable until recovery")
)

// Service 统一订单处理编排。
type Service struct {
	verifier  *auth.Verifier
	margin    *margin.Manager
	ob        *book.Orderbook
	matcher   *matcher.Matcher
	store     *store.Store
	chainID   *big.Int
	dexAddr   common.Address
}

// NewService 构造服务，并把 margin 释放钩子注入 store，使「成交落库+保证金释放」在同一 PG 事务内。
func NewService(
	verifier *auth.Verifier,
	mgr *margin.Manager,
	ob *book.Orderbook,
	m *matcher.Matcher,
	st *store.Store,
	chainID *big.Int,
	dexAddr common.Address,
) *Service {
	s := &Service{
		verifier:  verifier,
		margin:    mgr,
		ob:        ob,
		matcher:   m,
		store:     st,
		chainID:   chainID,
		dexAddr:   dexAddr,
	}
	// 注入 margin 钩子：store 在落库 FILL 的同一事务内释放保证金。
	st.SetFillMarginHook(mgr)
	return s
}

// PlaceOrder 处理下单完整流程。
func (s *Service) PlaceOrder(ctx context.Context, req *types.OrderRequest) (*types.OrderResult, error) {
	// 0) 安全隔离检查：订单簿不可信时拒绝新订单，避免在资金状态不确定时成交。
	if s.store != nil && s.store.IsHalted() {
		return nil, ErrTradingHalted
	}

	// 1) 基本参数校验。
	if err := req.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}

	// 2) EIP-712 验签：恢复签名者，必须与 order.Maker 一致；域名/版本/chainId/verifyingContract/类型哈希/有效期均由 auth.Verifier 校验。
	signedOrder, err := req.ToSignedOrder()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidRequest, err)
	}
	recovered, err := s.verifier.Verify(signedOrder)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrSignatureInvalid, err)
	}
	_ = recovered // recovered == signedOrder.Maker 已由 Verify 保证

	// 2.1) 持久化用户原始 EIP-712 订单与签名（幂等）。Relayer 结算时按 order id 读取原始签名，
	//      绝不由 Relayer 代用户签名；缺少该记录将无法完成链上结算。
	if err := s.persistOrderSignature(ctx, req.ClientOrderID, signedOrder); err != nil {
		return nil, fmt.Errorf("persist order signature: %w", err)
	}

	// 3) 转为 orderbook 订单（尺度与签名一致，仅供内部撮合使用）。
	obOrder := &obtypes.Order{
		ID:        req.ClientOrderID,
		User:      signedOrder.Maker,
		Side:      obSide(signedOrder.IsLong),
		Price:     signedOrder.Price,
		Qty:       signedOrder.Qty,
		Expiry:    signedOrder.Expiry.Int64(),
		Status:    obtypes.StatusOpen,
		CreatedAt: time.Now(),
	}

	// 4) 保证金预检查：所需保证金 = qty * price / leverage（与 margin.Compute 口径一致）。
	required := margin.RequiredMargin(signedOrder.Price, signedOrder.Qty)

	// 5) 预冻结（幂等：重复 client_order_id 不重复冻结）。
	if err := s.margin.Reserve(ctx, recovered.Hex(), req.ClientOrderID, required, signedOrder.Qty, fmt.Sprintf(margin.IdemReserve, req.ClientOrderID)); err != nil {
		if errors.Is(err, margin.ErrInsufficientMargin) {
			return nil, ErrInsufficientFunds
		}
		return nil, fmt.Errorf("reserve margin: %w", err)
	}

	// 6) 订单持久化 + 撮合。matcher.Match 内部完成 book 消费并通过 store.OnMatch 把 fills 写入 PG；
	//    每笔 fill 的保证金迁移（OrderReserved -> PositionReserved）在同一 PG 事务内（store.FillMarginHook）。
	fills, err := s.matcher.Match(obOrder)
	if err != nil {
		// 撮合/持久化失败：
		//  - 若订单簿已进入安全隔离（PG 写入失败、内存已变但数据库未落），资金状态不确定，
		//    绝不在此时释放保证金；保留冻结供对账，返回交易暂停。
		//  - 否则视为撮合前的干净失败（订单簿/资金未变），补偿释放预冻结，避免资金被长期占用。
		if errors.Is(err, matcher.ErrStoreHalted) || (s.store != nil && s.store.IsHalted()) {
			return nil, ErrTradingHalted
		}
		_ = s.margin.ReleaseCancel(ctx, req.ClientOrderID, fmt.Sprintf(margin.IdemReleaseCancel, req.ClientOrderID))
		return nil, fmt.Errorf("%w: %v", ErrMatchFailed, err)
	}

	// 7) 根据撮合结果确定订单状态。
	status := obtypes.StatusOpen.String()
	if len(fills) > 0 {
		if obOrder.Qty.Sign() == 0 {
			status = obtypes.StatusFilled.String()
		} else {
			status = obtypes.StatusPartiallyFilled.String()
		}
	}

	// 8) 组装响应。
	result := &types.OrderResult{
		ClientOrderID: req.ClientOrderID,
		Status:        status,
	}
	for _, f := range fills {
		result.Fills = append(result.Fills, types.FillResult{
			MakerOrderID: f.MakerOrderID,
			TakerOrderID: f.TakerOrderID,
			Maker:        f.Maker.Hex(),
			Taker:        f.Taker.Hex(),
			Price:        f.Price.String(),
			Qty:          f.Qty.String(),
		})
	}
	return result, nil
}

// CancelOrder 撤单：必须携带 maker 对该订单的撤单签名。
//
// 授权链：
//  1. VerifyCancel 恢复签名者，要求 == maker，且签名绑定 orderID/nonce/expiry/chainId/dex。
//  2. orders.user_addr 是下单时 EIP-712 验证过的可信 owner，要求 == maker（不能靠伪造 user 撤他人订单）。
//  3. 已成交/已撤销订单不可再撤。
//  4. 仅释放剩余未成交部分的 OrderReserved -> Available；已成交仓位的 PositionReserved 不动。
//  5. 释放以 orderID 为幂等键，重复撤单不重复释放。
func (s *Service) CancelOrder(ctx context.Context, orderID, makerHex, sigHex, nonceStr, expiryStr string) error {
	if strings.TrimSpace(orderID) == "" {
		return fmt.Errorf("%w: order id required", ErrInvalidRequest)
	}
	if !common.IsHexAddress(makerHex) {
		return fmt.Errorf("%w: invalid maker address", ErrInvalidRequest)
	}
	maker := common.HexToAddress(makerHex)
	nonce, ok := new(big.Int).SetString(strings.TrimSpace(nonceStr), 10)
	if !ok {
		return fmt.Errorf("%w: invalid nonce", ErrInvalidRequest)
	}
	expiry, ok := new(big.Int).SetString(strings.TrimSpace(expiryStr), 10)
	if !ok {
		return fmt.Errorf("%w: invalid expiry", ErrInvalidRequest)
	}

	// 1) 撤单签名验证：证明请求者持有 maker 私钥，且授权限定到该订单。
	if _, err := s.verifier.VerifyCancel(sigHex, maker, orderID, nonce, expiry); err != nil {
		return fmt.Errorf("%w: %v", ErrSignatureInvalid, err)
	}

	// 2) 订单归属：以数据库记录的（下单时验证过的）maker 为准，不信任客户端声明。
	found, owner, status, err := s.orderOwnerAndStatus(ctx, orderID)
	if err != nil {
		return err
	}
	if !found {
		return ErrOrderNotFound
	}
	if !strings.EqualFold(owner, maker.Hex()) {
		return ErrOrderNotOwned
	}

	// 3) 已成交 / 已撤销订单不可再撤。
	switch status {
	case "FILLED", "CANCELLED":
		return ErrAlreadySettled
	}

	// 4) 从订单簿移除（ob.mu 序列化，与撮合互斥）。不在簿（已成交/已撤）则视为已结算。
	if !s.ob.CancelOrder(orderID) {
		return ErrAlreadySettled
	}

	// 5) 持久化撤单事件。
	if err := s.store.Commit(ctx, store.CancelEventOf(orderID)); err != nil {
		return fmt.Errorf("persist cancel: %w", err)
	}

	// 6) 只释放剩余未成交部分的 OrderReserved -> Available（幂等）。
	//    已成交仓位的 PositionReserved 不在此释放，避免把仓位保证金错误退回可用。
	if err := s.margin.ReleaseCancel(ctx, orderID, fmt.Sprintf(margin.IdemReleaseCancel, orderID)); err != nil && !errors.Is(err, margin.ErrAlreadyReleased) {
		return fmt.Errorf("release margin: %w", err)
	}
	return nil
}

// orderOwnerAndStatus 从 orders 表读取订单的（可信）所属用户与状态。
func (s *Service) orderOwnerAndStatus(ctx context.Context, orderID string) (found bool, owner, status string, err error) {
	err = s.store.DB().QueryRowContext(ctx,
		`SELECT user_addr, status FROM orders WHERE id=$1`, orderID).Scan(&owner, &status)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, "", "", nil
		}
		return false, "", "", err
	}
	return true, owner, status, nil
}

// obSide 把 isLong 映射到 orderbook Side。
func obSide(isLong bool) obtypes.Side {
	if isLong {
		return obtypes.SideBuy
	}
	return obtypes.SideSell
}

// persistOrderSignature 持久化用户原始 EIP-712 订单与签名（幂等：同 id 不覆盖）。
// Relayer 结算时按 order id 读取原始签名与完整订单数据，用于组装链上 settle 参数。
func (s *Service) persistOrderSignature(ctx context.Context, orderID string, so *auth.SignedOrder) error {
	if so == nil {
		return errors.New("nil signed order")
	}
	if s.store == nil {
		return nil
	}
	_, err := s.store.DB().ExecContext(ctx, `
		INSERT INTO order_signatures
			(id, maker, taker, base_token, quote_token, is_long, price, qty, nonce, expiry, fee_rate, signature)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT (id) DO NOTHING`,
		orderID, so.Maker.Hex(), so.Taker.Hex(), so.BaseToken.Hex(), so.QuoteToken.Hex(),
		so.IsLong, so.Price.String(), so.Qty.String(), so.Nonce.String(), so.Expiry.Int64(),
		so.FeeRate.String(), "0x"+common.Bytes2Hex(so.Signature))
	return err
}
