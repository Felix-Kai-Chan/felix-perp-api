package auth

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/crypto"
)

func signPersonal(t *testing.T, privHex, msg string) string {
	t.Helper()
	key, err := crypto.HexToECDSA(privHex)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := crypto.Sign(accounts.TextHash([]byte(msg)), key)
	if err != nil {
		t.Fatal(err)
	}
	return "0x" + hex.EncodeToString(sig)
}

func TestSessionLoginAndVerify(t *testing.T) {
	const privHex = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	key, _ := crypto.HexToECDSA(privHex)
	addr := crypto.PubkeyToAddress(key.PublicKey)

	sess := NewSession([]byte("test-secret"), time.Hour, 31337)
	nonce, issued := sess.IssueNonce()
	msg := LoginMessage(addr.Hex(), 31337, nonce, issued)
	sig := signPersonal(t, privHex, msg)

	token, exp, err := sess.Login(addr.Hex(), nonce, sig)
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if exp.Before(time.Now()) {
		t.Fatal("expiry in past")
	}
	got, err := sess.Verify("Bearer " + token)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if got != addr {
		t.Fatalf("addr mismatch: %s vs %s", got.Hex(), addr.Hex())
	}
	// replay: nonce consumed
	if _, _, err := sess.Login(addr.Hex(), nonce, sig); !errors.Is(err, ErrUnknownNonce) {
		t.Fatalf("expected ErrUnknownNonce on replay, got %v", err)
	}
	// tampered token
	if _, err := sess.Verify("Bearer " + token + "x"); err == nil {
		t.Fatal("expected invalid token")
	}
}

func TestSessionAddressMismatch(t *testing.T) {
	const privA = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	const privB = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
	keyB, _ := crypto.HexToECDSA(privB)
	addrB := crypto.PubkeyToAddress(keyB.PublicKey)

	sess := NewSession([]byte("s"), time.Hour, 31337)
	nonce, issued := sess.IssueNonce()
	msg := LoginMessage(addrB.Hex(), 31337, nonce, issued)
	sigA := signPersonal(t, privA, msg) // signed by A, claims B
	if _, _, err := sess.Login(addrB.Hex(), nonce, sigA); !errors.Is(err, ErrAddressMismatch) {
		t.Fatalf("expected ErrAddressMismatch, got %v", err)
	}
}

func TestSessionExpiredToken(t *testing.T) {
	const privHex = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	key, _ := crypto.HexToECDSA(privHex)
	addr := crypto.PubkeyToAddress(key.PublicKey)
	sess := NewSession([]byte("s"), time.Second, 31337)
	nonce, issued := sess.IssueNonce()
	msg := LoginMessage(addr.Hex(), 31337, nonce, issued)
	sig := signPersonal(t, privHex, msg)
	token, _, err := sess.Login(addr.Hex(), nonce, sig)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	sess.now = func() time.Time { return base.Add(2 * time.Second) }
	if _, err := sess.Verify("Bearer " + token); !errors.Is(err, ErrExpiredToken) {
		t.Fatalf("expected ErrExpiredToken, got %v", err)
	}
}
