package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/chantrumps/felix-perp-api/pkg/marketdata"
)

// MarketDataProvider 是只读行情入口的依赖契约。
// 具体实现见 pkg/marketdata.Service；测试可注入替身。
type MarketDataProvider interface {
	List(ctx context.Context, marketType string) (*marketdata.MarketList, error)
	Ticker(ctx context.Context, symbol string) (*marketdata.Quote, error)
	Candles(ctx context.Context, symbol, interval string, limit int) (*marketdata.Candles, error)
	Status(ctx context.Context) *marketdata.Status
}

var _ MarketDataProvider = (*marketdata.Service)(nil)

// SetMarketData 注入只读行情服务。未注入时相关接口返回 503。
func (s *Server) SetMarketData(m MarketDataProvider) { s.market = m }

func (s *Server) writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// handleMarkets 行情列表：/api/markets?type=crypto|stocks|index|all
func (s *Server) handleMarkets(w http.ResponseWriter, r *http.Request) {
	if s.market == nil {
		http.Error(w, "market data service not configured", http.StatusServiceUnavailable)
		return
	}
	marketType := strings.TrimSpace(r.URL.Query().Get("type"))
	list, err := s.market.List(r.Context(), marketType)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.writeJSON(w, http.StatusOK, list)
}

// handleMarketTicker 单标的行情：/api/markets/{symbol}/ticker
func (s *Server) handleMarketTicker(w http.ResponseWriter, r *http.Request) {
	if s.market == nil {
		http.Error(w, "market data service not configured", http.StatusServiceUnavailable)
		return
	}
	symbol := strings.TrimSpace(r.PathValue("symbol"))
	quote, err := s.market.Ticker(r.Context(), symbol)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.writeJSON(w, http.StatusOK, quote)
}

// handleMarketCandles K 线：/api/markets/{symbol}/candles?interval=1h&limit=200
func (s *Server) handleMarketCandles(w http.ResponseWriter, r *http.Request) {
	symbol := strings.TrimSpace(r.PathValue("symbol"))
	query := r.URL.Query()
	interval := strings.TrimSpace(query.Get("interval"))
	if interval == "" {
		interval = "1h"
	}
	limit := 0
	if raw := strings.TrimSpace(query.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	if limit <= 0 {
		limit = 200
	}

	if s.market == nil {
		http.Error(w, "market data service not configured", http.StatusServiceUnavailable)
		return
	}
	candles, err := s.market.Candles(r.Context(), symbol, interval, limit)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.writeJSON(w, http.StatusOK, candles)
}

// handleMarketStatus 数据源状态：/api/markets/status
func (s *Server) handleMarketStatus(w http.ResponseWriter, r *http.Request) {
	if s.market == nil {
		http.Error(w, "market data service not configured", http.StatusServiceUnavailable)
		return
	}
	s.writeJSON(w, http.StatusOK, s.market.Status(r.Context()))
}

// ReadOnlyCORSMiddleware 只为只读行情 GET 接口添加 CORS 头，且只允许配置过的
// 明确来源（不使用通配符），避免把下单/撤单等写接口暴露给任意站点。
func ReadOnlyCORSMiddleware(allowedOrigins []string) func(http.Handler) http.Handler {
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, origin := range allowedOrigins {
		origin = strings.TrimSpace(origin)
		if origin == "" {
			continue
		}
		allowed[origin] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isReadOnlyMarketPath(r.URL.Path) && len(allowed) > 0 {
				origin := strings.TrimSpace(r.Header.Get("Origin"))
				if allowed[origin] {
					w.Header().Set("Access-Control-Allow-Origin", origin)
					w.Header().Set("Vary", "Origin")
					w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
					w.Header().Set("Access-Control-Allow-Headers", "Accept, Content-Type")
					if r.Method == http.MethodOptions {
						w.WriteHeader(http.StatusNoContent)
						return
					}
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}

func isReadOnlyMarketPath(path string) bool {
	if !strings.HasPrefix(path, "/api/markets") {
		return false
	}
	// 只读行情路径不需要鉴权；任何写操作都不在此前缀下。
	return true
}
