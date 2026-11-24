package api

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
)

// mockOracle 可控 MarkPriceOracleReader 测试替身。
type mockOracle struct {
	price *big.Int
	valid bool
	err   error
}

func (m *mockOracle) GetMarkPriceSafe(ctx context.Context) (*big.Int, bool, error) {
	if m.err != nil {
		return nil, false, m.err
	}
	return m.price, m.valid, nil
}

// fakePositions 提供固定持仓快照。
type fakePositions struct{ pos []*obtypes.Position }

func (f fakePositions) GetAllPositions() []*obtypes.Position { return f.pos }

func e18(v int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(v), big.NewInt(1e18))
}

func longPosition() []*obtypes.Position {
	return []*obtypes.Position{
		{
			User:     "0x1111111111111111111111111111111111111111",
			Symbol:   obtypes.DefaultSymbol,
			Side:     obtypes.Long,
			Qty:      big.NewInt(1e8),
			AvgPrice: big.NewInt(64000 * 1e8),
		},
	}
}

func newTestServer(oracle MarkPriceOracleReader, pos PositionSource) *Server {
	s := New(nil)
	s.SetPositions(pos)
	s.SetOracle(oracle)
	return s
}

func serve(s *Server, method, target string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	s.RegisterMux(mux)
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestMarginUsesTrustedOraclePrice(t *testing.T) {
	s := newTestServer(&mockOracle{price: e18(65000), valid: true}, fakePositions{longPosition()})
	rec := serve(s, http.MethodGet, "/api/margin")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out["mark_price"] != "65000.00000000" {
		t.Fatalf("mark_price = %v, want 65000.00000000", out["mark_price"])
	}
	items, _ := out["positions"].([]any)
	if len(items) != 1 {
		t.Fatalf("positions = %d, want 1", len(items))
	}
}

func TestMarginIgnoresForgedMarkParam(t *testing.T) {
	// 用户传入伪造 mark=1，结果必须与不传时完全一致（服务端忽略该参数）。
	s := newTestServer(&mockOracle{price: e18(65000), valid: true}, fakePositions{longPosition()})

	base := serve(s, http.MethodGet, "/api/margin")
	forged := serve(s, http.MethodGet, "/api/margin?mark=1")

	if forged.Code != http.StatusOK {
		t.Fatalf("forged status = %d", forged.Code)
	}
	var a, b map[string]any
	_ = json.Unmarshal(base.Body.Bytes(), &a)
	_ = json.Unmarshal(forged.Body.Bytes(), &b)
	if a["mark_price"] != b["mark_price"] {
		t.Fatalf("forged mark changed result: base=%v forged=%v", a["mark_price"], b["mark_price"])
	}
	if b["mark_price"] == "1.00000000" {
		t.Fatal("forged mark price leaked into calculation")
	}
}

func TestMarginInvalidOracleReturns503(t *testing.T) {
	s := newTestServer(&mockOracle{price: e18(65000), valid: false}, fakePositions{longPosition()})
	rec := serve(s, http.MethodGet, "/api/margin")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestMarginOracleRPCErrorReturns503(t *testing.T) {
	s := newTestServer(&mockOracle{err: errors.New("rpc down")}, fakePositions{longPosition()})
	rec := serve(s, http.MethodGet, "/api/margin")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestMarginNoOracleReturns503(t *testing.T) {
	s := newTestServer(nil, fakePositions{longPosition()})
	rec := serve(s, http.MethodGet, "/api/margin")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestPriceEndpointReturnsTrustedMark(t *testing.T) {
	s := newTestServer(&mockOracle{price: e18(65000), valid: true}, fakePositions{longPosition()})
	rec := serve(s, http.MethodGet, "/api/price")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if out["mark_price"] != "65000.00000000" {
		t.Fatalf("mark_price = %v", out["mark_price"])
	}
	if out["valid"] != true {
		t.Fatalf("valid = %v, want true", out["valid"])
	}
	if out["mark_price_1e8"] != "6500000000000" {
		t.Fatalf("mark_price_1e8 = %v, want 6500000000000", out["mark_price_1e8"])
	}
}

func TestPriceEndpointOracleErrorReturns503(t *testing.T) {
	s := newTestServer(&mockOracle{err: errors.New("rpc down")}, fakePositions{longPosition()})
	rec := serve(s, http.MethodGet, "/api/price")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", rec.Code)
	}
}

func TestTrustedMarkPriceConversion(t *testing.T) {
	// 65000.12345678 在 1e18 下的表示，转换到 1e8 应精确向下取整。
	p1e18, _ := new(big.Int).SetString("65000123456780000000000", 10)
	s := New(nil)
	s.SetOracle(&mockOracle{price: p1e18, valid: true})
	got, err := s.trustedMarkPriceE8(context.Background())
	if err != nil {
		t.Fatalf("trustedMarkPriceE8: %v", err)
	}
	if got.String() != "6500012345678" {
		t.Fatalf("got %s, want 6500012345678", got.String())
	}
}

func TestTrustedMarkPriceZeroRejected(t *testing.T) {
	s := New(nil)
	s.SetOracle(&mockOracle{price: big.NewInt(0), valid: true})
	if _, err := s.trustedMarkPriceE8(context.Background()); err == nil {
		t.Fatal("expected error for zero price")
	}
}

func TestFormat1e8(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{65000 * 1e8, "65000.00000000"},
		{6500012345678, "65000.12345678"},
		{1, "0.00000001"},
		{0, "0.00000000"},
	}
	for _, c := range cases {
		if got := format1e8(big.NewInt(c.in)); got != c.want {
			t.Fatalf("format1e8(%d) = %s, want %s", c.in, got, c.want)
		}
	}
}
