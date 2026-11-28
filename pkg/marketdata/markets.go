package marketdata

import (
	"strings"
)

// Market 固定行情标的注册表。BTC-PERP 是唯一可交易市场，其余全部只读。
type Market struct {
	Symbol     string
	Name       string
	Type       MarketType
	Tradable   bool
	DataSymbol string // 上游数据源使用的标的代码（Python 服务用 BTC 而非 BTC-PERP）
}

var cryptoMarkets = []Market{
	{Symbol: "BTC-PERP", Name: "Bitcoin Perpetual", Type: MarketTypeCrypto, Tradable: true, DataSymbol: "BTC"},
	{Symbol: "ETH", Name: "Ethereum", Type: MarketTypeCrypto, DataSymbol: "ETH"},
	{Symbol: "SOL", Name: "Solana", Type: MarketTypeCrypto, DataSymbol: "SOL"},
	{Symbol: "BNB", Name: "BNB", Type: MarketTypeCrypto, DataSymbol: "BNB"},
	{Symbol: "XRP", Name: "XRP", Type: MarketTypeCrypto, DataSymbol: "XRP"},
	{Symbol: "DOGE", Name: "Dogecoin", Type: MarketTypeCrypto, DataSymbol: "DOGE"},
	{Symbol: "ADA", Name: "Cardano", Type: MarketTypeCrypto, DataSymbol: "ADA"},
	{Symbol: "AVAX", Name: "Avalanche", Type: MarketTypeCrypto, DataSymbol: "AVAX"},
	{Symbol: "LINK", Name: "Chainlink", Type: MarketTypeCrypto, DataSymbol: "LINK"},
}

var stockMarkets = []Market{
	{Symbol: "NASDAQ", Name: "NASDAQ Composite", Type: MarketTypeIndex, DataSymbol: "NASDAQ"},
	{Symbol: "NDX", Name: "NASDAQ-100", Type: MarketTypeIndex, DataSymbol: "NDX"},
	{Symbol: "AAPL", Name: "Apple", Type: MarketTypeStocks, DataSymbol: "AAPL"},
	{Symbol: "NVDA", Name: "NVIDIA", Type: MarketTypeStocks, DataSymbol: "NVDA"},
	{Symbol: "ORCL", Name: "Oracle", Type: MarketTypeStocks, DataSymbol: "ORCL"},
	{Symbol: "AMZN", Name: "Amazon", Type: MarketTypeStocks, DataSymbol: "AMZN"},
	{Symbol: "TSLA", Name: "Tesla", Type: MarketTypeStocks, DataSymbol: "TSLA"},
}

// AllMarkets 全部固定标的（9 Crypto + 7 Stocks/Index）。
func AllMarkets() []Market {
	out := make([]Market, 0, len(cryptoMarkets)+len(stockMarkets))
	out = append(out, cryptoMarkets...)
	out = append(out, stockMarkets...)
	return out
}

// MarketsByType 返回指定分组的标的；"all" 返回全部。
func MarketsByType(t string) ([]Market, bool) {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "", "all":
		return AllMarkets(), true
	case string(MarketTypeCrypto):
		return append([]Market(nil), cryptoMarkets...), true
	case string(MarketTypeStocks):
		out := make([]Market, 0, len(stockMarkets))
		for _, m := range stockMarkets {
			if m.Type == MarketTypeStocks {
				out = append(out, m)
			}
		}
		return out, true
	case string(MarketTypeIndex):
		out := make([]Market, 0, 2)
		for _, m := range stockMarkets {
			if m.Type == MarketTypeIndex {
				out = append(out, m)
			}
		}
		return out, true
	default:
		return nil, false
	}
}

// LookupMarket 按前端传入的 symbol 查表，大小写不敏感，接受 "BTC" 与 "BTC-PERP"。
func LookupMarket(raw string) (Market, bool) {
	key := strings.ToUpper(strings.TrimSpace(raw))
	if key == "" {
		return Market{}, false
	}
	if key == "BTC" {
		key = "BTC-PERP"
	}
	for _, m := range cryptoMarkets {
		if m.Symbol == key {
			return m, true
		}
	}
	for _, m := range stockMarkets {
		if m.Symbol == key {
			return m, true
		}
	}
	return Market{}, false
}

// ValidInterval 允许的 K 线周期。
func ValidInterval(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1m", "5m", "15m", "30m", "1h", "4h", "1d":
		return strings.ToLower(strings.TrimSpace(raw)), true
	default:
		return "", false
	}
}
