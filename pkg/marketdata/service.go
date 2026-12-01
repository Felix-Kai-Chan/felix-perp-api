package marketdata

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// StockProvider 股票/指数行情来源（Stage 3D 的 Alpaca 适配器实现该接口）。
type StockProvider interface {
	// Quotes 返回 symbol -> Quote（已填充 source/coverage/delay/market_status）。
	Quotes(ctx context.Context, symbols []string) (map[string]Quote, error)
	// Candles 返回真实历史 K 线；不可用时返回错误，绝不返回伪造数据。
	Candles(ctx context.Context, symbol, interval string, limit int) ([]Candle, int, error)
	Status(ctx context.Context) ProviderStatus
	// Capabilities 说明当前账户的覆盖范围与限制，用于 /api/markets/status。
	Capabilities() (configured bool, coverage string, note string)
}

// Config 行情服务配置。
type Config struct {
	CryptoBaseURL   string
	UpstreamTimeout time.Duration
	QuoteTTL        time.Duration
	CandleTTL       time.Duration
}

const (
	DefaultQuoteTTL  = 3 * time.Second
	DefaultCandleTTL = 1 * time.Second
)

// Service 只读行情服务。它与交易链路没有任何共享状态：
// 不读写 MarkPriceOracle、不读写保证金、不写数据库。
type Service struct {
	cfg    Config
	crypto *cryptoClient
	stocks StockProvider
	cache  *cache
	now    func() time.Time
}

// New 构造行情服务；未注入 StockProvider 时 stocks/index 返回未配置状态。
func New(cfg Config) *Service {
	if cfg.QuoteTTL <= 0 {
		cfg.QuoteTTL = DefaultQuoteTTL
	}
	if cfg.CandleTTL <= 0 {
		cfg.CandleTTL = DefaultCandleTTL
	}
	return &Service{
		cfg:    cfg,
		crypto: NewCryptoClient(cfg.CryptoBaseURL, cfg.UpstreamTimeout),
		cache:  newCache(),
		now:    time.Now,
	}
}

// SetStocksProvider 注入股票行情来源（可重复调用，用于测试或运行时配置）。
func (s *Service) SetStocksProvider(p StockProvider) { s.stocks = p }

// StocksProvider 返回当前注入的股票来源（可能为 nil）。
func (s *Service) StocksProvider() StockProvider { return s.stocks }

func nowMillis(t time.Time) int64 { return t.UnixNano() / int64(time.Millisecond) }

// List 返回指定分组的行情列表。上游不可用时仍返回 200，
// 但每个标的的价格为空、stale=true，并给出不可用原因。
func (s *Service) List(ctx context.Context, marketType string) (*MarketList, error) {
	markets, ok := MarketsByType(marketType)
	if !ok {
		return nil, fmt.Errorf("unsupported market type %q", marketType)
	}
	normalized := strings.ToLower(strings.TrimSpace(marketType))
	if normalized == "" {
		normalized = "all"
	}

	items := make([]Quote, 0, len(markets))
	var firstErr string

	needCrypto := false
	needStocks := false
	for _, m := range markets {
		if m.Type == MarketTypeCrypto {
			needCrypto = true
		} else {
			needStocks = true
		}
	}

	var cryptoItems map[string]Quote
	if needCrypto {
		var err error
		cryptoItems, err = s.cryptoQuotes(ctx)
		if err != nil {
			firstErr = err.Error()
		}
	}

	var stockItems map[string]Quote
	var stockErr string
	if needStocks {
		if s.stocks == nil {
			stockErr = "stock data provider not configured"
		} else {
			symbols := make([]string, 0, len(markets))
			for _, m := range markets {
				if m.Type != MarketTypeCrypto {
					symbols = append(symbols, m.Symbol)
				}
			}
			quotes, err := s.stocks.Quotes(ctx, symbols)
			if err != nil {
				stockErr = err.Error()
			}
			stockItems = quotes
		}
	}

	anyPrice := false
	for _, m := range markets {
		var q Quote
		if m.Type == MarketTypeCrypto {
			q = buildCryptoQuote(m, cryptoItems, firstErr)
		} else {
			q = buildStockQuote(m, stockItems, stockErr, s.stocks)
		}
		if q.Price != "" {
			anyPrice = true
		}
		items = append(items, q)
	}

	list := &MarketList{
		Type:        normalized,
		UpdatedAt:   nowMillis(s.now()),
		Count:       len(items),
		Items:       items,
		Stale:       !anyPrice,
		Unavailable: !anyPrice,
	}
	if !anyPrice {
		list.Error = "no market data available from any provider"
		if firstErr != "" {
			list.Error = firstErr
		} else if stockErr != "" {
			list.Error = stockErr
		}
	}
	return list, nil
}

