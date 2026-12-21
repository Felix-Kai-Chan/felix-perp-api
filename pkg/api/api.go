package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/depositsync"
	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/service"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	obmargin "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/margin"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const scale = 1e8

// e8 / e10 用于 1e8 与 1e18 之间的整数精度转换，禁止 float64。
var (
	e8  = big.NewInt(1e8)
	e10 = big.NewInt(1e10)
)

func fromOnChain(i *big.Int) float64 {
	if i == nil {
		return 0
	}
	f, _ := new(big.Float).Quo(
		new(big.Float).SetInt(i),
		new(big.Float).SetInt64(scale),
	).Float64()
	return f
}

// MarkPriceOracleReader 只读访问链上可信标记价格。
type MarkPriceOracleReader interface {
	GetMarkPriceSafe(ctx context.Context) (*big.Int, bool, error)
}

// PositionSource 提供当前持仓快照。
type PositionSource interface {
	GetAllPositions() []*obtypes.Position
}

// QueryGateway 是 API 对 Service 层的只读契约。
// 正式 Service 的查询入口（service.OrderQueryService）单独满足该契约，可在写路径
// 就绪前先完成读路径切换。
type QueryGateway interface {
	ListUserOrders(ctx context.Context, user, status, cursor string, limit int) ([]types.OrderView, string, error)
	GetOrder(ctx context.Context, orderID, user string) (*types.OrderView, error)
	ListUserFills(ctx context.Context, user, orderID, cursor string, limit int) ([]types.FillView, string, error)
	GetFillSettlement(ctx context.Context, fillID int64) (*types.SettlementView, error)
	ListSettlements(ctx context.Context, cursor string, limit int) ([]types.SettlementJobView, string, error)
	SettlementStats(ctx context.Context) (types.SettlementStats, error)
	// ListAllOrders / GetOrderDetail 是 Orders 页面（跨钱包只读）的全量查询入口。
	ListAllOrders(ctx context.Context, f service.ListAllOrderFilter, cursor string, limit int) ([]types.AllOrderView, string, error)
	GetOrderDetail(ctx context.Context, orderID string) (*types.OrderDetailView, error)
}

// CommandGateway 是 API 对 Service 层的写契约。
type CommandGateway interface {
	PlaceOrder(ctx context.Context, req *types.OrderRequest) (*types.OrderResult, error)
	CancelOrder(ctx context.Context, orderID, makerHex, sigHex, nonceStr, expiryStr string) error
}

// OrderGateway 是 API 对 Service 层的完整依赖契约。
type OrderGateway interface {
	CommandGateway
	QueryGateway
}

// BotStore 是 API 对 Bot 配置持久化的契约（由 service.BotConfigStore 满足）。
type BotStore interface {
	Get(ctx context.Context, botID string) (*service.BotConfig, error)
	List(ctx context.Context) ([]*service.BotConfig, error)
	Upsert(ctx context.Context, botID string, bc *service.BotConfig) (*service.BotConfig, error)
}

// DepositLister 是 API 对链上充值事件审计的只读契约（由 depositsync.Store 满足）。
type DepositLister interface {
	ListByUser(ctx context.Context, user string, limit int) ([]depositsync.DepositRecord, error)
}

// TradeConfig 是 BTC-PERP 下单 EIP-712 签名所需的链上身份，全部来自后端
// 部署配置（config.yaml 的 dex 段）。前端通过 GET /api/trade/config 自动读取，
// 不再依赖构建期 VITE_ 环境变量。
// verifying_contract 必须与验签器使用的一致，否则签名无法通过验证。
type TradeConfig struct {
	ChainID           int64  `json:"chain_id"`
	VerifyingContract string `json:"verifying_contract"`
	BaseToken         string `json:"base_token"`
	QuoteToken        string `json:"quote_token"`
	Taker             string `json:"taker"`
	FeeRate           string `json:"fee_rate"`
}

// Server HTTP API。所有写操作（下单/撤单）统一进入 Service；读操作（深度/保证金）
// 直接查 orderbook 与 margin manager。
type Server struct {
	svc      OrderGateway
	ob       *book.Orderbook
	mgr      *margin.Manager
	st       *store.Store
	pos      PositionSource
	oracle   MarkPriceOracleReader
	market   MarketDataProvider
	bots     BotStore
	deposits DepositLister
	trade    *TradeConfig

	keepers  KeeperProfitSource
	keeperCache KeeperCacheReader

	session         *auth.Session
	requireReadAuth bool

	botProc *BotProcessManager

	mux *http.ServeMux
}

