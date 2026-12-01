// Package stocks 提供股票/指数只读行情来源（Alpaca）。
//
// 当 Alpaca 未配置时，Yahoo Finance 作为无密钥回退数据源（个股报价与历史 K 线）；
// 指数（NASDAQ / NDX）仍保持“不可授权”，不以任何替代品代理。
package stocks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/marketdata"
)

const (
	defaultYahooBase = "https://query1.finance.yahoo.com"
)

// yahooProvider 无密钥的美股个股行情来源（Yahoo Finance 官网公开图表接口）。
type yahooProvider struct {
	client  *http.Client
	baseURL string
	now     func() time.Time

	mu          sync.Mutex
	lastAttempt int64
	lastSuccess int64
	lastError   string
}

func newYahooProvider() *yahooProvider {
	return &yahooProvider{
		client:  &http.Client{Timeout: 8 * time.Second},
		baseURL: defaultYahooBase,
		now:     time.Now,
	}
}

func (p *yahooProvider) Configured() bool { return true }

func (p *yahooProvider) Capabilities() (bool, string, string) {
	return true, "Yahoo Finance (no API key)", "individual US equities; indices require a Nasdaq license"
}

func (p *yahooProvider) Status(ctx context.Context) marketdata.ProviderStatus {
	configured, coverage, note := p.Capabilities()
	st := marketdata.ProviderStatus{
		Provider:   "yahoo",
		Configured: configured,
		Coverage:   coverage,
		Note:       note,
		Available:  true,
	}
	p.mu.Lock()
	st.LastAttempt = p.lastAttempt
	st.LastSuccess = p.lastSuccess
	st.LastError = p.lastError
	p.mu.Unlock()
	return st
}

