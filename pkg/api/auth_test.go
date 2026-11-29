package api

import (
	"encoding/hex"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/crypto"
)

func mkToken(t *testing.T, sess *auth.Session, privHex string) (token, addr string) {
	t.Helper()
	key, err := crypto.HexToECDSA(privHex)
	if err != nil {
		t.Fatal(err)
	}
	a := crypto.PubkeyToAddress(key.PublicKey)
	nonce, issued := sess.IssueNonce()
	msg := auth.LoginMessage(a.Hex(), sess.ChainID, nonce, issued)
	sig, err := crypto.Sign(accounts.TextHash([]byte(msg)), key)
	if err != nil {
		t.Fatal(err)
	}
	tok, _, err := sess.Login(a.Hex(), nonce, "0x"+hex.EncodeToString(sig))
	if err != nil {
		t.Fatal(err)
	}
	return tok, a.Hex()
}

func TestResolveUser(t *testing.T) {
	const priv = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	sess := auth.NewSession([]byte("s"), time.Hour, 31337)

	// disabled: passthrough
	srv := &Server{session: sess, requireReadAuth: false}
	w := httptest.NewRecorder()
	if u, ok := srv.resolveUser(w, httptest.NewRequest("GET", "/api/account?user=0xabc", nil)); !ok || u != "0xabc" {
		t.Fatalf("disabled passthrough: ok=%v u=%s", ok, u)
	}

	// enabled, no token -> 401
	srv.requireReadAuth = true
	w = httptest.NewRecorder()
	if _, ok := srv.resolveUser(w, httptest.NewRequest("GET", "/api/account?user=0xabc", nil)); ok || w.Code != 401 {
		t.Fatalf("expected 401, got code=%d ok=%v", w.Code, ok)
	}

	token, addr := mkToken(t, sess, priv)

	// enabled, valid token + matching user -> ok
	w = httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/api/account?user="+addr, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if u, ok := srv.resolveUser(w, r); !ok || u != addr {
		t.Fatalf("valid token: ok=%v u=%s addr=%s", ok, u, addr)
	}

	// enabled, valid token + mismatched user -> 403
	w = httptest.NewRecorder()
	r = httptest.NewRequest("GET", "/api/account?user=0x0000000000000000000000000000000000000001", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if _, ok := srv.resolveUser(w, r); ok || w.Code != 403 {
		t.Fatalf("expected 403, got code=%d ok=%v", w.Code, ok)
	}
}
