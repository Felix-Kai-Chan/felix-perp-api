package service

import (
	"fmt"

	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
)

// TIF（时间有效）枚举码与签名载荷一致：0=GTC, 1=IOC, 2=FOK。
const (
	// SignatureAuthorizedTimeInForce 是当前签名协议唯一可授权的执行策略（TIF=0=GTC，
	// 与签名载荷中的枚举码一致）。
	SignatureAuthorizedTimeInForce = obtypes.TimeInForceGTC

	TIFCodeGTC uint8 = 0
	TIFCodeIOC uint8 = 1
	TIFCodeFOK uint8 = 2
)

// signedTimeInForce 把签名载荷中的 TIF 码还原为订单簿语义。
func signedTimeInForce(code uint8) (obtypes.TimeInForce, error) {
	switch code {
	case TIFCodeGTC:
		return obtypes.TimeInForceGTC, nil
	case TIFCodeIOC:
		return obtypes.TimeInForceIOC, nil
	case TIFCodeFOK:
		return obtypes.TimeInForceFOK, nil
	default:
		return "", fmt.Errorf("%w: unknown signed tif code %d", ErrTIFNotAuthorized, code)
	}
}

// authorizedTimeInForce 要求请求的 TIF 与签名载荷中的 TIF 严格一致，
// 且该 TIF 必须是协议当前允许的策略。签名覆盖 TIF 字段，因此中转方无法
// 在用户签名后擅自把 GTC 改成 IOC/FOK，也不能把 IOC/FOK 改成 GTC。
func authorizedTimeInForce(code uint8, requested string) (obtypes.TimeInForce, error) {
	tif, err := signedTimeInForce(code)
	if err != nil {
		return "", err
	}
	if string(tif) != requested {
		return "", fmt.Errorf("%w: signed tif=%s, request tif=%q, inconsistent",
			ErrTIFNotAuthorized, tif, requested)
	}
	return tif, nil
}
