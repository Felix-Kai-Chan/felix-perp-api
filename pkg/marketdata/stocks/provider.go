// Package stocks 提供股票/指数只读行情来源（Alpaca）。
//
// 安全约定：
//   - API Key 只从环境变量读取，绝不写入源码、日志或前端；
//   - 未配置 Key 时返回 configured=false，且不返回任何价格；
//   - 不伪造历史 K 线：免费档拿不到的历史区间直接返回错误；
//   - 指数（NASDAQ Composite / NASDAQ-100）需要 Nasdaq 授权，
//     未授权时返回明确不可用原因，禁止用 ETF 代理。
package stocks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/marketdata"
)

const (
	DefaultDataURL = "https://data.alpaca.markets"
	// DefaultFeed 免费档只有 IEX 实时数据；付费后才可切到 sip。
	DefaultFeed = "iex"
)

// ErrNotConfigured 未配置 API Key。
var ErrNotConfigured = errors.New("alpaca credentials not configured (ALPACA_KEY_ID / ALPACA_SECRET)")

// ErrIndexNotLicensed 指数数据未授权。
var ErrIndexNotLicensed = errors.New("index data requires a Nasdaq license; not configured")

// indexSymbols 明确标记为指数、需要单独授权的标的。
var indexSymbols = map[string]bool{"NASDAQ": true, "NDX": true}

// Provider Alpaca 行情适配器。
type Provider struct {
	keyID   string
	secret  string
	feed    string
	baseURL string
	client  *http.Client
	now     func() time.Time

	mu          sync.Mutex
	lastAttempt int64
	lastSuccess int64
	lastError   string
}

// Config 股票数据源配置（全部来自环境变量）。
type Config struct {
	// Provider 目前仅支持 "alpaca"；留空时默认 alpaca。
	Provider string
	KeyID    string
	Secret   string
	Feed     string
	BaseURL  string
	Timeout  time.Duration
}

// ConfigFromEnv 从环境变量读取配置；缺失 Key 时返回未配置的 Config（不报错）。
func ConfigFromEnv() Config {
	feed := strings.ToLower(strings.TrimSpace(os.Getenv("ALPACA_FEED")))
	if feed == "" {
		feed = DefaultFeed
	}
	base := strings.TrimSpace(os.Getenv("ALPACA_DATA_URL"))
	if base == "" {
		base = DefaultDataURL
	}
	provider := strings.ToLower(strings.TrimSpace(os.Getenv("STOCK_DATA_PROVIDER")))
	if provider == "" {
		provider = "alpaca"
	}
	return Config{
		Provider: provider,
		KeyID:    strings.TrimSpace(os.Getenv("ALPACA_KEY_ID")),
		Secret:   strings.TrimSpace(os.Getenv("ALPACA_SECRET")),
		Feed:     feed,
		BaseURL:  base,
		Timeout:  8 * time.Second,
	}
}

// New 构造 Provider。keyID/secret 为空时视为未配置。
func New(cfg Config) *Provider {
	if cfg.Feed == "" {
		cfg.Feed = DefaultFeed
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultDataURL
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 8 * time.Second
	}
	return &Provider{
		keyID:   cfg.KeyID,
		secret:  cfg.Secret,
		feed:    cfg.Feed,
		baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		client:  &http.Client{Timeout: cfg.Timeout},
		now:     time.Now,
	}
}

// Configured 是否已配置 Key。
func (p *Provider) Configured() bool {
	return p != nil && p.keyID != "" && p.secret != ""
}

// Capabilities 返回当前账户的覆盖范围说明（不夸大行情级别）。
func (p *Provider) Capabilities() (bool, string, string) {
	if !p.Configured() {
		return false, "", "ALPACA_KEY_ID / ALPACA_SECRET not set"
	}
	coverage := "IEX (single exchange, free tier)"
	note := "free tier: real-time IEX only; historical bars limited to the most recent 15 minutes"
	if p.feed == "sip" {
		coverage = "SIP (all US exchanges, paid subscription)"
		note = "sip feed requires an active paid subscription"
	}
	return true, coverage, note
}

func (p *Provider) markAttempt(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastAttempt = p.now().UnixNano() / int64(time.Millisecond)
	if err == nil {
		p.lastSuccess = p.lastAttempt
		p.lastError = ""
		return
	}
	p.lastError = err.Error()
}

// Status 返回数据源状态。
func (p *Provider) Status(ctx context.Context) marketdata.ProviderStatus {
	configured, coverage, note := p.Capabilities()
	st := marketdata.ProviderStatus{
		Provider:   "alpaca",
		Configured: configured,
		Coverage:   coverage,
		Note:       note,
	}
	p.mu.Lock()
	st.LastAttempt = p.lastAttempt
	st.LastSuccess = p.lastSuccess
	st.LastError = p.lastError
	p.mu.Unlock()
	st.Available = configured && st.LastError == ""
	return st
}

