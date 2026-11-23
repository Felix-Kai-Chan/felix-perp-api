package auth

import (
	"math/big"
	"testing"
	"time"

	"felix-perp-engine/pkg/signing"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// newTestSignedOrder builds a fully-signed SignedOrder using a fresh ephemeral
// key, then signs it so Verify() can recover the same address.
func newTestSignedOrder(t *testing.T, expiry time.Time, mutate func(o *signing.Order)) *SignedOrder {
	t.Helper()
	priv, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	chainID := big.NewInt(31337)
	dexAddr := commonHexAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90")

	o := &signing.Order{
		Maker:      crypto.PubkeyToAddress(priv.PublicKey), // maker MUST be the signer
		Taker:      commonAddr("0xbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"),
		BaseToken:  commonAddr("0xcccccccccccccccccccccccccccccccccccccccc"),
		QuoteToken: commonAddr("0xdddddddddddddddddddddddddddddddddddddddd"),
		IsLong:     true,
		Price:      big.NewInt(5000000000000), // 50000 * 1e8
		Qty:        big.NewInt(100000000),     // 1 * 1e8
		Nonce:      big.NewInt(1),
		Expiry:     big.NewInt(expiry.Unix()),
		FeeRate:    big.NewInt(0),
	}
	if mutate != nil {
		mutate(o)
	}

	sig, err := signing.SignOrder(o, priv, chainID, dexAddr)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}

	return &SignedOrder{
		Maker:      o.Maker,
		Taker:      o.Taker,
		BaseToken:  o.BaseToken,
		QuoteToken: o.QuoteToken,
		IsLong:     o.IsLong,
		Price:      o.Price,
		Qty:        o.Qty,
		Nonce:      o.Nonce,
		Expiry:     o.Expiry,
		FeeRate:    o.FeeRate,
		Signature:  sig,
	}
}

func TestVerify_CorrectSignatureSucceeds(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	rec, err := v.Verify(so)
	if err != nil {
		t.Fatalf("valid signature rejected: %v", err)
	}
	if rec != so.Maker {
		t.Fatalf("recovered=%s want=%s", rec.Hex(), so.Maker.Hex())
	}
}

func TestVerify_WrongSignatureFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	// flip one byte of the signature
	bad := make([]byte, len(so.Signature))
	copy(bad, so.Signature)
	bad[0] ^= 0xFF
	so.Signature = bad
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected invalid signature error")
	}
}

func TestVerify_MakerMismatchFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	// order.Maker claims a different address than who signed
	so.Maker = commonAddr("0xcccccccccccccccccccccccccccccccccccccccc")
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected maker mismatch error")
	}
}

func TestVerify_WrongChainIDFails(t *testing.T) {
	v := NewVerifier(big.NewInt(999), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected chain ID mismatch error")
	}
}

func TestVerify_WrongContractAddressFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x1111111111111111111111111111111111111111"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected verifying contract mismatch error")
	}
}

func TestVerify_ExpiredOrderFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(-time.Hour), nil) // already expired
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected expired order error")
	}
}

func TestVerify_TamperPriceFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.Price = new(big.Int).SetInt64(99999999999999) // signed order had 50000e8
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered price to fail")
	}
}

func TestVerify_TamperQtyFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.Qty = new(big.Int).SetInt64(99999999999999)
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered qty to fail")
	}
}

func TestVerify_TamperNonceFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.Nonce = big.NewInt(999)
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered nonce to fail")
	}
}

func TestVerify_TamperExpiryFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.Expiry = big.NewInt(time.Now().Add(2 * time.Hour).Unix()) // changed expiry
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered expiry to fail")
	}
}

func TestVerify_TamperFeeRateFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.FeeRate = big.NewInt(1000)
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered feeRate to fail")
	}
}

func TestVerify_TamperBaseTokenFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.BaseToken = commonAddr("0xeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered baseToken to fail")
	}
}

func TestVerify_TamperQuoteTokenFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.QuoteToken = commonAddr("0xffffffffffffffffffffffffffffffffffffffff")
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered quoteToken to fail")
	}
}

func TestVerify_TamperIsLongFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.IsLong = !so.IsLong
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered isLong to fail")
	}
}

func TestVerify_TamperTakerFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.Taker = commonAddr("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected tampered taker to fail")
	}
}

func TestVerify_InvalidSignatureLengthFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	so := newTestSignedOrder(t, time.Now().Add(time.Hour), nil)
	so.Signature = so.Signature[:64] // 64 bytes instead of 65
	if _, err := v.Verify(so); err == nil {
		t.Fatal("expected invalid sig length error")
	}
}

func TestVerify_NilOrderFails(t *testing.T) {
	v := NewVerifier(big.NewInt(31337), commonAddr("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90"))
	if _, err := v.Verify(nil); err == nil {
		t.Fatal("expected nil order error")
	}
}

// --- helpers ---

func commonAddr(s string) common.Address { return common.HexToAddress(s) }

func commonHexAddr(s string) common.Address { return common.HexToAddress(s) }
