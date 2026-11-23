package api

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/service"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	obmargin "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/margin"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	"github.com/ethereum/go-ethereum/common"
	"math/big"
)

const scale = 1e8

func toOnChain(f float64) *big.Int {
	return big.NewInt(int64(math.Round(f * scale)))
}

func fromOnChain(i *big.Int) float64 {
	f, _ := new(big.Float).Quo(
		new(big.Float).SetInt(i),
		new(big.Float).SetInt64(scale),
	).Float64()
	return f
}

// Server HTTP API。所有写操作（下单/撤单）统一进入 Service；读操作（深度/保证金）
// 直接查 orderbook 与 margin manager。
type Server struct {
	svc   *service.Service
	ob    *book.Orderbook
	mgr   *margin.Manager
	st    *store.Store
	mux   *http.ServeMux
}

func New(svc *service.Service) *Server {
	return &Server{svc: svc, mux: http.NewServeMux()}
}

func (s *Server) SetStore(ob *book.Orderbook, mgr *margin.Manager, st *store.Store) {
	s.ob = ob
	s.mgr = mgr
	s.st = st
}

func (s *Server) RegisterMux(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/orders", s.handleOrders)
	mux.HandleFunc("DELETE /api/orders", s.handleCancel)
	mux.HandleFunc("GET /api/depth", s.handleDepth)
	mux.HandleFunc("GET /api/margin", s.handleMargin)
	s.mux = mux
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

// ---------- 保证金 / 强平判定（只读） ----------

type marginItem struct {
	UserAddr          string  `json:"user_addr"`
	Side              string  `json:"side"`
	Qty               float64 `json:"qty"`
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

func (s *Server) handleMargin(w http.ResponseWriter, r *http.Request) {
	markStr := r.URL.Query().Get("mark")
	if markStr == "" {
		http.Error(w, "mark price required (?mark=64000)", http.StatusBadRequest)
		return
	}
	markF, err := strconv.ParseFloat(markStr, 64)
	if err != nil {
		http.Error(w, "invalid mark price", http.StatusBadRequest)
		return
	}
	if markF <= 0 {
		http.Error(w, "mark price must be positive", http.StatusBadRequest)
		return
	}
	markPrice := toOnChain(markF)

	positions := s.st.GetAllPositions()

	items := make([]marginItem, 0, len(positions))
	for _, p := range positions {
		if p.Qty == nil || p.Qty.Sign() == 0 {
			continue
		}
		res := obmargin.Compute(obmargin.Position{
			UserAddr: p.User,
			Side:     p.Side.String(),
			Qty:      p.Qty,
			AvgPrice: p.AvgPrice,
		}, markPrice)

		ratioFloat, _ := strconv.ParseFloat(res.MarginRatio.String(), 64)
		ratioFloat /= float64(obmargin.WAN)

		items = append(items, marginItem{
			UserAddr:          p.User,
			Side:              p.Side.String(),
			Qty:               fromOnChain(p.Qty),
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
		"mark_price": markStr,
		"positions":  items,
	})
}
