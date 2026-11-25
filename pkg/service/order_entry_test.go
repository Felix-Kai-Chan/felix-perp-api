package service

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/types"
)

func TestOrderEntry_RejectsInvalidRequest(t *testing.T) {
	key := formalKey(t)
	base := formalSignedRequest(t, key, "formal-invalid-1", true, formalTestPrice, 10, 1)

	cases := []struct {
		name   string
		mutate func(*types.OrderRequest)
	}{
		{"empty order id", func(r *types.OrderRequest) { r.ClientOrderID = "" }},
		{"zero price", func(r *types.OrderRequest) { r.Price = "0" }},
		{"zero qty", func(r *types.OrderRequest) { r.Qty = "0" }},
		{"zero expiry", func(r *types.OrderRequest) { r.Expiry = 0 }},
		{"unsupported symbol", func(r *types.OrderRequest) { r.Symbol = "ETH-PERP" }},
		{"invalid maker", func(r *types.OrderRequest) { r.Maker = "0xnothex" }},
		{"unparsable nonce", func(r *types.OrderRequest) { r.Nonce = "abc" }},
		{"unknown tif", func(r *types.OrderRequest) { r.TimeInForce = "XYZ" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := *base
			c.mutate(&req)
			repo := &stubRepo{claimResult: true}
			exec := &recordingExecutor{}
			entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, exec, nil, nil, nil)

			_, err := entry.PlaceOrder(context.Background(), &req)
			if !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("want ErrInvalidRequest, got %v (%T)", err, err)
			}
			if repo.claimCalled != 0 || exec.calls != 0 {
				t.Fatalf("invalid request must not claim or execute: claim=%d exec=%d", repo.claimCalled, exec.calls)
			}
		})
	}

	entry := NewOrderEntry(formalVerifier(), &stubRepo{claimResult: true}, &stubFills{}, nil, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), nil); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("nil request: want ErrInvalidRequest, got %v", err)
	}
}

// TIF 不在 EIP-712 签名范围内：非默认策略必须在 Claim 之前拒绝且不产生任何状态。
// TIF 已纳入 EIP-712 签名载荷：请求 TIF 与签名载荷不一致时验签失败，不产生任何状态。
func TestOrderEntry_RejectsTamperedTIF(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-ioc-1", true, formalTestPrice, 10, 1)
	req.TimeInForce = "IOC" // 签名载荷为 GTC，请求改成 IOC，摘要不匹配

	repo := &stubRepo{claimResult: true}
	exec := &recordingExecutor{}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, exec, nil, nil, nil)

	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("want ErrSignatureInvalid for tampered TIF, got %v", err)
	}
	if repo.claimCalled != 0 || exec.calls != 0 {
		t.Fatalf("tampered TIF must not claim/execute: claim=%d exec=%d", repo.claimCalled, exec.calls)
	}

	// 显式 GTC 是签名可授权的默认策略。
	gtc := formalSignedRequest(t, key, "formal-gtc-1", true, formalTestPrice, 10, 1)
	gtc.TimeInForce = "GTC"
	repo2 := &stubRepo{claimResult: false, storedOK: true, stored: StoredOrder{
		ID: "formal-gtc-1", UserAddr: gtc.Maker, Side: "buy", Price: gtc.Price, Qty: gtc.Qty, Status: "OPEN", Expiry: gtc.Expiry,
	}}
	entry2 := NewOrderEntry(formalVerifier(), repo2, &stubFills{}, &recordingExecutor{}, nil, nil, nil)
	res, err := entry2.PlaceOrder(context.Background(), gtc)
	if err != nil {
		t.Fatalf("explicit GTC must be accepted: %v", err)
	}
	if res.Status != "OPEN" {
		t.Fatalf("want existing status OPEN, got %s", res.Status)
	}
}

func TestOrderEntry_RejectsTamperedSignature(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-badsig-1", true, formalTestPrice, 10, 1)
	req.Price = strconv.FormatInt(formalTestPrice+1, 10)

	repo := &stubRepo{claimResult: true}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, &recordingExecutor{}, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("want ErrSignatureInvalid, got %v", err)
	}
	if repo.claimCalled != 0 {
		t.Fatal("failed signature must not claim")
	}
}

func TestOrderEntry_RejectsExpiredOrder(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequestWithExpiry(t, key, "formal-expired-1", true, formalTestPrice, 10, 1, time.Now().Add(-time.Minute).Unix())

	repo := &stubRepo{claimResult: true}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, &recordingExecutor{}, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("want ErrSignatureInvalid, got %v", err)
	}
	if repo.claimCalled != 0 {
		t.Fatal("expired order must not claim")
	}
}

func TestOrderEntry_TradingGateBlocksBeforeClaim(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-gate-1", true, formalTestPrice, 10, 1)

	repo := &stubRepo{claimResult: true}
	gate := NewHaltGate(&stubHalt{halted: true})
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, &recordingExecutor{}, gate, nil, nil)

	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrTradingHalted) {
		t.Fatalf("want ErrTradingHalted, got %v", err)
	}
	if repo.claimCalled != 0 {
		t.Fatal("halted store must not claim an order")
	}
}