func (p *yahooProvider) markAttempt(err error) {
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

// ---------- 图表/报价 JSON 结构 ----------

type yahooChartResponse struct {
	Chart yahooChart `json:"chart"`
}

type yahooChart struct {
	Result []yahooResult `json:"result"`
	Error  *yahooError   `json:"error"`
}

type yahooError struct {
	Code        string `json:"code"`
	Description string `json:"description"`
}

type yahooResult struct {
	Meta       yahooMeta       `json:"meta"`
	Timestamp  []int64         `json:"timestamp"`
	Indicators yahooIndicators `json:"indicators"`
}

type yahooMeta struct {
	Currency                   string  `json:"currency"`
	Symbol                     string  `json:"symbol"`
	ExchangeName               string  `json:"exchangeName"`
	FullExchangeName           string  `json:"fullExchangeName"`
	InstrumentType             string  `json:"instrumentType"`
	RegularMarketPrice         float64 `json:"regularMarketPrice"`
	RegularMarketChangePercent float64 `json:"regularMarketChangePercent"`
	RegularMarketVolume        float64 `json:"regularMarketVolume"`
	ChartPreviousClose         float64 `json:"chartPreviousClose"`
	PreviousClose              float64 `json:"previousClose"`
	RegularMarketTime          int64   `json:"regularMarketTime"`
}

type yahooIndicators struct {
	Quote    []yahooQuote    `json:"quote"`
	AdjClose []yahooAdjClose `json:"adjclose"`
}

type yahooQuote struct {
	Open   []*float64 `json:"open"`
	High   []*float64 `json:"high"`
	Low    []*float64 `json:"low"`
	Close  []*float64 `json:"close"`
	Volume []*float64 `json:"volume"`
}

type yahooAdjClose struct {
	Adjclose []*float64 `json:"adjclose"`
}

// ---------- 报价 ----------

func (p *yahooProvider) Quotes(ctx context.Context, symbols []string) (map[string]marketdata.Quote, error) {
	out := make(map[string]marketdata.Quote, len(symbols))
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

	for _, s := range equities {
		q, err := p.quote(ctx, s)
		if err != nil {
			p.markAttempt(err)
			out[s] = marketdata.Quote{
				Symbol:            s,
				MarketType:        string(marketdata.MarketTypeStocks),
				QuoteCcy:          "USD",
				Configured:        true,
				Stale:             true,
				UnavailableReason: "stock data provider request failed",
				Error:             err.Error(),
			}
			continue
		}
		out[s] = q
	}
	p.markAttempt(nil)
	return out, nil
}

func (p *yahooProvider) quote(ctx context.Context, symbol string) (marketdata.Quote, error) {
	path := "/v8/finance/chart/" + url.PathEscape(symbol)
	var resp yahooChartResponse
	if err := p.getJSON(ctx, path, "interval=1d&range=1d", &resp); err != nil {
		return marketdata.Quote{}, err
	}
	if len(resp.Chart.Result) == 0 {
		if resp.Chart.Error != nil {
			return marketdata.Quote{}, fmt.Errorf("yahoo: %s: %s", resp.Chart.Error.Code, resp.Chart.Error.Description)
		}
		return marketdata.Quote{}, fmt.Errorf("yahoo: no quote returned for %s", symbol)
	}
	m := resp.Chart.Result[0].Meta

	price := formatFloat(m.RegularMarketPrice)
	change := ""
	if v := m.RegularMarketChangePercent; v != 0 {
		change = new(big.Float).SetPrec(200).SetFloat64(v).Text('f', 2)
	} else if m.ChartPreviousClose > 0 {
		change = changePct(m.RegularMarketPrice, m.ChartPreviousClose)
	}
	volume := formatFloat(m.RegularMarketVolume)
	updated := m.RegularMarketTime * 1000 // epoch seconds -> ms
	delay := 0
	now := p.now().UnixNano() / int64(time.Millisecond)
	if updated > 0 && now > updated {
		delay = int((now - updated) / 1000)
	}
	return marketdata.Quote{
		Symbol:       symbol,
		MarketType:   string(marketdata.MarketTypeStocks),
		Name:         m.FullExchangeName,
		Price:        price,
		Change24hPct: change,
		Volume24h:    volume,
		QuoteCcy:     m.Currency,
		Source:       "yahoo",
		UpdatedAt:    updated,
		DelaySeconds: delay,
		Stale:        false,
		Configured:   true,
		Coverage:     "Yahoo Finance",
		MarketStatus: marketStatus(p.now()),
	}, nil
}

// ---------- 历史 K 线 ----------

var yahooIntervals = map[string]string{
	"1m":  "1m",
	"5m":  "5m",
	"15m": "15m",
	"1h":  "1h",
	"1d":  "1d",
}

// yahooRange 按周期选一个能覆盖足够历史的区间，随后按 limit 截断。
func yahooRange(interval string) string {
	switch interval {
	case "1m":
		return "7d"
	case "5m", "15m":
		return "60d"
	case "1h":
		return "730d"
	default: // "1d" 及未知
		return "10y"
	}
}

func (p *yahooProvider) Candles(ctx context.Context, symbol, interval string, limit int) ([]marketdata.Candle, int, error) {
	if indexSymbols[strings.ToUpper(symbol)] {
		return nil, 0, ErrIndexNotLicensed
	}
	timeframe, ok := yahooIntervals[strings.ToLower(interval)]
	if !ok {
		return nil, 0, fmt.Errorf("interval %q is not supported by yahoo provider", interval)
	}
	if limit <= 0 {
		limit = 200
	}
	rawQuery := "interval=" + url.QueryEscape(timeframe) + "&range=" + url.QueryEscape(yahooRange(interval))
	path := "/v8/finance/chart/" + url.PathEscape(symbol)

	var resp yahooChartResponse
	if err := p.getJSON(ctx, path, rawQuery, &resp); err != nil {
		p.markAttempt(err)
		return nil, 0, err
	}
	if len(resp.Chart.Result) == 0 {
		p.markAttempt(errors.New("no result"))
		return nil, 0, errors.New("no bars returned")
	}
	r := resp.Chart.Result[0]
	q := r.Indicators.Quote[0]
	ts := r.Timestamp

	rows := make([]marketdata.Candle, 0, len(ts))
	for i := 0; i < len(ts); i++ {
		if ts[i] <= 0 || q.Close[i] == nil {
			continue
		}
		if q.Open[i] == nil || q.High[i] == nil || q.Low[i] == nil || q.Close[i] == nil || q.Volume[i] == nil {
			continue
		}
		tsMs := ts[i] * 1000
		rows = append(rows, marketdata.Candle{
			T: tsMs,
			O: formatFloat(*q.Open[i]),
			H: formatFloat(*q.High[i]),
			L: formatFloat(*q.Low[i]),
			C: formatFloat(*q.Close[i]),
			V: formatFloat(*q.Volume[i]),
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].T < rows[j].T })

	if len(rows) > limit {
		rows = rows[len(rows)-limit:]
	}
	if len(rows) == 0 {
		p.markAttempt(errors.New("no bars returned"))
		return nil, 0, errors.New("no bars returned")
	}
	p.markAttempt(nil)

	delay := 0
	now := p.now().UnixNano() / int64(time.Millisecond)
	if last := rows[len(rows)-1].T; last > 0 && now > last {
		delay = int((now - last) / 1000)
	}
	return rows, delay, nil
}

func (p *yahooProvider) getJSON(ctx context.Context, path, rawQuery string, out any) error {
	u, err := url.Parse(p.baseURL)
	if err != nil {
		return fmt.Errorf("invalid base url: %w", err)
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	u.RawQuery = rawQuery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "felix-perp-market-data/1.0")

	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("yahoo http status %d", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode json: %w", err)
	}
	return nil
}

// NewYahoo 返回无密钥的 Yahoo Finance 回退提供商（个股报价与历史 K 线）。
func NewYahoo() marketdata.StockProvider { return newYahooProvider() }