func buildCryptoQuote(m Market, byData map[string]Quote, upstreamErr string) Quote {
	q := Quote{
		Symbol:     m.Symbol,
		MarketType: string(MarketTypeCrypto),
		Tradable:   m.Tradable,
		Name:       m.Name,
		QuoteCcy:   "USDT",
		Configured: true,
		Coverage:   "spot",
	}
	item, ok := byData[m.DataSymbol]
	if !ok || item.Price == "" {
		q.Stale = true
		q.Price = ""
		if upstreamErr != "" {
			q.UnavailableReason = "crypto market data upstream unavailable"
			q.Error = upstreamErr
		} else {
			q.UnavailableReason = "no quote returned for this symbol"
			q.Error = "no quote returned for this symbol"
		}
		return q
	}
	q.Price = item.Price
	q.Change24hPct = item.Change24hPct
	q.Volume24h = item.Volume24h
	q.Source = item.Source
	q.UpdatedAt = item.UpdatedAt
	q.DelaySeconds = item.DelaySeconds
	q.Stale = item.Stale
	if item.Stale && q.UnavailableReason == "" {
		q.UnavailableReason = item.Error
	}
	return q
}

func buildStockQuote(m Market, bySymbol map[string]Quote, providerErr string, provider StockProvider) Quote {
	q := Quote{
		Symbol:     m.Symbol,
		MarketType: string(m.Type),
		Tradable:   false,
		Name:       m.Name,
		QuoteCcy:   "USD",
	}
	if provider == nil {
		q.Configured = false
		q.Stale = true
		q.UnavailableReason = "stock data provider not configured"
		return q
	}
	if item, ok := bySymbol[m.Symbol]; ok {
		return item
	}
	q.Configured = true
	q.Stale = true
	if providerErr != "" {
		q.UnavailableReason = "stock data provider error"
		q.Error = providerErr
	} else {
		q.UnavailableReason = "no quote returned for this symbol"
		q.Error = "no quote returned for this symbol"
	}
	return q
}

// cryptoQuotes 读取并缓存 Python 行情服务的全部标的（key 固定，按 9 标的一次取回）。
func (s *Service) cryptoQuotes(ctx context.Context) (map[string]Quote, error) {
	const key = "crypto:quotes:all"
	value, err := s.cache.do(key, s.cfg.QuoteTTL, func() (any, error) {
		payload, err := s.crypto.quotes(ctx, nil)
		if err != nil {
			return nil, err
		}
		out := make(map[string]Quote, len(payload.Items))
		for _, item := range payload.Items {
			out[strings.ToUpper(item.Symbol)] = Quote{
				Symbol:       item.Symbol,
				MarketType:   string(MarketTypeCrypto),
				Price:        item.Price,
				Change24hPct: item.Change24hPct,
				Volume24h:    item.Volume24h,
				QuoteCcy:     item.QuoteCcy,
				Source:       item.Source,
				UpdatedAt:    item.UpdatedAt,
				DelaySeconds: item.DelaySeconds,
				Stale:        item.Stale || payload.Unavailable,
				Error:        item.Error,
				Configured:   true,
			}
		}
		if payload.Unavailable {
			return out, nil // 数据本身不可用：仍返回集合，由上层标记 stale，不伪造价格
		}
		return out, nil
	})
	if err != nil {
		return map[string]Quote{}, err
	}
	quotes, _ := value.(map[string]Quote)
	if quotes == nil {
		quotes = map[string]Quote{}
	}
	return quotes, nil
}

