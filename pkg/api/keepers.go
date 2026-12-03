package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/ethereum/go-ethereum/common"

	"github.com/chantrumps/felix-perp-api/pkg/keeper"
)

// KeeperProfitSource 只读查询链上 Keeper 清算收益。未注入时相关接口返回 503，
// 对现有 /api/* 路由没有任何影响。
type KeeperProfitSource interface {
	ProfitSummary(ctx context.Context, fromBlock, toBlock uint64, senderFilter common.Address) (*keeper.ProfitSummary, error)
	ListLiquidated(ctx context.Context, fromBlock, toBlock uint64, limit int, senderFilter, userFilter, baseFilter common.Address) ([]keeper.KeeperEvent, error)
	ProfitFundingSummary(ctx context.Context, fromBlock, toBlock uint64) (*keeper.FundingSummary, error)
	LatestBlock(ctx context.Context) (uint64, error)
}

// KeeperCacheReader 是 API 侧的读接口，命中即返回、不碰 RPC。
type KeeperCacheReader interface {
	GetSummary(ctx context.Context) ([]byte, bool)
	GetLiquidated(ctx context.Context, limit int) ([]byte, bool)
}

// SetKeeperCache 注入 Keeper 收益缓存（后台刷新、接口直读，避免请求路径碰 RPC）。
func (s *Server) SetKeeperCache(c KeeperCacheReader) { s.keeperCache = c }

// SetKeeperSource 注入 Keeper 收益只读数据源。
func (s *Server) SetKeeperSource(k KeeperProfitSource) { s.keepers = k }

// hasKeeperFilters 判断请求是否带了筛选参数（带筛选时走实时查询，不走缓存）。
func hasKeeperFilters(r *http.Request) bool {
	q := r.URL.Query()
	for _, k := range []string{"keeper", "user", "base", "to_block"} {
		if strings.TrimSpace(q.Get(k)) != "" {
			return true
		}
	}
	return false
}

func (s *Server) keeperStartBlock() uint64 {
	v := strings.TrimSpace(os.Getenv("KEEPER_START_BLOCK"))
	if v == "" {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func (s *Server) keeperMaxBlocks() uint64 {
	v := strings.TrimSpace(os.Getenv("KEEPER_MAX_BLOCKS"))
	if v == "" {
		return keeper.DefaultMaxBlocks
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || n == 0 {
		return keeper.DefaultMaxBlocks
	}
	return n
}

// keeperRange 计算本次扫描的 (from,to)。to 可选覆盖（?to_block）。
func (s *Server) keeperRange(r *http.Request) (uint64, uint64, bool, string) {
	if s.keepers == nil {
		return 0, 0, false, "keeper profit source not configured (set KEEPER_PROFIT_ENABLE=1 and RPC_URL/DEX_ADDR)"
	}
	from := s.keeperStartBlock()
	if from == 0 {
		return 0, 0, false, "KEEPER_START_BLOCK is required"
	}
	head, err := s.keepers.LatestBlock(r.Context())
	if err != nil {
		return 0, 0, false, "latest block unavailable: " + err.Error()
	}
	to := head
	if q := strings.TrimSpace(r.URL.Query().Get("to_block")); q != "" {
		if n, e := strconv.ParseUint(q, 10, 64); e == nil && n <= head {
			to = n
		}
	}
	max := s.keeperMaxBlocks()
	if to > from && to-from > max {
		from = to - max
	}
	return from, to, true, ""
}

func (s *Server) handleKeeperSummary(w http.ResponseWriter, r *http.Request) {
	// 快路径：无筛选时直接读缓存，绝不碰 RPC
	if s.keeperCache != nil && !hasKeeperFilters(r) {
		if b, hit := s.keeperCache.GetSummary(r.Context()); hit {
			w.Header().Set("Content-Type", "application/json")
			w.Write(b)
			return
		}
	}
	from, to, ok, msg := s.keeperRange(r)
	if !ok {
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}

	var sender common.Address
	if q := strings.TrimSpace(r.URL.Query().Get("keeper")); q != "" {
		if !common.IsHexAddress(q) {
			http.Error(w, "invalid keeper address", http.StatusBadRequest)
			return
		}
		sender = common.HexToAddress(q)
	}

	profit, err := s.keepers.ProfitSummary(r.Context(), from, to, sender)
	if err != nil {
		http.Error(w, "keeper profit unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	funding, herr := s.keepers.ProfitFundingSummary(r.Context(), from, to)
	resp := map[string]any{
		"unit": "USDT_1e18",
		"range": map[string]uint64{"from_block": from, "to_block": to},
		"profit": profit,
	}
	if herr == nil {
		resp["funding_settled"] = funding
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func (s *Server) handleKeeperLiquidations(w http.ResponseWriter, r *http.Request) {
	// 快路径：无筛选时直接读缓存，绝不碰 RPC
	if s.keeperCache != nil && !hasKeeperFilters(r) {
		limit := parseLimitParam(r.URL.Query().Get("limit"))
		if limit <= 0 {
			limit = 50
		}
		if b, hit := s.keeperCache.GetLiquidated(r.Context(), limit); hit {
			w.Header().Set("Content-Type", "application/json")
			w.Write(b)
			return
		}
	}
	from, to, ok, msg := s.keeperRange(r)
	if !ok {
		http.Error(w, msg, http.StatusServiceUnavailable)
		return
	}
	limit := parseLimitParam(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var sender, user, base common.Address
	if q := strings.TrimSpace(r.URL.Query().Get("keeper")); q != "" {
		if !common.IsHexAddress(q) {
			http.Error(w, "invalid keeper address", http.StatusBadRequest)
			return
		}
		sender = common.HexToAddress(q)
	}
	if q := strings.TrimSpace(r.URL.Query().Get("user")); q != "" {
		if !common.IsHexAddress(q) {
			http.Error(w, "invalid user address", http.StatusBadRequest)
			return
		}
		user = common.HexToAddress(q)
	}
	if q := strings.TrimSpace(r.URL.Query().Get("base")); q != "" {
		if !common.IsHexAddress(q) {
			http.Error(w, "invalid base address", http.StatusBadRequest)
			return
		}
		base = common.HexToAddress(q)
	}

	events, err := s.keepers.ListLiquidated(r.Context(), from, to, limit, sender, user, base)
	if err != nil {
		http.Error(w, "keeper events unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"unit":   "USDT_1e18",
		"range":  map[string]uint64{"from_block": from, "to_block": to},
		"events": events,
	})
}
