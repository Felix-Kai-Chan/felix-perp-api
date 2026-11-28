package marketdata

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newFakePython 起一个模拟 Python 行情服务的测试服务器。
func newFakePython(t *testing.T, quotesHandler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/quotes", quotesHandler)
	mux.HandleFunc("/v1/candles", func(w http.ResponseWriter, r *http.Request) {
		symbol := r.URL.Query().Get("symbol")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"symbol":   symbol,
			"interval": r.URL.Query().Get("interval"),
			"source":   "binance",
			"stale":    false,
			"candles": []map[string]any{
				{"t": 1700000000000, "o": "10.0", "h": "11.0", "l": "9.0", "c": "10.5", "v": "100.0"},
				{"t": 1700000060000, "o": "10.5", "h": "12.0", "l": "10.0", "c": "11.5", "v": "120.0"},
			},
		})
	})
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok"})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func nineQuotesPayload() map[string]any {
	symbols := []string{"BTC", "ETH", "SOL", "BNB", "XRP", "DOGE", "ADA", "AVAX", "LINK"}
	items := make([]map[string]any, 0, len(symbols))
	for _, s := range symbols {
		items = append(items, map[string]any{
			"symbol":         s,
			"price":          "100.00",
			"change_24h_pct": "1.50",
			"volume_24h":     "1000.00",
			"quote_ccy":      "USDT",
			"source":         "binance",
			"updated_at":     time.Now().UnixMilli(),
			"delay_seconds":  1,
			"stale":          false,
			"tradable":       false,
		})
	}
	return map[string]any{
		"symbols":      symbols,
		"updated_at":   time.Now().UnixMilli(),
		"stale":        false,
		"unavailable":  false,
		"items":        items,
		"providers_ok": []string{"binance"},
	}
}

func TestListCryptoReturnsNineMarkets(t *testing.T) {
	srv := newFakePython(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(nineQuotesPayload())
	})
	svc := New(Config{CryptoBaseURL: srv.URL, QuoteTTL: time.Second})

	list, err := svc.List(context.Background(), "crypto")
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if list.Count != 9 || len(list.Items) != 9 {
		t.Fatalf("expected 9 crypto items, got %d", len(list.Items))
	}
	if list.Items[0].Symbol != "BTC-PERP" || !list.Items[0].Tradable {
		t.Fatalf("first item must be tradable BTC-PERP, got %+v", list.Items[0])
	}
	if list.Items[0].Price != "100.00" {
		t.Fatalf("expected price from upstream, got %q", list.Items[0].Price)
	}
	for _, item := range list.Items[1:] {
		if item.Tradable {
			t.Fatalf("%s must be read-only", item.Symbol)
		}
	}
	if list.Stale || list.Unavailable {
		t.Fatalf("list should be fresh, got stale=%v unavailable=%v", list.Stale, list.Unavailable)
	}
}

func TestListCryptoMapsBTCMarketToBTCData(t *testing.T) {
	var gotSymbols string
	srv := newFakePython(t, func(w http.ResponseWriter, r *http.Request) {
		gotSymbols = r.URL.Query().Get("symbols")
		_ = json.NewEncoder(w).Encode(nineQuotesPayload())
	})
	svc := New(Config{CryptoBaseURL: srv.URL, QuoteTTL: time.Second})
	if _, err := svc.List(context.Background(), "crypto"); err != nil {
		t.Fatalf("List error: %v", err)
	}
	if gotSymbols != "" {
		t.Fatalf("expected whole-list fetch (empty symbols param), got %q", gotSymbols)
	}
}

func TestListCryptoCachesUpstream(t *testing.T) {
	var calls int32
	srv := newFakePython(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		_ = json.NewEncoder(w).Encode(nineQuotesPayload())
	})
	svc := New(Config{CryptoBaseURL: srv.URL, QuoteTTL: time.Second})
	for i := 0; i < 5; i++ {
		if _, err := svc.List(context.Background(), "crypto"); err != nil {
			t.Fatalf("List error: %v", err)
		}
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 upstream call within TTL, got %d", got)
	}
}