var (
	// 正式 Service 的写路径与只读路径均满足完整契约。
	_ CommandGateway = (*service.OrderEntry)(nil)
	// 正式 Service 的查询入口已满足只读契约。
	_ QueryGateway = (*service.OrderQueryService)(nil)
)

func New(svc OrderGateway) *Server {
	return &Server{
		svc:     svc,
		mux:     http.NewServeMux(),
		botProc: NewBotProcessManager(resolveBotsDir(), "run"),
	}
}

func (s *Server) SetStore(ob *book.Orderbook, mgr *margin.Manager, st *store.Store) {
	s.ob = ob
	s.mgr = mgr
	s.st = st
	if st != nil {
		s.pos = st
	}
}

// SetPositions 允许注入持仓来源（测试用）。
func (s *Server) SetPositions(p PositionSource) { s.pos = p }

// SetOracle 注入链上可信 Mark Price 读取器。未注入时保证金/价格接口返回 503。
func (s *Server) SetOracle(o MarkPriceOracleReader) { s.oracle = o }

// SetBotStore 注入 Bot 配置持久化。
func (s *Server) SetBotStore(b BotStore) { s.bots = b }

// SetDeposits 注入链上充值事件读取器；未注入时 /api/deposits 返回 503。
func (s *Server) SetDeposits(d DepositLister) { s.deposits = d }

// SetTradeConfig 注入 BTC-PERP 下单签名所需的链上身份；未注入时 /api/trade/config 返回 503。
func (s *Server) SetTradeConfig(tc *TradeConfig) { s.trade = tc }

func (s *Server) RegisterMux(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/orders", s.handleOrders)
	mux.HandleFunc("DELETE /api/orders", s.handleCancel)
	mux.HandleFunc("GET /api/orders", s.handleListOrders)
	mux.HandleFunc("GET /api/orders/all", s.handleListAllOrders)
	mux.HandleFunc("GET /api/orders/{id}", s.handleGetOrder)
	mux.HandleFunc("GET /api/orders/{id}/detail", s.handleGetOrderDetail)
	mux.HandleFunc("GET /api/fills", s.handleListFills)
	mux.HandleFunc("GET /api/fills/{id}/settlement", s.handleFillSettlement)
	mux.HandleFunc("GET /api/settlements", s.handleListSettlements)
	mux.HandleFunc("GET /api/relayer", s.handleRelayer)
	mux.HandleFunc("GET /api/depth", s.handleDepth)
	mux.HandleFunc("GET /api/margin", s.handleMargin)
	mux.HandleFunc("GET /api/account", s.handleAccount)
	mux.HandleFunc("GET /api/ledger", s.handleLedger)
	mux.HandleFunc("GET /api/deposits", s.handleDeposits)
	mux.HandleFunc("GET /api/price", s.handlePrice)
	mux.HandleFunc("GET /api/trade/config", s.handleTradeConfig)
	mux.HandleFunc("GET /api/bots", s.handleListBots)
	mux.HandleFunc("GET /api/bots/{id}", s.handleGetBot)
	mux.HandleFunc("PUT /api/bots/{id}", s.handleUpdateBot)
	mux.HandleFunc("POST /api/bots/{id}/start", s.handleStartBot)
	mux.HandleFunc("POST /api/bots/{id}/stop", s.handleStopBot)
	mux.HandleFunc("GET /api/bots/{id}/status", s.handleBotStatus)
	mux.HandleFunc("GET /api/keepers/summary", s.handleKeeperSummary)
	mux.HandleFunc("GET /api/keepers/liquidated", s.handleKeeperLiquidations)
	// 只读行情（Stage 3）：与交易链路完全隔离，不写入任何账本或链上状态。
	mux.HandleFunc("GET /api/markets", s.handleMarkets)
	mux.HandleFunc("GET /api/markets/status", s.handleMarketStatus)
	mux.HandleFunc("GET /api/markets/{symbol}/ticker", s.handleMarketTicker)
	mux.HandleFunc("GET /api/markets/{symbol}/candles", s.handleMarketCandles)
	mux.HandleFunc("GET /api/auth/status", s.handleAuthStatus)
	mux.HandleFunc("POST /api/auth/nonce", s.handleAuthNonce)
	mux.HandleFunc("POST /api/auth/login", s.handleAuthLogin)
	s.mux = mux
}

