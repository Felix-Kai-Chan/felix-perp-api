package stocks

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/marketdata"
)

func newFakeAlpaca(t *testing.T, snapshotStatus int) (*httptest.Server, *int) {
	t.Helper()
	calls := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/v2/stocks/snapshots", func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("APCA-API-KEY-ID") == "" {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		if snapshotStatus != 0 && snapshotStatus != http.StatusOK {
			http.Error(w, "denied", snapshotStatus)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"AAPL": map[string]any{
				"latestTrade":  map[string]any{"p": 189.55, "t": time.Now().Add(-3 * time.Second).UTC().Format(time.RFC3339Nano)},
				"prevDailyBar": map[string]any{"o": 180.0, "h": 182.0, "l": 179.0, "c": 185.0, "v": 1000.0},
				"dailyBar":     map[string]any{"o": 186.0, "h": 190.0, "l": 185.0, "c": 189.55, "v": 12345.0},
			},
		})
	})
	mux.HandleFunc("/v2/stocks/AAPL/bars", func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]any{
			"bars": []map[string]any{
				{"t": "2026-06-15T13:00:00Z", "o": 186.0, "h": 187.0, "l": 185.5, "c": 186.8, "v": 100.0},
				{"t": "2026-06-15T14:00:00Z", "o": 186.8, "h": 190.0, "l": 186.0, "c": 189.55, "v": 220.0},
			},
		})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestUnconfiguredProviderReturnsNoPrices(t *testing.T) {
	p := New(Config{})
	if p.Configured() {
		t.Fatal("provider must be unconfigured without keys")
	}
	quotes, err := p.Quotes(context.Background(), []string{"AAPL", "NVDA"})
	if err == nil {
		t.Fatal("expected ErrNotConfigured")
	}
	for _, symbol := range []string{"AAPL", "NVDA"} {
		q := quotes[symbol]
		if q.Configured || q.Price != "" {
			t.Fatalf("%s must be unconfigured with an empty price, got %+v", symbol, q)
		}
		if q.UnavailableReason == "" {
			t.Fatalf("%s must explain why it is unavailable", symbol)
		}
	}
}

func TestIndexSymbolsRequireLicense(t *testing.T) {
	p := New(Config{KeyID: "k", Secret: "s"})
	quotes, err := p.Quotes(context.Background(), []string{"NASDAQ", "NDX"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, symbol := range []string{"NASDAQ", "NDX"} {
		q := quotes[symbol]
		if q.Price != "" {
			t.Fatalf("%s must not have a price without a license", symbol)
		}
		if !strings.Contains(q.UnavailableReason, "Nasdaq license") {
			t.Fatalf("%s must state the licensing reason, got %q", symbol, q.UnavailableReason)
		}
		if q.MarketType != string(marketdata.MarketTypeIndex) {
			t.Fatalf("%s must be typed as index, got %q", symbol, q.MarketType)
		}
	}
}

func TestQuotesFromFakeAlpaca(t *testing.T) {
	srv, _ := newFakeAlpaca(t, http.StatusOK)
	p := New(Config{KeyID: "k", Secret: "s", BaseURL: srv.URL, Feed: "iex"})

	quotes, err := p.Quotes(context.Background(), []string{"AAPL"})
	if err != nil {
		t.Fatalf("Quotes error: %v", err)
	}
	q := quotes["AAPL"]
	if q.Price == "" || q.Price == "0" {
		t.Fatalf("expected real price, got %+v", q)
	}
	if q.Source != "alpaca" {
		t.Fatalf("expected source alpaca, got %q", q.Source)
	}
	if q.Change24hPct == "" {
		t.Fatal("expected 24h change computed from prevDailyBar")
	}
	if q.DelaySeconds < 0 {
		t.Fatalf("delay must not be negative, got %d", q.DelaySeconds)
	}
	if q.Coverage == "" || !strings.Contains(strings.ToLower(q.Coverage), "iex") {
		t.Fatalf("coverage must state the real feed, got %q", q.Coverage)
	}
	if q.MarketStatus == "" {
		t.Fatal("market_status must be set")
	}
	if q.Tradable {
		t.Fatal("stocks must never be tradable")
	}
}

func TestQuotesRejectedCredentials(t *testing.T) {
	srv, _ := newFakeAlpaca(t, http.StatusForbidden)
	p := New(Config{KeyID: "k", Secret: "s", BaseURL: srv.URL})
	quotes, err := p.Quotes(context.Background(), []string{"AAPL"})
	if err == nil {
		t.Fatal("expected error on 403")
	}
	if quotes["AAPL"].Price != "" {
		t.Fatal("must not return a price when the provider rejects the request")
	}
	if quotes["AAPL"].Error == "" {
		t.Fatal("must surface the provider error")
	}
}

func TestCandlesRejectUnsupportedInterval(t *testing.T) {
	p := New(Config{KeyID: "k", Secret: "s"})
	if _, _, err := p.Candles(context.Background(), "AAPL", "4h", 100); err == nil {
		t.Fatal("4h is not supported by the alpaca adapter and must error, not fabricate")
	}
}

func TestCandlesFromFakeAlpaca(t *testing.T) {
	srv, _ := newFakeAlpaca(t, http.StatusOK)
	p := New(Config{KeyID: "k", Secret: "s", BaseURL: srv.URL})
	rows, _, err := p.Candles(context.Background(), "AAPL", "1h", 200)
	if err != nil {
		t.Fatalf("Candles error: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("expected 2 bars, got %d", len(rows))
	}
	if rows[0].T >= rows[1].T {
		t.Fatal("bars must be ascending by time")
	}
	if rows[1].O == "" || rows[1].C == "" {
		t.Fatalf("OHLC must be populated: %+v", rows[1])
	}
}

func TestCandlesForIndexRejected(t *testing.T) {
	p := New(Config{KeyID: "k", Secret: "s"})
	if _, _, err := p.Candles(context.Background(), "NDX", "1h", 100); err == nil {
		t.Fatal("index candles must be rejected without a license")
	}
}

func TestCapabilitiesDoNotOverstateFeed(t *testing.T) {
	p := New(Config{KeyID: "k", Secret: "s", Feed: "iex"})
	configured, coverage, note := p.Capabilities()
	if !configured {
		t.Fatal("expected configured")
	}
	if !strings.Contains(coverage, "IEX") {
		t.Fatalf("coverage must mention IEX, got %q", coverage)
	}
	if !strings.Contains(note, "15 minutes") {
		t.Fatalf("note must disclose the free-tier history limitation, got %q", note)
	}
}

func TestMarketStatusDoesNotPanic(t *testing.T) {
	status := marketStatus(time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC))
	switch status {
	case "open", "closed", "pre", "post", "unknown":
	default:
		t.Fatalf("unexpected market status %q", status)
	}
}

func TestFormatHelpers(t *testing.T) {
	if got := formatFloat(189.55); got != "189.55" {
		t.Fatalf("formatFloat(189.55)=%q", got)
	}
	if got := changePct(110, 100); got != "10.00" {
		t.Fatalf("changePct=%q", got)
	}
	if got := parseAlpacaTime("2026-06-15T13:00:00Z"); got <= 0 {
		t.Fatalf("parseAlpacaTime failed: %d", got)
	}
	if got := parseAlpacaTime(""); got != 0 {
		t.Fatalf("parseAlpacaTime(\"\")=%d", got)
	}
}