type alpacaTrade struct {
	P float64 `json:"p"`
	T string  `json:"t"`
}

type alpacaBar struct {
	O  float64 `json:"o"`
	H  float64 `json:"h"`
	L  float64 `json:"l"`
	C  float64 `json:"c"`
	V  float64 `json:"v"`
	T  string  `json:"t"`
}

type alpacaSnapshot struct {
	LatestTrade   *alpacaTrade `json:"latestTrade"`
	PrevDailyBar  *alpacaBar   `json:"prevDailyBar"`
	DailyBar      *alpacaBar   `json:"dailyBar"`
	MinuteBar     *alpacaBar   `json:"minuteBar"`
	LatestQuote   *alpacaTrade `json:"latestQuote"`
}

// Quotes 批量获取个股最新行情；指数与未知标的返回明确的不可用原因。
func (p *Provider) Quotes(ctx context.Context, symbols []string) (map[string]marketdata.Quote, error) {
	out := make(map[string]marketdata.Quote, len(symbols))
	if !p.Configured() {
		for _, s := range symbols {
			out[s] = marketdata.Quote{
				Symbol:            s,
				MarketType:        string(marketdata.MarketTypeStocks),
				QuoteCcy:          "USD",
				Configured:        false,
				Stale:             true,
				UnavailableReason: "stock data provider not configured",
			}
		}
		return out, ErrNotConfigured
	}

	equities := make([]string, 0, len(symbols))
	for _, s := range symbols {
		if indexSymbols[strings.ToUpper(s)] {
			out[s] = marketdata.Quote{
				Symbol:            s,
				MarketType:        string(marketdata.MarketTypeIndex),
				QuoteCcy:          "USD",
				Configured:        true,
				Stale:             true,
				UnavailableReason: ErrIndexNotLicensed.Error(),
				Source:            "",
			}
			continue
		}
		equities = append(equities, strings.ToUpper(s))
	}

	if len(equities) == 0 {
		return out, nil
	}

	snapshots, err := p.snapshots(ctx, equities)
	if err != nil {
		p.markAttempt(err)
		for _, s := range equities {
			out[s] = marketdata.Quote{
				Symbol:            s,
				MarketType:        string(marketdata.MarketTypeStocks),
				QuoteCcy:          "USD",
				Configured:        true,
				Stale:             true,
				Coverage:          p.coverage(),
				UnavailableReason: "stock data provider request failed",
				Error:             err.Error(),
			}
		}
		return out, err
	}
	p.markAttempt(nil)

	now := p.now()
	for _, s := range equities {
		snap, ok := snapshots[s]
		if !ok || snap.LatestTrade == nil {
			out[s] = marketdata.Quote{
				Symbol:            s,
				MarketType:        string(marketdata.MarketTypeStocks),
				QuoteCcy:          "USD",
				Configured:        true,
				Stale:             true,
				Coverage:          p.coverage(),
				UnavailableReason: "no trade returned for this symbol",
			}
			continue
		}
		price := formatFloat(snap.LatestTrade.P)
		change := ""
		if snap.PrevDailyBar != nil && snap.PrevDailyBar.C > 0 {
			change = changePct(snap.LatestTrade.P, snap.PrevDailyBar.C)
		}
		updated := parseAlpacaTime(snap.LatestTrade.T)
		delay := 0
		if updated > 0 {
			age := now.UnixNano()/int64(time.Millisecond) - updated
			if age > 0 {
				delay = int(age / 1000)
			}
		}
		volume := ""
		if snap.DailyBar != nil {
			volume = formatFloat(snap.DailyBar.V)
		}
		out[s] = marketdata.Quote{
			Symbol:       s,
			MarketType:   string(marketdata.MarketTypeStocks),
			Name:         "",
			Price:        price,
			Change24hPct: change,
			Volume24h:    volume,
			QuoteCcy:     "USD",
			Source:       "alpaca",
			UpdatedAt:    updated,
			DelaySeconds: delay,
			Stale:        false,
			Configured:   true,
			Coverage:     p.coverage(),
			MarketStatus: marketStatus(now),
		}
	}
	return out, nil
}

func (p *Provider) coverage() string {
	configured, coverage, _ := p.Capabilities()
	if !configured {
		return ""
	}
	return coverage
}

func (p *Provider) snapshots(ctx context.Context, symbols []string) (map[string]alpacaSnapshot, error) {
	sort.Strings(symbols)
	endpoint := fmt.Sprintf("%s/v2/stocks/snapshots?symbols=%s&feed=%s",
		p.baseURL, url.QueryEscape(strings.Join(symbols, ",")), url.QueryEscape(p.feed))
	var payload map[string]alpacaSnapshot
	if err := p.getJSON(ctx, endpoint, &payload); err != nil {
		return nil, err
	}
	return payload, nil
}