func TestListCryptoMergesConcurrentRequests(t *testing.T) {
	var calls int32
	release := make(chan struct{})
	srv := newFakePython(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		<-release
		_ = json.NewEncoder(w).Encode(nineQuotesPayload())
	})
	svc := New(Config{CryptoBaseURL: srv.URL, QuoteTTL: time.Second})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.List(context.Background(), "crypto")
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("expected 1 upstream call for merged requests, got %d", got)
	}
}

func TestListCryptoUpstreamDownReturnsNoFakePrice(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()

	svc := New(Config{CryptoBaseURL: srv.URL, QuoteTTL: time.Second})
	list, err := svc.List(context.Background(), "crypto")
	if err != nil {
		t.Fatalf("List must not fail hard: %v", err)
	}
	if !list.Stale || !list.Unavailable {
		t.Fatalf("expected unavailable list, got stale=%v unavailable=%v", list.Stale, list.Unavailable)
	}
	for _, item := range list.Items {
		if item.Price != "" {
			t.Fatalf("%s must not carry a fabricated price, got %q", item.Symbol, item.Price)
		}
		if item.UnavailableReason == "" {
			t.Fatalf("%s must explain why it is unavailable", item.Symbol)
		}
	}
}

func TestCandlesForBTCPerpUsesBTCDataSymbol(t *testing.T) {
	var gotSymbol string
	srv := newFakePython(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(nineQuotesPayload())
	})
	// override candles handler to capture symbol
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/candles", func(w http.ResponseWriter, r *http.Request) {
		gotSymbol = r.URL.Query().Get("symbol")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"symbol": gotSymbol, "interval": "1h", "source": "binance", "stale": false,
			"candles": []map[string]any{{"t": 1700000000000, "o": "1", "h": "2", "l": "1", "c": "2", "v": "3"}},
		})
	})
	candleSrv := httptest.NewServer(mux)
	defer candleSrv.Close()

	svc := New(Config{CryptoBaseURL: candleSrv.URL, CandleTTL: time.Second})
	candles, err := svc.Candles(context.Background(), "BTC-PERP", "1h", 200)
	if err != nil {
		t.Fatalf("Candles error: %v", err)
	}
	if gotSymbol != "BTC" {
		t.Fatalf("BTC-PERP must map to upstream symbol BTC, got %q", gotSymbol)
	}
	if candles.Symbol != "BTC-PERP" {
		t.Fatalf("response symbol must stay BTC-PERP, got %q", candles.Symbol)
	}
	if len(candles.Candles) != 1 || candles.Source != "binance" {
		t.Fatalf("unexpected candles payload: %+v", candles)
	}
	_ = srv
}

func TestCandlesRejectsUnknownSymbolAndInterval(t *testing.T) {
	svc := New(Config{CryptoBaseURL: "http://127.0.0.1:1", CandleTTL: time.Second})
	if _, err := svc.Candles(context.Background(), "OP", "1h", 200); err == nil {
		t.Fatal("expected error for unknown symbol")
	}
	if _, err := svc.Candles(context.Background(), "ETH", "3h", 200); err == nil {
		t.Fatal("expected error for unsupported interval")
	}
}

func TestCandlesUpstreamFailureReturnsEmptyNotFabricated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusBadGateway)
	}))
	defer srv.Close()
	svc := New(Config{CryptoBaseURL: srv.URL, CandleTTL: time.Second})
	candles, err := svc.Candles(context.Background(), "ETH", "1h", 200)
	if err != nil {
		t.Fatalf("Candles must not fail hard: %v", err)
	}
	if len(candles.Candles) != 0 || !candles.Stale || candles.Error == "" {
		t.Fatalf("expected empty stale candles, got %+v", candles)
	}
}

