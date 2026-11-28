package marketdata

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrUpstreamUnavailable 表示上游行情服务不可达或返回不可用状态。
var ErrUpstreamUnavailable = errors.New("market data upstream unavailable")

const (
	// DefaultCryptoBaseURL 本地 Python 行情服务默认地址（与 Go Price Service 共用同一进程）。
	DefaultCryptoBaseURL = "http://127.0.0.1:8091"
	// DefaultUpstreamTimeout 必须覆盖 Python 侧完整降级预算：
	// /v1/quotes 会依次尝试 Binance → OKX → Bybit，每次请求各自的 5s 超时。
	// 若这里只给 5s，Binance 超时后 OKX 的降级结果永远赶不上，行情会被误判为
	// unavailable；12s 可容纳「前两家失败、第三家成功」的最坏情况。
	DefaultUpstreamTimeout = 12 * time.Second
)

// cryptoClient 访问 Python 行情服务的只读接口（/v1/quotes、/v1/candles、/v1/status）。
type cryptoClient struct {
	baseURL string
	http    *http.Client
}

type pythonQuoteItem struct {
	Symbol       string `json:"symbol"`
	Price        string `json:"price"`
	Change24hPct string `json:"change_24h_pct"`
	Volume24h    string `json:"volume_24h"`
	QuoteCcy     string `json:"quote_ccy"`
	Source       string `json:"source"`
	UpdatedAt    int64  `json:"updated_at"`
	DelaySeconds int    `json:"delay_seconds"`
	Stale        bool   `json:"stale"`
	Error        string `json:"error"`
}

type pythonQuotesPayload struct {
	Symbols     []string          `json:"symbols"`
	UpdatedAt   int64             `json:"updated_at"`
	Stale       bool              `json:"stale"`
	Unavailable bool              `json:"unavailable"`
	Items       []pythonQuoteItem `json:"items"`
	ProvidersOK []string          `json:"providers_ok"`
	Errors      map[string]string `json:"provider_errors"`
	Error       string            `json:"error"`
}

type pythonCandle struct {
	T int64  `json:"t"`
	O string `json:"o"`
	H string `json:"h"`
	L string `json:"l"`
	C string `json:"c"`
	V string `json:"v"`
}

type pythonCandlesPayload struct {
	Symbol      string            `json:"symbol"`
	Interval    string            `json:"interval"`
	Source      string            `json:"source"`
	Candles     []pythonCandle    `json:"candles"`
	Stale       bool              `json:"stale"`
	UpdatedAt   int64             `json:"updated_at"`
	Errors      map[string]string `json:"provider_errors"`
	Error       string            `json:"error"`
}

type pythonStatusPayload struct {
	Status    string         `json:"status"`
	Providers map[string]any `json:"providers"`
}

// NewCryptoClient 构造 Crypto 行情客户端；baseURL 为空时使用本地默认地址。
func NewCryptoClient(baseURL string, timeout time.Duration) *cryptoClient {
	if strings.TrimSpace(baseURL) == "" {
		baseURL = DefaultCryptoBaseURL
	}
	if timeout <= 0 {
		timeout = DefaultUpstreamTimeout
	}
	return &cryptoClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		http:    &http.Client{Timeout: timeout},
	}
}

func (c *cryptoClient) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return fmt.Errorf("%w: build request: %v", ErrUpstreamUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUpstreamUnavailable, err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: http status %d", ErrUpstreamUnavailable, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%w: decode json: %v", ErrUpstreamUnavailable, err)
	}
	return nil
}

func (c *cryptoClient) quotes(ctx context.Context, symbols []string) (*pythonQuotesPayload, error) {
	path := "/v1/quotes"
	if len(symbols) > 0 {
		path += "?symbols=" + strings.Join(symbols, ",")
	}
	var payload pythonQuotesPayload
	if err := c.getJSON(ctx, path, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func (c *cryptoClient) candles(ctx context.Context, symbol, interval string, limit int) (*pythonCandlesPayload, error) {
	path := fmt.Sprintf("/v1/candles?symbol=%s&interval=%s&limit=%d", symbol, interval, limit)
	var payload pythonCandlesPayload
	if err := c.getJSON(ctx, path, &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

func (c *cryptoClient) status(ctx context.Context) (*pythonStatusPayload, error) {
	var payload pythonStatusPayload
	if err := c.getJSON(ctx, "/v1/status", &payload); err != nil {
		return nil, err
	}
	return &payload, nil
}

// parseLimit 把 ?limit= 参数规整到合理范围（默认 200，上限 1000）。
func parseLimit(raw string) int {
	const defaultLimit = 200
	const maxLimit = 1000
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return defaultLimit
	}
	if n > maxLimit {
		return maxLimit
	}
	return n
}
