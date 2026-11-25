// Package auth 提供 EIP-712 用户签名验证。
//
// 用户通过 MetaMask eth_signTypedData_v4 签署完整 Order（与 Solidity
// FelixPerpDEX 的 Types.Order 完全一致），服务端恢复签名地址并与
// SignedOrder.Maker 对比，防止通过修改请求体身份字段伪造下单。
package auth

import (
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"felix-perp-engine/pkg/signing"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// SignedOrder 是用户签名所覆盖的完整 EIP-712 订单，字段顺序/类型与合约一致：
// Order(address maker,address taker,address baseToken,address quoteToken,
//
//	bool isLong,uint256 price,uint256 qty,uint256 nonce,uint256 expiry,uint256 feeRate)
type SignedOrder struct {
	Maker      common.Address
	Taker      common.Address
	BaseToken  common.Address
	QuoteToken common.Address
	IsLong     bool
	Price      *big.Int
	Qty        *big.Int
	Nonce      *big.Int
	Expiry     *big.Int
	FeeRate    *big.Int
	// TimeInForce：0=GTC, 1=IOC, 2=FOK。与 EIP-712 签名载荷同步，防止 TIF 替换。
	TimeInForce uint8
	Signature   []byte
}

// 业务错误，可被上层映射成 HTTP 状态码。
var (
	ErrInvalidSignature = errors.New("invalid signature")
	ErrMakerMismatch    = errors.New("maker mismatch")
	ErrExpiredOrder     = errors.New("order expired")
	ErrInvalidSigLength = errors.New("invalid signature length")
	ErrNilOrder         = errors.New("nil order")
)

// Verifier 复用 pkg/signing 的 EIP-712 实现。ChainID 与 VerifyingContract
// 均来自运行配置，不写死在业务逻辑中。
type Verifier struct {
	ChainID           *big.Int
	VerifyingContract common.Address
	// Clock 可注入，便于测试过期逻辑；默认 time.Now。
	Now func() time.Time
}

// NewVerifier 创建验证器。
func NewVerifier(chainID *big.Int, verifyingContract common.Address) *Verifier {
	return &Verifier{
		ChainID:           chainID,
		VerifyingContract: verifyingContract,
		Now:               time.Now,
	}
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Verify 验证签名并返回恢复出的签名者地址。
// 成功后保证：recovered == order.Maker 且未过期。
func (v *Verifier) Verify(order *SignedOrder) (common.Address, error) {
	if order == nil {
		return common.Address{}, ErrNilOrder
	}
	if order.Price == nil || order.Qty == nil || order.Nonce == nil || order.Expiry == nil || order.FeeRate == nil {
		return common.Address{}, fmt.Errorf("%w: nil numeric field", ErrInvalidSignature)
	}
	if len(order.Signature) != 65 {
		return common.Address{}, fmt.Errorf("%w: got %d bytes, want 65", ErrInvalidSigLength, len(order.Signature))
	}
	// 先校验过期，再验签：过期单即便签名合法也应拒绝。
	if v.now().Unix() >= order.Expiry.Int64() {
		return common.Address{}, fmt.Errorf("%w: expiry=%s now=%d", ErrExpiredOrder, order.Expiry.String(), v.now().Unix())
	}

	recovered, err := signing.VerifyOrder(v.toSigningOrder(order), order.Signature, v.ChainID, v.VerifyingContract)
	if err != nil {
		return common.Address{}, fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}
	if recovered != order.Maker {
		return common.Address{}, fmt.Errorf("%w: recovered=%s maker=%s", ErrMakerMismatch, recovered.Hex(), order.Maker.Hex())
	}
	return recovered, nil
}

func (v *Verifier) toSigningOrder(o *SignedOrder) *signing.Order {
	return &signing.Order{
		Maker:       o.Maker,
		Taker:       o.Taker,
		BaseToken:   o.BaseToken,
		QuoteToken:  o.QuoteToken,
		IsLong:      o.IsLong,
		Price:       o.Price,
		Qty:         o.Qty,
		Nonce:       o.Nonce,
		Expiry:      o.Expiry,
		FeeRate:     o.FeeRate,
		TimeInForce: big.NewInt(int64(o.TimeInForce)),
	}
}

// Digest 暴露待签名 digest（调试/文档用，例如给前端对照 eth_signTypedData_v4）。
func (v *Verifier) Digest(o *SignedOrder) common.Hash {
	return signing.HashOrder(v.toSigningOrder(o), v.ChainID, v.VerifyingContract)
}

// ---------- 撤单授权（最小撤单签名） ----------
//
// 撤单签名是独立的 EIP-712 结构，绑定 maker、订单 ID、nonce、有效期、chainId 与
// verifyingContract，从而：
//   - 证明请求者确实持有 maker 私钥（不能靠伪造 URL 的 user 参数撤他人订单）；
//   - 把授权限定到某一具体订单，无法跨订单复用；
//   - 通过 expiry 限制有效期，通过 (maker, orderId, nonce) 组合配合幂等落库防止重放。

// cancelTypeHash = keccak256("CancelOrder(address maker,bytes32 orderId,uint256 nonce,uint256 expiry,uint256 chainId,address verifyingContract)")
var cancelTypeHash = crypto.Keccak256Hash([]byte(
	"CancelOrder(address maker,bytes32 orderId,uint256 nonce,uint256 expiry,uint256 chainId,address verifyingContract)",
))

// CancelDigest 计算撤单授权的 EIP-712 摘要。
func CancelDigest(maker common.Address, orderId string, nonce, expiry, chainID *big.Int, dexAddr common.Address) common.Hash {
	// bytes32 绑定订单 ID 内容（keccak256(orderId) 作为固定 32 字节）。
	orderIdHash := crypto.Keccak256Hash([]byte(orderId))

	structBuf := make([]byte, 0, 32*7)
	structBuf = append(structBuf, cancelTypeHash.Bytes()...)
	structBuf = append(structBuf, common.BytesToHash(maker.Bytes()).Bytes()...)
	structBuf = append(structBuf, orderIdHash.Bytes()...)
	structBuf = append(structBuf, common.BigToHash(nonce).Bytes()...)
	structBuf = append(structBuf, common.BigToHash(expiry).Bytes()...)
	structBuf = append(structBuf, common.BigToHash(chainID).Bytes()...)
	structBuf = append(structBuf, common.BytesToHash(dexAddr.Bytes()).Bytes()...)
	structHash := crypto.Keccak256Hash(structBuf)

	domainSep := signing.DomainSeparator(chainID, dexAddr)
	digestBuf := make([]byte, 0, 2+32+32)
	digestBuf = append(digestBuf, 0x19, 0x01)
	digestBuf = append(digestBuf, domainSep.Bytes()...)
	digestBuf = append(digestBuf, structHash.Bytes()...)
	return crypto.Keccak256Hash(digestBuf)
}

// VerifyCancel 验证撤单签名并返回恢复出的签名者。
// 成功后保证：recovered == maker 且签名未过期。
func (v *Verifier) VerifyCancel(sigHex string, maker common.Address, orderId string, nonce, expiry *big.Int) (common.Address, error) {
	if nonce == nil || expiry == nil {
		return common.Address{}, fmt.Errorf("%w: nil nonce/expiry", ErrInvalidSignature)
	}
	if v.now().Unix() >= expiry.Int64() {
		return common.Address{}, fmt.Errorf("%w: cancel expiry=%s now=%d", ErrExpiredOrder, expiry.String(), v.now().Unix())
	}
	sig, err := parseHexSignature(sigHex)
	if err != nil {
		return common.Address{}, fmt.Errorf("%w: %v", ErrInvalidSignature, err)
	}

	digest := CancelDigest(maker, orderId, nonce, expiry, v.ChainID, v.VerifyingContract)

	sigCopy := make([]byte, 65)
	copy(sigCopy, sig)
	sigCopy[64] -= 27 // crypto.Sign 输出 0/1，Ecrecover 需要 0/1

	pubKey, err := crypto.Ecrecover(digest.Bytes(), sigCopy)
	if err != nil {
		return common.Address{}, fmt.Errorf("%w: ecrecover: %v", ErrInvalidSignature, err)
	}
	recovered := common.BytesToAddress(crypto.Keccak256(pubKey[1:])[12:])
	if recovered != maker {
		return recovered, fmt.Errorf("%w: recovered=%s maker=%s", ErrMakerMismatch, recovered.Hex(), maker.Hex())
	}
	return recovered, nil
}

func parseHexSignature(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "0x")
	s = strings.TrimPrefix(s, "0X")
	if len(s) != 130 {
		return nil, fmt.Errorf("signature must be 65 bytes (130 hex chars), got %d", len(s))
	}
	return common.Hex2Bytes(s), nil
}
