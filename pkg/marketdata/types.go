// Package marketdata 只读行情出口：Crypto 走本地 Python 行情服务，Stocks 走
// 独立 Provider。本包与交易链路（订单/撮合/保证金/资金费/强平/Mark Price）
// 完全解耦，不引用任何交易模块，也不会向链上写入任何价格。
package marketdata

// MarketType 行情分组，与前端 markets.ts 的 group 语义一致。
type MarketType string

const (
	MarketTypeCrypto MarketType = "crypto"
	MarketTypeStocks MarketType = "stocks"
	MarketTypeIndex  MarketType = "index"
)

// Quote 单个标的的展示用行情。价格字段一律为十进制字符串，禁止 float64 参与金额计算。
type Quote struct {
	Symbol       string `json:"symbol"`
	MarketType   string `json:"market_type"`
	Tradable     bool   `json:"tradable"`
	Name         string `json:"name,omitempty"`
	Price        string `json:"price"`
	Change24hPct string `json:"change_24h_pct"`
	Volume24h    string `json:"volume_24h"`
	QuoteCcy     string `json:"quote_ccy"`
	Source       string `json:"source"`
	UpdatedAt    int64  `json:"updated_at"`
	DelaySeconds int    `json:"delay_seconds"`
	Stale        bool   `json:"stale"`
	// Configured=false 表示该标的所属数据源尚未配置（例如未设置 Alpaca Key）。
	Configured bool `json:"configured"`
	// Coverage 描述供应商覆盖范围（如 IEX / SIP），不夸大行情级别。
	Coverage string `json:"coverage,omitempty"`
	// MarketStatus 仅股票使用：pre / open / post / closed。
	MarketStatus string `json:"market_status,omitempty"`
	// UnavailableReason 解释为什么没有价格（未授权 / 未配置 / 上游失败）。
	UnavailableReason string `json:"unavailable_reason,omitempty"`
	Error             string `json:"error,omitempty"`
}

// MarketList 行情列表响应。
type MarketList struct {
	Type        string  `json:"type"`
	UpdatedAt   int64   `json:"updated_at"`
	Count       int     `json:"count"`
	Stale       bool    `json:"stale"`
	Unavailable bool    `json:"unavailable"`
	Items       []Quote `json:"items"`
	Error       string  `json:"error,omitempty"`
}

// Candle 单根 K 线；T 为开盘时间（epoch 毫秒）。
type Candle struct {
	T int64  `json:"t"`
	O string `json:"o"`
	H string `json:"h"`
	L string `json:"l"`
	C string `json:"c"`
	V string `json:"v"`
}

// Candles K 线响应。
type Candles struct {
	Symbol       string   `json:"symbol"`
	MarketType   string   `json:"market_type"`
	Interval     string   `json:"interval"`
	Source       string   `json:"source"`
	DelaySeconds int      `json:"delay_seconds"`
	UpdatedAt    int64    `json:"updated_at"`
	Stale        bool     `json:"stale"`
	Candles      []Candle `json:"candles"`
	Error        string   `json:"error,omitempty"`
}

// ProviderStatus 单个上游数据源的状态。
type ProviderStatus struct {
	Provider     string `json:"provider"`
	Configured   bool   `json:"configured"`
	Coverage     string `json:"coverage,omitempty"`
	Available    bool   `json:"available"`
	LastSuccess  int64  `json:"last_success_ms,omitempty"`
	LastAttempt  int64  `json:"last_attempt_ms,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	DelaySeconds int    `json:"delay_seconds,omitempty"`
	Note         string `json:"note,omitempty"`
}

// Status 数据源总览。
type Status struct {
	GeneratedAt int64            `json:"generated_at"`
	Crypto      ProviderStatus   `json:"crypto"`
	Stocks      ProviderStatus   `json:"stocks"`
	Indices     ProviderStatus   `json:"indices"`
	Sources     []ProviderStatus `json:"sources"`
}