// Ticker 返回单个标的的最新行情。
func (s *Service) Ticker(ctx context.Context, rawSymbol string) (*Quote, error) {
	market, ok := LookupMarket(rawSymbol)
	if !ok {
		return nil, fmt.Errorf("unknown symbol %q", rawSymbol)
	}
	list, err := s.List(ctx, string(market.Type))
	if err != nil {
		return nil, err
	}
	for _, item := range list.Items {
		if item.Symbol == market.Symbol {
			out := item
			return &out, nil
		}
	}
	return nil, fmt.Errorf("symbol %q missing from market list", rawSymbol)
}

// Candles 返回单个标的的真实历史 K 线。
func (s *Service) Candles(ctx context.Context, rawSymbol, rawInterval string, limit int) (*Candles, error) {
	market, ok := LookupMarket(rawSymbol)
	if !ok {
		return nil, fmt.Errorf("unknown symbol %q", rawSymbol)
	}
	interval, ok := ValidInterval(rawInterval)
	if !ok {
		return nil, fmt.Errorf("unsupported interval %q", rawInterval)
	}
	if limit <= 0 {
		limit = 200
	}
	if limit > 1000 {
		limit = 1000
	}

	out := &Candles{
		Symbol:     market.Symbol,
		MarketType: string(market.Type),
		Interval:   interval,
		Candles:    []Candle{},
	}

	if market.Type == MarketTypeCrypto {
		key := fmt.Sprintf("crypto:candles:%s:%s:%d", market.DataSymbol, interval, limit)
		value, err := s.cache.do(key, s.cfg.CandleTTL, func() (any, error) {
			payload, err := s.crypto.candles(ctx, market.DataSymbol, interval, limit)
			if err != nil {
				return nil, err
			}
			rows := make([]Candle, 0, len(payload.Candles))
			for _, c := range payload.Candles {
				rows = append(rows, Candle{T: c.T, O: c.O, H: c.H, L: c.L, C: c.C, V: c.V})
			}
			return &Candles{
				Symbol:     market.Symbol,
				MarketType: string(MarketTypeCrypto),
				Interval:   payload.Interval,
				Source:     payload.Source,
				Stale:      payload.Stale || len(rows) == 0,
				UpdatedAt:  payload.UpdatedAt,
				Candles:    rows,
				Error:      payload.Error,
			}, nil
		})
		if err != nil {
			out.Stale = true
			out.Error = err.Error()
			return out, nil
		}
		if payload, ok := value.(*Candles); ok && payload != nil {
			return payload, nil
		}
		out.Stale = true
		out.Error = "empty candle cache entry"
		return out, nil
	}

	if s.stocks == nil {
		out.Stale = true
		out.Error = "stock data provider not configured"
		return out, nil
	}
	rows, delay, err := s.stocks.Candles(ctx, market.Symbol, interval, limit)
	if err != nil {
		out.Stale = true
		out.Error = err.Error()
		return out, nil
	}
	if len(rows) == 0 {
		out.Stale = true
		out.Error = "no candle data"
		return out, nil
	}
	out.Candles = rows
	out.Source = s.stocks.Status(ctx).Provider
	out.DelaySeconds = delay
	out.UpdatedAt = rows[len(rows)-1].T
	return out, nil
}

// Status 汇总数据源状态。
func (s *Service) Status(ctx context.Context) *Status {
	st := &Status{GeneratedAt: nowMillis(s.now())}

	crypto := ProviderStatus{Provider: "python-market-data", Configured: true, Coverage: "binance->okx->bybit spot"}
	payload, err := s.crypto.status(ctx)
	if err != nil {
		crypto.Available = false
		crypto.LastError = err.Error()
	} else {
		crypto.Available = payload.Status == "ok"
		crypto.LastError = ""
		crypto.Note = "status=" + payload.Status
	}
	st.Crypto = crypto

	if s.stocks == nil {
		st.Stocks = ProviderStatus{Provider: "alpaca", Configured: false, Available: false,
			Note: "ALPACA_KEY_ID / ALPACA_SECRET not set"}
		st.Indices = ProviderStatus{Provider: "nasdaq-index", Configured: false, Available: false,
			Note: "index data requires a Nasdaq license; not configured"}
	} else {
		st.Stocks = s.stocks.Status(ctx)
		st.Indices = ProviderStatus{Provider: "nasdaq-index", Configured: false, Available: false,
			Note: "index data requires a Nasdaq license; not configured"}
	}

	st.Sources = []ProviderStatus{st.Crypto, st.Stocks, st.Indices}
	return st
}