// ---------- 只读查询（订单 / 成交 / 结算） ----------

// queryErrorCode 把只读查询错误映射为 HTTP 状态码。
func queryErrorCode(err error) int {
	switch {
	case errors.Is(err, service.ErrInvalidRequest), errors.Is(err, service.ErrInvalidCursor):
		return http.StatusBadRequest
	case errors.Is(err, service.ErrOrderNotFound), errors.Is(err, service.ErrFillNotFound):
		return http.StatusNotFound
	default:
		return http.StatusInternalServerError
	}
}

func parseLimitParam(v string) int {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0
	}
	return n
}

func (s *Server) handleListOrders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	user, ok := s.resolveUser(w, r)
	if !ok {
		return
	}
	if !common.IsHexAddress(user) {
		http.Error(w, "valid user address required (?user=0x...)", http.StatusBadRequest)
		return
	}
	orders, next, err := s.svc.ListUserOrders(r.Context(), user, strings.TrimSpace(q.Get("status")), strings.TrimSpace(q.Get("cursor")), parseLimitParam(q.Get("limit")))
	if err != nil {
		http.Error(w, err.Error(), queryErrorCode(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"orders": orders, "next_cursor": next})
}

func (s *Server) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	user, ok := s.resolveUser(w, r)
	if !ok {
		return
	}
	if id == "" {
		http.Error(w, "order id required", http.StatusBadRequest)
		return
	}
	if !common.IsHexAddress(user) {
		http.Error(w, "valid user address required (?user=0x...)", http.StatusBadRequest)
		return
	}
	order, err := s.svc.GetOrder(r.Context(), id, user)
	if err != nil {
		http.Error(w, err.Error(), queryErrorCode(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(order)
}

func (s *Server) handleListFills(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	user, ok := s.resolveUser(w, r)
	if !ok {
		return
	}
	if !common.IsHexAddress(user) {
		http.Error(w, "valid user address required (?user=0x...)", http.StatusBadRequest)
		return
	}
	fills, next, err := s.svc.ListUserFills(r.Context(), user, strings.TrimSpace(q.Get("order_id")), strings.TrimSpace(q.Get("cursor")), parseLimitParam(q.Get("limit")))
	if err != nil {
		http.Error(w, err.Error(), queryErrorCode(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"fills": fills, "next_cursor": next})
}

func (s *Server) handleFillSettlement(w http.ResponseWriter, r *http.Request) {
	idStr := strings.TrimSpace(r.PathValue("id"))
	fillID, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || fillID <= 0 {
		http.Error(w, "valid fill id required", http.StatusBadRequest)
		return
	}
	settlement, err := s.svc.GetFillSettlement(r.Context(), fillID)
	if err != nil {
		http.Error(w, err.Error(), queryErrorCode(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(settlement)
}

func (s *Server) handleListSettlements(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit := parseLimitParam(q.Get("limit"))
	items, next, err := s.svc.ListSettlements(r.Context(), strings.TrimSpace(q.Get("cursor")), limit)
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, service.ErrInvalidCursor) {
			code = http.StatusBadRequest
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"settlements": items, "next_cursor": next})
}

// handleListAllOrders 是全量订单只读列表（跨所有钱包），供 Orders 页面使用。
// 不做用户级隔离（本项目无独立管理员体系，管理者即操作者），仅返回订单元数据。
func (s *Server) handleListAllOrders(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := service.ListAllOrderFilter{
		OrderID:  strings.TrimSpace(q.Get("order_id")),
		Wallet:   strings.TrimSpace(q.Get("wallet")),
		Statuses: q["status"],
		Side:     strings.TrimSpace(q.Get("side")),
		Role:     strings.TrimSpace(q.Get("role")),
		StartAt:  strings.TrimSpace(q.Get("start_time")),
		EndAt:    strings.TrimSpace(q.Get("end_time")),
		Symbol:   strings.TrimSpace(q.Get("symbol")),
	}
	orders, next, err := s.svc.ListAllOrders(r.Context(), f, strings.TrimSpace(q.Get("cursor")), parseLimitParam(q.Get("limit")))
	if err != nil {
		http.Error(w, err.Error(), queryErrorCode(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"orders": orders, "next_cursor": next})
}

// handleGetOrderDetail 返回单笔订单完整详情（含关联 Fill 与结算状态），不返回完整签名。
func (s *Server) handleGetOrderDetail(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	if id == "" {
		http.Error(w, "order id required", http.StatusBadRequest)
		return
	}
	detail, err := s.svc.GetOrderDetail(r.Context(), id)
	if err != nil {
		http.Error(w, err.Error(), queryErrorCode(err))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(detail)
}

func explorerForChain(chainID int64) string {
	if chainID == 11155111 {
		return "https://sepolia.etherscan.io"
	}
	return "https://etherscan.io"
}

func relayerAddressFromEnv() string {
	pk := strings.TrimSpace(os.Getenv("RELAYER_PK"))
	if pk == "" {
		return ""
	}
	key, err := crypto.HexToECDSA(strings.TrimPrefix(pk, "0x"))
	if err != nil {
		return ""
	}
	return crypto.PubkeyToAddress(key.PublicKey).Hex()
}

func (s *Server) handleRelayer(w http.ResponseWriter, r *http.Request) {
	chainID, _ := strconv.ParseInt(strings.TrimSpace(os.Getenv("CHAIN_ID")), 10, 64)
	stats, err := s.svc.SettlementStats(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	info := types.RelayerInfo{
		ChainID:  chainID,
		Explorer: explorerForChain(chainID),
		Contracts: types.ContractAddrs{
			Dex:        strings.TrimSpace(os.Getenv("DEX_ADDR")),
			MarkOracle: strings.TrimSpace(os.Getenv("MARK_ORACLE_ADDR")),
			Usdt:       strings.TrimSpace(os.Getenv("USDT_ADDR")),
			Relayer:    relayerAddressFromEnv(),
		},
		Stats: stats,
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(info)
}

// ---------- 下单 ----------

func (s *Server) handleOrders(w http.ResponseWriter, r *http.Request) {
	var req types.OrderRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	res, err := s.svc.PlaceOrder(r.Context(), &req)
	if err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, service.ErrInvalidRequest), errors.Is(err, service.ErrSignatureInvalid):
			code = http.StatusBadRequest
		case errors.Is(err, service.ErrInsufficientFunds):
			code = http.StatusForbidden
		case errors.Is(err, service.ErrOrderIDConflict):
			code = http.StatusConflict
		case errors.Is(err, service.ErrOrderNotFound):
			code = http.StatusNotFound
		case errors.Is(err, service.ErrTradingHalted):
			code = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), code)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(res)
}

// ---------- 撤单 ----------

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	orderID := strings.TrimSpace(q.Get("id"))
	maker := strings.TrimSpace(q.Get("maker"))
	sig := strings.TrimSpace(q.Get("sig"))
	nonce := strings.TrimSpace(q.Get("nonce"))
	expiry := strings.TrimSpace(q.Get("expiry"))

	if orderID == "" {
		http.Error(w, "id is required (?id=<order_id>)", http.StatusBadRequest)
		return
	}
	if maker == "" || !common.IsHexAddress(maker) {
		http.Error(w, "valid maker address is required (?maker=<address>)", http.StatusBadRequest)
		return
	}
	if sig == "" {
		http.Error(w, "cancel signature is required (?sig=<0x...>)", http.StatusBadRequest)
		return
	}
	if nonce == "" {
		http.Error(w, "nonce is required (?nonce=<uint>)", http.StatusBadRequest)
		return
	}
	if expiry == "" {
		http.Error(w, "expiry is required (?expiry=<unix>)", http.StatusBadRequest)
		return
	}

	if err := s.svc.CancelOrder(r.Context(), orderID, maker, sig, nonce, expiry); err != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(err, service.ErrInvalidRequest), errors.Is(err, service.ErrSignatureInvalid):
			code = http.StatusBadRequest
		case errors.Is(err, service.ErrOrderNotFound), errors.Is(err, service.ErrOrderNotOwned):
			code = http.StatusNotFound
		case errors.Is(err, service.ErrAlreadySettled):
			code = http.StatusConflict
		case errors.Is(err, service.ErrTradingHalted):
			code = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "cancelled": orderID})
}

// ---------- 深度 ----------

func (s *Server) handleDepth(w http.ResponseWriter, r *http.Request) {
	if s.ob == nil {
		http.Error(w, "orderbook not initialized", http.StatusInternalServerError)
		return
	}
	bids, asks := s.ob.GetDepth(20)

	type levelOut struct {
		Price float64 `json:"price"`
		Qty   float64 `json:"qty"`
	}
	bo := make([]levelOut, 0, len(bids))
	for _, b := range bids {
		bo = append(bo, levelOut{Price: fromOnChain(b.Price), Qty: fromOnChain(b.Qty)})
	}
	ao := make([]levelOut, 0, len(asks))
	for _, a := range asks {
		ao = append(ao, levelOut{Price: fromOnChain(a.Price), Qty: fromOnChain(a.Qty)})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"symbol": "BTC-PERP",
		"bids":   bo,
		"asks":   ao,
	})
}

// ---------- 保证金 / 强平判定（只读，可信 Mark Price） ----------

type marginItem struct {
	UserAddr          string  `json:"user_addr"`
	Side              string  `json:"side"`
	Qty               float64 `json:"qty"`
	Qty1e18           string  `json:"qty_1e18"`
	AvgPrice          float64 `json:"avg_price"`
	NotionalValue     string  `json:"notional_value"`
	InitialMargin     string  `json:"initial_margin"`
	UnrealizedPnL     string  `json:"unrealized_pnl"`
	Equity            string  `json:"equity"`
	MaintenanceMargin string  `json:"maintenance_margin"`
	MarginRatio       float64 `json:"margin_ratio"`
	LiquidationPrice  float64 `json:"liquidation_price"`
	CanLiquidate      bool    `json:"can_liquidate"`
}

// trustedMarkPriceE8 从链上 MarkPriceOracle 读取可信标记价格并转换为 1e8 精度。
// 任何失败（未配置、RPC 失败、valid=false、价格非正、转换后为 0）都返回错误，
// 绝不允许回退到用户传入价格、Index Price 或 Last Price。
func (s *Server) trustedMarkPriceE8(ctx context.Context) (*big.Int, error) {
	if s.oracle == nil {
		return nil, errors.New("mark price oracle not configured")
	}
	price1e18, valid, err := s.oracle.GetMarkPriceSafe(ctx)
	if err != nil {
		return nil, fmt.Errorf("read mark price oracle: %w", err)
	}
	if !valid {
		return nil, errors.New("mark price invalid or stale")
	}
	if price1e18 == nil || price1e18.Sign() <= 0 {
		return nil, errors.New("mark price not positive")
	}
	// 1e18 -> 1e8：整数除法，向下取整，不使用 float64。
	price1e8 := new(big.Int).Div(price1e18, e10)
	if price1e8.Sign() <= 0 {
		return nil, errors.New("mark price rounds to zero at 1e8 precision")
	}
	return price1e8, nil
}

func (s *Server) handleMargin(w http.ResponseWriter, r *http.Request) {
	// 安全要求：绝不信任客户端传入的 mark（?mark=），统一由服务端读取链上 Oracle。
	markPrice, err := s.trustedMarkPriceE8(r.Context())
	if err != nil {
		http.Error(w, "margin unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}

	if s.pos == nil {
		http.Error(w, "positions unavailable", http.StatusServiceUnavailable)
		return
	}
	positions := s.pos.GetAllPositions()

	items := make([]marginItem, 0, len(positions))
	for _, p := range positions {
		if p == nil || p.Qty == nil || p.Qty.Sign() == 0 {
			continue
		}
		res, cerr := obmargin.ComputeChecked(obmargin.Position{
			UserAddr: p.User,
			Side:     p.Side.String(),
			Qty:      p.Qty,
			AvgPrice: p.AvgPrice,
		}, markPrice)
		if cerr != nil {
			// Mark Price 在进入计算前已校验；此处再兜底拒绝，绝不以异常价格产出 PnL/强平结论。
			http.Error(w, "margin unavailable: "+cerr.Error(), http.StatusServiceUnavailable)
			return
		}

		ratioFloat, _ := strconv.ParseFloat(res.MarginRatio.String(), 64)
		ratioFloat /= float64(obmargin.WAN)

		items = append(items, marginItem{
			UserAddr:          p.User,
			Side:              p.Side.String(),
			Qty:               fromOnChain(p.Qty),
			Qty1e18:           new(big.Int).Mul(p.Qty, e10).String(),
			AvgPrice:          fromOnChain(p.AvgPrice),
			NotionalValue:     res.NotionalValue.String(),
			InitialMargin:     res.InitialMargin.String(),
			UnrealizedPnL:     res.UnrealizedPnL.String(),
			Equity:            res.Equity.String(),
			MaintenanceMargin: res.MaintenanceMargin.String(),
			MarginRatio:       ratioFloat,
			LiquidationPrice:  fromOnChain(res.LiquidationPrice),
			CanLiquidate:      res.CanLiquidate,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"mark_price":     format1e8(markPrice),
		"mark_price_1e8": markPrice.String(),
		"mark_source":    "MarkPriceOracle.getMarkPriceSafe",
		// 账本口径声明：所有金额字段均为 USDT 1e18 整数（与链上 quoteToken 一致），
		// 客户端必须按 1e18 解析，禁止直接当作 USDT 数值展示。
		"unit": "USDT_1e18",
		"precision": map[string]any{
			"qty_decimals":   8,
			"price_decimals": 8,
			"usdt_decimals":  18,
		},
		"positions": items,
	})
}

// ---------- 账户资金桶 / 资金流水（只读，账本口径） ----------

// accountResponse 是账户级资金桶快照（账本口径 USDT 1e18 整数）。
type accountResponse struct {
	User             string `json:"user"`
	Unit             string `json:"unit"`
	Balance          string `json:"balance"`
	Available        string `json:"available"`
	OrderReserved    string `json:"order_reserved"`
	PositionReserved string `json:"position_reserved"`
	Reserved         string `json:"reserved"`
	RealizedPnL      string `json:"realized_pnl"`
}

// handleAccount 读取 margin manager 的账户三段桶：Balance / OrderReserved /
// PositionReserved / Available。地址统一规范化为 EIP-55 校验和形式，与
// depositsync（ev.User.Hex()）和订单 maker 口径一致。
func (s *Server) handleAccount(w http.ResponseWriter, r *http.Request) {
	user, ok := s.resolveUser(w, r)
	if !ok {
		return
	}
	if !common.IsHexAddress(user) {
		http.Error(w, "valid user address required (?user=0x...)", http.StatusBadRequest)
		return
	}
	if s.mgr == nil {
		http.Error(w, "margin manager not configured", http.StatusServiceUnavailable)
		return
	}
	addr := common.HexToAddress(user).Hex()
	acct, err := s.mgr.Balance(r.Context(), addr)
	if err != nil {
		http.Error(w, "account unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	reserved := new(big.Int).Add(acct.OrderReserved, acct.PositionReserved)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(accountResponse{
		User:             addr,
		Unit:             "USDT_1e18",
		Balance:          acct.Balance.String(),
		Available:        acct.Available.String(),
		OrderReserved:    acct.OrderReserved.String(),
		PositionReserved: acct.PositionReserved.String(),
		Reserved:         reserved.String(),
		RealizedPnL:      acct.RealizedPnL.String(),
	})
}

// ledgerItem 是单条资金流水（金额均为 USDT 1e18 整数，字符串化）。
type ledgerItem struct {
	ID                    int64  `json:"id"`
	OrderID               string `json:"order_id"`
	Kind                  string `json:"kind"`
	Amount                string `json:"amount"`
	BalanceAfter          string `json:"balance_after"`
	OrderReservedAfter    string `json:"order_reserved_after"`
	PositionReservedAfter string `json:"position_reserved_after"`
	CreatedAt             string `json:"created_at"`
}

// handleLedger 读取 margin manager 的资金流水（充值/冻结/成交转入/释放）。
func (s *Server) handleLedger(w http.ResponseWriter, r *http.Request) {
	user, ok := s.resolveUser(w, r)
	if !ok {
		return
	}
	if !common.IsHexAddress(user) {
		http.Error(w, "valid user address required (?user=0x...)", http.StatusBadRequest)
		return
	}
	if s.mgr == nil {
		http.Error(w, "margin manager not configured", http.StatusServiceUnavailable)
		return
	}
	limit := parseLimitParam(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	addr := common.HexToAddress(user).Hex()
	entries, err := s.mgr.Ledger(r.Context(), addr, limit)
	if err != nil {
		http.Error(w, "ledger unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	items := make([]ledgerItem, 0, len(entries))
	for _, e := range entries {
		items = append(items, ledgerItem{
			ID:                    e.ID,
			OrderID:               e.OrderID,
			Kind:                  e.Kind,
			Amount:                e.Amount.String(),
			BalanceAfter:          e.BalanceAfter.String(),
			OrderReservedAfter:    e.OrderReservedAfter.String(),
			PositionReservedAfter: e.PositionReservedAfter.String(),
			CreatedAt:             e.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"user":    addr,
		"unit":    "USDT_1e18",
		"entries": items,
	})
}

// depositItem 是单条链上充值事件（金额为 USDT 1e18）。
type depositItem struct {
	TxHash      string `json:"tx_hash"`
	LogIndex    int64  `json:"log_index"`
	Amount      string `json:"amount"`
	BlockNumber int64  `json:"block_number"`
	BlockHash   string `json:"block_hash"`
	CreatedAt   string `json:"created_at"`
}

// handleDeposits 读取某地址的链上充值事件（审计视图，含 tx hash / 区块）。
func (s *Server) handleDeposits(w http.ResponseWriter, r *http.Request) {
	user, ok := s.resolveUser(w, r)
	if !ok {
		return
	}
	if !common.IsHexAddress(user) {
		http.Error(w, "valid user address required (?user=0x...)", http.StatusBadRequest)
		return
	}
	if s.deposits == nil {
		http.Error(w, "deposit store not configured", http.StatusServiceUnavailable)
		return
	}
	limit := parseLimitParam(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	addr := common.HexToAddress(user).Hex()
	records, err := s.deposits.ListByUser(r.Context(), addr, limit)
	if err != nil {
		http.Error(w, "deposits unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	items := make([]depositItem, 0, len(records))
	for _, d := range records {
		items = append(items, depositItem{
			TxHash:      d.TxHash,
			LogIndex:    d.LogIndex,
			Amount:      d.Amount,
			BlockNumber: d.BlockNumber,
			BlockHash:   d.BlockHash,
			CreatedAt:   d.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"user":     addr,
		"unit":     "USDT_1e18",
		"deposits": items,
	})
}

// ---------- 价格查询（只读，可信 Mark Price） ----------

func (s *Server) handlePrice(w http.ResponseWriter, r *http.Request) {
	if s.oracle == nil {
		http.Error(w, "price unavailable: mark price oracle not configured", http.StatusServiceUnavailable)
		return
	}
	price1e18, valid, err := s.oracle.GetMarkPriceSafe(r.Context())
	if err != nil {
		http.Error(w, "price unavailable: "+err.Error(), http.StatusServiceUnavailable)
		return
	}
	if price1e18 == nil {
		http.Error(w, "price unavailable: nil mark price", http.StatusServiceUnavailable)
		return
	}

	price1e8 := new(big.Int).Div(price1e18, e10)

	// 只返回合约确实提供的字段（markPrice / valid）。合约未公开 indexPrice、
	// lastPrice、updatedAt，故不伪造这些字段。
	resp := map[string]any{
		"symbol":          "BTC-PERP",
		"unit":            "USD",
		"valid":           valid,
		"mark_price":      format1e8(price1e8),
		"mark_price_1e8":  price1e8.String(),
		"mark_price_1e18": price1e18.String(),
		"source":          "MarkPriceOracle.getMarkPriceSafe",
		"precision": map[string]int{
			"api_decimals":      8,
			"on_chain_decimals": 18,
		},
	}
	if !valid {
		resp["warning"] = "mark price is stale or not yet initialized"
	}

	// 追加实时 Index Price（来自只读行情服务 / Binance 现货实时价）。
	// 仅供 bot 以“实时价”作为下单参考；mark price 仍是保证金/强平/结算的权威来源，不受影响。
	if s.market != nil {
		if q, qerr := s.market.Ticker(r.Context(), "BTC-PERP"); qerr == nil && q != nil && !q.Stale && q.Price != "" {
			if idx1e8, perr := parseDecimal1e8(q.Price); perr == nil {
				resp["index_price"] = format1e8(idx1e8)
				resp["index_price_1e8"] = idx1e8.String()
				resp["index_price_1e18"] = new(big.Int).Mul(idx1e8, e10).String()
				resp["index_source"] = q.Source
			}
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// handleTradeConfig 返回 BTC-PERP 下单所需的链上身份（来自后端部署配置）。
// 前端据此自动读取 DEX / base / quote token，免去构建期环境变量。
func (s *Server) handleTradeConfig(w http.ResponseWriter, r *http.Request) {
	if s.trade == nil {
		http.Error(w, "trade config not configured", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(s.trade)
}

// format1e8
// ---------- Bot 配置管理（阶段 A：前端可控参数，热生效） ----------

func (s *Server) handleListBots(w http.ResponseWriter, r *http.Request) {
	if s.bots == nil {
		http.Error(w, "bot store not configured", http.StatusInternalServerError)
		return
	}
	list, err := s.bots.List(r.Context())
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"bots": list})
}

func (s *Server) handleGetBot(w http.ResponseWriter, r *http.Request) {
	if s.bots == nil {
		http.Error(w, "bot store not configured", http.StatusInternalServerError)
		return
	}
	botID := strings.TrimSpace(r.PathValue("id"))
	if botID == "" {
		http.Error(w, "bot id required", http.StatusBadRequest)
		return
	}
	bc, err := s.bots.Get(r.Context(), botID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "bot not found", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(bc)
}

func (s *Server) handleUpdateBot(w http.ResponseWriter, r *http.Request) {
	if s.bots == nil {
		http.Error(w, "bot store not configured", http.StatusInternalServerError)
		return
	}
	botID := strings.TrimSpace(r.PathValue("id"))
	if botID == "" {
		http.Error(w, "bot id required", http.StatusBadRequest)
		return
	}
	var bc service.BotConfig
	if err := json.NewDecoder(r.Body).Decode(&bc); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	bc.BotID = botID
	if err := bc.Validate(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	out, err := s.bots.Upsert(r.Context(), botID, &bc)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(out)
}

// parseDecimal1e8 把 “59483.44000000” 形式的十进制字符串解析为 1e8 精度整数（纯整数运算）。
func parseDecimal1e8(s string) (*big.Int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty price")
	}
	if strings.HasPrefix(s, "-") {
		return nil, errors.New("negative price not allowed")
	}
	intPart := s
	fracPart := ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart = s[:i]
		fracPart = s[i+1:]
	}
	if intPart == "" {
		intPart = "0"
	}
	if len(fracPart) > 8 {
		fracPart = fracPart[:8]
	}
	for len(fracPart) < 8 {
		fracPart += "0"
	}
	iv, ok := new(big.Int).SetString(intPart, 10)
	if !ok {
		return nil, errors.New("invalid integer part")
	}
	fv, ok := new(big.Int).SetString(fracPart, 10)
	if !ok {
		return nil, errors.New("invalid fraction part")
	}
	res := new(big.Int).Mul(iv, e8)
	res.Add(res, fv)
	if res.Sign() <= 0 {
		return nil, errors.New("price not positive")
	}
	return res, nil
}

// format1e8 把 1e8 精度的整数格式化为带 8 位小数的十进制字符串（纯整数运算）。
func format1e8(v *big.Int) string {
	if v == nil {
		return "0.00000000"
	}
	neg := v.Sign() < 0
	abs := new(big.Int).Abs(v)
	q := new(big.Int).Quo(abs, e8)
	r := new(big.Int).Rem(abs, e8)
	frac := r.String()
	if pad := 8 - len(frac); pad > 0 {
		frac = strings.Repeat("0", pad) + frac
	}
	sign := ""
	if neg {
		sign = "-"
	}
	return sign + q.String() + "." + frac
}
