package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/chantrumps/felix-perp-api/pkg/marketdata"
)

type fakeMarket struct {
	list    *marketdata.MarketList
	quote   *marketdata.Quote
	candles *marketdata.Candles
	status  *marketdata.Status
	err     error
}

func (f *fakeMarket) List(ctx context.Context, marketType string) (*marketdata.MarketList, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.list, nil
}

func (f *fakeMarket) Ticker(ctx context.Context, symbol string) (*marketdata.Quote, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.quote, nil
}

func (f *fakeMarket) Candles(ctx context.Context, symbol, interval string, limit int) (*marketdata.Candles, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.candles, nil
}

func (f *fakeMarket) Status(ctx context.Context) *marketdata.Status {
	return f.status
}

func marketTestServer(f *fakeMarket) *httptest.Server {
	srv := New(nil)
	srv.SetMarketData(f)
	mux := http.NewServeMux()
	srv.RegisterMux(mux)
	return httptest.NewServer(mux)
}

func TestMarketsListEndpoint(t *testing.T) {
	fake := &fakeMarket{list: &marketdata.MarketList{
		Type:  "crypto",
		Count: 1,
		Items: []marketdata.Quote{{Symbol: "BTC-PERP", Price: "60000.00", Source: "binance"}},
	}}
	srv := marketTestServer(fake)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/markets?type=crypto")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var body marketdata.MarketList
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Count != 1 || body.Items[0].Symbol != "BTC-PERP" {
		t.Fatalf("unexpected body: %+v", body)
	}
}

func TestMarketsListInvalidTypeIs400(t *testing.T) {
	srv := marketTestServer(&fakeMarket{err: errors.New("unsupported market type")})
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/markets?type=futures")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.StatusCode)
	}
}

func TestMarketTickerEndpoint(t *testing.T) {
	srv := marketTestServer(&fakeMarket{quote: &marketdata.Quote{Symbol: "ETH", Price: "3000.00"}})
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/markets/eth/ticker")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var body marketdata.Quote
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Symbol != "ETH" || body.Price != "3000.00" {
		t.Fatalf("unexpected body: %+v", body)
	}
}

func TestMarketCandlesEndpoint(t *testing.T) {
	srv := marketTestServer(&fakeMarket{candles: &marketdata.Candles{
		Symbol: "ETH", Interval: "1h", Source: "binance",
		Candles: []marketdata.Candle{{T: 1, O: "1", H: "2", L: "1", C: "2", V: "3"}},
	}})
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/markets/eth/candles?interval=1h&limit=50")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var body marketdata.Candles
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(body.Candles) != 1 || body.Candles[0].C != "2" {
		t.Fatalf("unexpected candles: %+v", body)
	}
}

func TestMarketStatusEndpoint(t *testing.T) {
	srv := marketTestServer(&fakeMarket{status: &marketdata.Status{GeneratedAt: 123}})
	defer srv.Close()
	resp, err := http.Get(srv.URL + "/api/markets/status")
	if err != nil {
		t.Fatalf("request error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var body marketdata.Status
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.GeneratedAt != 123 {
		t.Fatalf("unexpected status body: %+v", body)
	}
}

func TestMarketEndpointsUnavailableWithoutService(t *testing.T) {
	srv := New(nil)
	mux := http.NewServeMux()
	srv.RegisterMux(mux)
	ts := httptest.NewServer(mux)
	defer ts.Close()

	for _, path := range []string{"/api/markets", "/api/markets/status", "/api/markets/eth/ticker", "/api/markets/eth/candles"} {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatalf("request error: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s: expected 503, got %d", path, resp.StatusCode)
		}
	}
}

func TestReadOnlyCORSMiddleware(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := ReadOnlyCORSMiddleware([]string{"http://127.0.0.1:5173"})(next)

	// 允许的来源 + 只读行情路径：返回 CORS 头
	req := httptest.NewRequest(http.MethodGet, "/api/markets?type=crypto", nil)
	req.Header.Set("Origin", "http://127.0.0.1:5173")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://127.0.0.1:5173" {
		t.Fatalf("expected CORS header for allowed origin, got %q", got)
	}

	// 未配置的来源：不返回 CORS 头
	req2 := httptest.NewRequest(http.MethodGet, "/api/markets", nil)
	req2.Header.Set("Origin", "https://evil.example")
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if got := rec2.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("must not allow unknown origin, got %q", got)
	}

	// 写接口：即使来源被允许也不下发 CORS 头
	req3 := httptest.NewRequest(http.MethodPost, "/api/orders", nil)
	req3.Header.Set("Origin", "http://127.0.0.1:5173")
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)
	if got := rec3.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Fatalf("write endpoints must not get CORS headers, got %q", got)
	}

	// 预检请求
	req4 := httptest.NewRequest(http.MethodOptions, "/api/markets", nil)
	req4.Header.Set("Origin", "http://127.0.0.1:5173")
	rec4 := httptest.NewRecorder()
	handler.ServeHTTP(rec4, req4)
	if rec4.Code != http.StatusNoContent {
		t.Fatalf("expected 204 for preflight, got %d", rec4.Code)
	}
}