func (p *Provider) getJSON(ctx context.Context, endpoint string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("APCA-API-KEY-ID", p.keyID)
	req.Header.Set("APCA-API-SECRET-KEY", p.secret)

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("alpaca rejected credentials or subscription (status %d)", resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("alpaca http status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	return nil
}

var alpacaTimeframes = map[string]string{
	"1m":  "1Min",
	"5m":  "5Min",
	"15m": "15Min",
	"30m": "30Min",
	"1h":  "1Hour",
	"1d":  "1Day",
}

type alpacaBarsPayload struct {
	Bars []alpacaBar `json:"bars"`
	Next *string     `json:"next_page_token"`
}

// Candles 获取个股历史 K 线。免费档只有最近 15 分钟的历史，超出时由上游返回
// 明确错误，本方法原样上报，绝不用最新价拼造 K 线。
func (p *Provider) Candles(ctx context.Context, symbol, interval string, limit int) ([]marketdata.Candle, int, error) {
	if indexSymbols[strings.ToUpper(symbol)] {
		return nil, 0, ErrIndexNotLicensed
	}
	if !p.Configured() {
		return nil, 0, ErrNotConfigured
	}
	timeframe, ok := alpacaTimeframes[strings.ToLower(interval)]
	if !ok {
		return nil, 0, fmt.Errorf("interval %q is not supported by alpaca provider", interval)
	}
	if limit <= 0 {
		limit = 200
	}
	endpoint := fmt.Sprintf("%s/v2/stocks/%s/bars?timeframe=%s&limit=%d&adjustment=raw&feed=%s",
		p.baseURL, url.PathEscape(strings.ToUpper(symbol)), url.QueryEscape(timeframe), limit, url.QueryEscape(p.feed))

	var payload alpacaBarsPayload
	if err := p.getJSON(ctx, endpoint, &payload); err != nil {
		p.markAttempt(err)
		return nil, 0, err
	}
	p.markAttempt(nil)

	rows := make([]marketdata.Candle, 0, len(payload.Bars))
	for _, bar := range payload.Bars {
		ts := parseAlpacaTime(bar.T)
		if ts <= 0 {
			continue
		}
		rows = append(rows, marketdata.Candle{
			T: ts,
			O: formatFloat(bar.O),
			H: formatFloat(bar.H),
			L: formatFloat(bar.L),
			C: formatFloat(bar.C),
			V: formatFloat(bar.V),
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].T < rows[j].T })
	if len(rows) == 0 {
		return nil, 0, errors.New("no bars returned (free tier limits history to the most recent 15 minutes)")
	}
	delay := 0
	now := p.now().UnixNano() / int64(time.Millisecond)
	if rows[len(rows)-1].T > 0 && now > rows[len(rows)-1].T {
		delay = int((now - rows[len(rows)-1].T) / 1000)
	}
	return rows, delay, nil
}

// formatFloat 把供应商返回的浮点价格格式化为十进制字符串（仅用于展示输出，
// 不参与任何金额计算）。使用固定 6 位精度后去尾零，避免 0.1+0.2 类误差外泄。
func formatFloat(v float64) string {
	if v == 0 {
		return "0"
	}
	f := new(big.Float).SetPrec(200).SetFloat64(v)
	s := f.Text('f', 6)
	s = strings.TrimRight(s, "0")
	s = strings.TrimRight(s, ".")
	if s == "" || s == "-" {
		return "0"
	}
	return s
}

// changePct 计算 (last-prev)/prev*100，保留 2 位小数。
func changePct(last, prev float64) string {
	if prev <= 0 {
		return ""
	}
	pct := (last - prev) / prev * 100
	return new(big.Float).SetPrec(200).SetFloat64(pct).Text('f', 2)
}

func parseAlpacaTime(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999Z07:00"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UnixNano() / int64(time.Millisecond)
		}
	}
	return 0
}

// marketStatus 依据美东时间判断美股交易时段（不含节假日日历）。
func marketStatus(now time.Time) string {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return "unknown"
	}
	et := now.In(loc)
	if et.Weekday() == time.Saturday || et.Weekday() == time.Sunday {
		return "closed"
	}
	minutes := et.Hour()*60 + et.Minute()
	switch {
	case minutes >= 4*60 && minutes < 9*60+30:
		return "pre"
	case minutes >= 9*60+30 && minutes < 16*60:
		return "open"
	case minutes >= 16*60 && minutes < 20*60:
		return "post"
	default:
		return "closed"
	}
}