func TestStocksWithoutProviderAreUnconfigured(t *testing.T) {
	svc := New(Config{CryptoBaseURL: "http://127.0.0.1:1"})
	list, err := svc.List(context.Background(), "stocks")
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if list.Count != 5 {
		t.Fatalf("expected 5 stock symbols, got %d", list.Count)
	}
	for _, item := range list.Items {
		if item.Configured {
			t.Fatalf("%s must report configured=false", item.Symbol)
		}
		if item.Price != "" {
			t.Fatalf("%s must not have a price when unconfigured", item.Symbol)
		}
		if item.UnavailableReason == "" {
			t.Fatalf("%s must explain unavailability", item.Symbol)
		}
	}
}

func TestIndexTypeReturnsTwoIndices(t *testing.T) {
	svc := New(Config{CryptoBaseURL: "http://127.0.0.1:1"})
	list, err := svc.List(context.Background(), "index")
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if list.Count != 2 || list.Items[0].Symbol != "NASDAQ" || list.Items[1].Symbol != "NDX" {
		t.Fatalf("unexpected index list: %+v", list.Items)
	}
	for _, item := range list.Items {
		if item.Price != "" || !item.Stale {
			t.Fatalf("%s must stay unavailable without a license", item.Symbol)
		}
	}
}

func TestListAllIncludesSixteenMarkets(t *testing.T) {
	srv := newFakePython(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(nineQuotesPayload())
	})
	svc := New(Config{CryptoBaseURL: srv.URL, QuoteTTL: time.Second})
	list, err := svc.List(context.Background(), "all")
	if err != nil {
		t.Fatalf("List error: %v", err)
	}
	if list.Count != 16 {
		t.Fatalf("expected 16 markets, got %d", list.Count)
	}
}

func TestUnsupportedMarketType(t *testing.T) {
	svc := New(Config{CryptoBaseURL: "http://127.0.0.1:1"})
	if _, err := svc.List(context.Background(), "futures"); err == nil {
		t.Fatal("expected error for unsupported market type")
	}
}

func TestStatusReportsProviders(t *testing.T) {
	srv := newFakePython(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(nineQuotesPayload())
	})
	svc := New(Config{CryptoBaseURL: srv.URL, QuoteTTL: time.Second})
	st := svc.Status(context.Background())
	if st.Crypto.Provider == "" {
		t.Fatal("crypto status must name its provider")
	}
	if st.Stocks.Configured {
		t.Fatal("stocks must be unconfigured without a provider")
	}
	if st.Indices.Configured {
		t.Fatal("indices must be unconfigured without a license")
	}
	if len(st.Sources) != 3 {
		t.Fatalf("expected 3 sources, got %d", len(st.Sources))
	}
}

func TestTickerUnknownSymbol(t *testing.T) {
	svc := New(Config{CryptoBaseURL: "http://127.0.0.1:1"})
	if _, err := svc.Ticker(context.Background(), "NOPE"); err == nil {
		t.Fatal("expected error for unknown symbol")
	}
}

func TestTickerReturnsMatchingMarket(t *testing.T) {
	srv := newFakePython(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(nineQuotesPayload())
	})
	svc := New(Config{CryptoBaseURL: srv.URL, QuoteTTL: time.Second})
	quote, err := svc.Ticker(context.Background(), "eth")
	if err != nil {
		t.Fatalf("Ticker error: %v", err)
	}
	if quote.Symbol != "ETH" || quote.Price != "100.00" {
		t.Fatalf("unexpected ticker: %+v", quote)
	}
}

func TestParseLimit(t *testing.T) {
	cases := map[string]int{"": 200, "abc": 200, "0": 200, "50": 50, "5000": 1000}
	for raw, want := range cases {
		if got := parseLimit(raw); got != want {
			t.Fatalf("parseLimit(%q)=%d want %d", raw, got, want)
		}
	}
}

func TestFormattingHelpers(t *testing.T) {
	if got := fmt.Sprint(nowMillis(time.Unix(1, 0))); got != "1000" {
		t.Fatalf("nowMillis expected 1000, got %s", got)
	}
}