func TestOrderEntry_DuplicateConflictOnParams(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-dup-1", true, formalTestPrice, 10, 1)

	repo := &stubRepo{claimResult: false, storedOK: true, stored: StoredOrder{
		ID: "formal-dup-1", UserAddr: req.Maker, Side: "buy",
		Price: req.Price, Qty: "11", Status: "OPEN", Expiry: req.Expiry,
	}}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, &recordingExecutor{}, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrOrderIDConflict) {
		t.Fatalf("want ErrOrderIDConflict, got %v", err)
	}
}

func TestOrderEntry_DuplicateConflictOnSignatureNonce(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-dup-nonce", true, formalTestPrice, 10, 1)

	repo := &stubRepo{
		claimResult: false,
		storedOK:    true,
		stored: StoredOrder{
			ID: "formal-dup-nonce", UserAddr: req.Maker, Side: "buy",
			Price: req.Price, Qty: req.Qty, Status: "OPEN", Expiry: req.Expiry,
		},
		storedSigOK: true,
		storedSig: StoredSignature{
			Maker: req.Maker, IsLong: true, Price: req.Price, Qty: req.Qty,
			Nonce: "99", Expiry: req.Expiry,
		},
	}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, &recordingExecutor{}, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrOrderIDConflict) {
		t.Fatalf("different signed nonce must conflict, got %v", err)
	}
}

func TestOrderEntry_DuplicateSameParamsIsIdempotent(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-dup-ok", true, formalTestPrice, 10, 1)

	repo := &stubRepo{
		claimResult: false,
		storedOK:    true,
		stored: StoredOrder{
			ID: "formal-dup-ok", UserAddr: req.Maker, Side: "buy",
			Price: req.Price, Qty: req.Qty, Status: "PARTIAL", FilledQty: "4", Expiry: req.Expiry,
		},
		storedSigOK: true,
		storedSig: StoredSignature{
			Maker: req.Maker, IsLong: true, Price: req.Price, Qty: req.Qty, Nonce: req.Nonce, Expiry: req.Expiry,
		},
	}
	fills := &stubFills{fills: []types.FillResult{{MakerOrderID: "formal-dmk", TakerOrderID: "formal-dup-ok", Price: req.Price, Qty: "4"}}}
	exec := &recordingExecutor{}
	entry := NewOrderEntry(formalVerifier(), repo, fills, exec, nil, nil, nil)

	res, err := entry.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatalf("duplicate same params must not error: %v", err)
	}
	if res.Status != "PARTIAL" || len(res.Fills) != 1 {
		t.Fatalf("idempotent result mismatch: %+v", res)
	}
	if exec.calls != 0 {
		t.Fatalf("duplicate request must not re-execute: calls=%d", exec.calls)
	}
	if repo.ensureCalled != 0 {
		t.Fatalf("signature already present must not be rewritten: ensure=%d", repo.ensureCalled)
	}
}

func TestOrderEntry_DuplicateWithoutSignatureHealsIt(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-heal-1", true, formalTestPrice, 10, 1)

	repo := &stubRepo{
		claimResult: false,
		storedOK:    true,
		stored: StoredOrder{
			ID: "formal-heal-1", UserAddr: req.Maker, Side: "buy",
			Price: req.Price, Qty: req.Qty, Status: "OPEN", Expiry: req.Expiry,
		},
	}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, &recordingExecutor{}, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); err != nil {
		t.Fatalf("missing signature must be healed: %v", err)
	}
	if repo.ensureCalled != 1 {
		t.Fatalf("want signature healed once, got %d", repo.ensureCalled)
	}
}

func TestOrderEntry_RollsBackClaimWhenExecutionNotReady(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-noready-1", true, formalTestPrice, 10, 1)

	repo := &stubRepo{claimResult: true, releaseResult: true}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, nil, nil, nil, nil)

	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrExecutionNotReady) {
		t.Fatalf("want ErrExecutionNotReady, got %v", err)
	}
	if repo.releaseCalled != 1 {
		t.Fatalf("claim must be rolled back exactly once, got %d", repo.releaseCalled)
	}
}

func TestOrderEntry_ClaimRaceWithoutVisibleRowIsRetryable(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-race-1", true, formalTestPrice, 10, 1)

	repo := &stubRepo{claimResult: false, storedOK: false}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, &recordingExecutor{}, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrOrderStateUnavailable) {
		t.Fatalf("want ErrOrderStateUnavailable, got %v", err)
	}
}

// 空 TIF 必须在入口内规范化为签名可授权的默认策略，且执行阶段拿到的是规范化后的值。
func TestOrderEntry_NormalizesEmptyTIFToDefault(t *testing.T) {
	key := formalKey(t)
	req := formalSignedRequest(t, key, "formal-tif-default-1", true, formalTestPrice, 10, 1)
	if req.TimeInForce != "" {
		t.Fatalf("precondition: request tif should be empty, got %q", req.TimeInForce)
	}

	repo := &stubRepo{claimResult: true}
	exec := &recordingExecutor{}
	entry := NewOrderEntry(formalVerifier(), repo, &stubFills{}, exec, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); err != nil {
		t.Fatalf("place order: %v", err)
	}
	if exec.capture == nil {
		t.Fatal("executor must receive the claimed order")
	}
	if exec.capture.TIF != SignatureAuthorizedTimeInForce {
		t.Fatalf("want normalized tif %q, got %q", SignatureAuthorizedTimeInForce, exec.capture.TIF)
	}
	if req.TimeInForce != "" {
		t.Fatalf("entry must not mutate caller request, got %q", req.TimeInForce)
	}
}
