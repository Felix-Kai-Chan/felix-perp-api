package api

import (
	"context"
	"crypto/ecdsa"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"felix-perp-engine/pkg/signing"
	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/service"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/config"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// formalGatewayAPI 组装正式写入与只读入口，供 API 集成测试使用，与 cmd/main 一致。
type formalGatewayAPI struct {
	entry *service.OrderEntry
	query *service.OrderQueryService
}

func (g *formalGatewayAPI) PlaceOrder(ctx context.Context, req *types.OrderRequest) (*types.OrderResult, error) {
	return g.entry.PlaceOrder(ctx, req)
}

func (g *formalGatewayAPI) CancelOrder(ctx context.Context, orderID, makerHex, sigHex, nonceStr, expiryStr string) error {
	return g.entry.CancelOrder(ctx, orderID, makerHex, sigHex, nonceStr, expiryStr)
}

func (g *formalGatewayAPI) ListUserOrders(ctx context.Context, user, status, cursor string, limit int) ([]types.OrderView, string, error) {
	return g.query.ListUserOrders(ctx, user, status, cursor, limit)
}

func (g *formalGatewayAPI) GetOrder(ctx context.Context, orderID, user string) (*types.OrderView, error) {
	return g.query.GetOrder(ctx, orderID, user)
}

func (g *formalGatewayAPI) ListUserFills(ctx context.Context, user, orderID, cursor string, limit int) ([]types.FillView, string, error) {
	return g.query.ListUserFills(ctx, user, orderID, cursor, limit)
}

func (g *formalGatewayAPI) GetFillSettlement(ctx context.Context, fillID int64) (*types.SettlementView, error) {
	return g.query.GetFillSettlement(ctx, fillID)
}

func (g *formalGatewayAPI) ListSettlements(ctx context.Context, cursor string, limit int) ([]types.SettlementJobView, string, error) {
	return g.query.ListSettlements(ctx, cursor, limit)
}

func (g *formalGatewayAPI) SettlementStats(ctx context.Context) (types.SettlementStats, error) {
	return g.query.SettlementStats(ctx)
}

func (g *formalGatewayAPI) ListAllOrders(ctx context.Context, f service.ListAllOrderFilter, cursor string, limit int) ([]types.AllOrderView, string, error) {
	return g.query.ListAllOrders(ctx, f, cursor, limit)
}

func (g *formalGatewayAPI) GetOrderDetail(ctx context.Context, orderID string) (*types.OrderDetailView, error) {
	return g.query.GetOrderDetail(ctx, orderID)
}

var _ serviceGateway = (*formalGatewayAPI)(nil)

type serviceGateway interface {
	PlaceOrder(context.Context, *types.OrderRequest) (*types.OrderResult, error)
	CancelOrder(context.Context, string, string, string, string, string) error
	ListUserOrders(context.Context, string, string, string, int) ([]types.OrderView, string, error)
	GetOrder(context.Context, string, string) (*types.OrderView, error)
	ListUserFills(context.Context, string, string, string, int) ([]types.FillView, string, error)
	GetFillSettlement(context.Context, int64) (*types.SettlementView, error)
}

// apiWriteEnv 启动一个真实的 HTTP API：新 Service OrderEntry + OrderQueryService，
// 连接真实 PostgreSQL / Margin / Matcher / Store。
type apiWriteEnv struct {
	srv   *httptest.Server
	mux   *http.ServeMux
	entry *service.OrderEntry
	mgr   *margin.Manager
	st    *store.Store
	ob    *book.Orderbook
	db    *sql.DB
}

const apiTestDatabase = "felix_perp_test"

var (
	apiChainID   = big.NewInt(31337)
	apiDexAddr   = common.HexToAddress("0x4e77f987F7C446B7Ae2aCB2c3b9c2a4B8E5F1C90")
	apiBaseToken = common.HexToAddress("0xc1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1c1")
	apiQuoteTok  = common.HexToAddress("0xd1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1d1")
	apiExecPrice = int64(10_000_000_000_000)
	apiExecFund  = int64(1_000_000_000_000_000_000)
)

func newAPIWriteEnv(t *testing.T) *apiWriteEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	cfg := &config.Config{
		SQLite:   config.SQLiteConfig{Path: t.TempDir() + "/events.db"},
		Postgres: config.PostgresConfig{DSN: dsn},
		Redis: config.RedisConfig{
			Addr:        "localhost:6379",
			DB:          15,
			SnapshotKey: fmt.Sprintf("felix:api-write:%d", time.Now().UnixNano()),
		},
		Snapshot: config.SnapshotConfig{IntervalSeconds: 3600, EveryNEvents: 1000000},
	}
	ob := book.NewOrderbook()
	m := matcher.NewMatcher(ob)
	st, err := store.New(ctx, cfg, ob)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	if err := st.RebuildBook(ctx); err != nil {
		st.Close()
		t.Fatalf("rebuild book: %v", err)
	}
	var dbName string
	if err := st.DB().QueryRowContext(ctx, `SELECT current_database()`).Scan(&dbName); err != nil || dbName != apiTestDatabase {
		st.Close()
		t.Fatalf("refusing API test database %q, want %q err=%v", dbName, apiTestDatabase, err)
	}
	// 清理之前运行残留的 api-% 订单命名空间，保证本次测试独立。
	// 顺序必须满足引用关系：position_fill_applied 先于 fills 删除，否则会留下指向已删除 Fill 的孤立投影。
	cleanAPINamespace(t, st.DB(), ctx)
	m.SetStore(st)
	mgr, err := margin.New(dsn)
	if err != nil {
		st.Close()
		t.Fatalf("margin.New: %v", err)
	}
	if err := mgr.EnsureSchema(ctx); err != nil {
		mgr.Close()
		st.Close()
		t.Fatalf("margin schema: %v", err)
	}
	verifier := auth.NewVerifier(apiChainID, apiDexAddr)
	repo := service.NewPGOrderRepository(st.DB())
	querySvc := service.NewOrderQueryService(st.DB())
	exec := service.NewGTCExecution(mgr, m, st, ob, querySvc, querySvc)
	entry := service.NewOrderEntry(verifier, repo, querySvc, exec, service.NewHaltGate(st), service.NewCancelPort(st, ob, repo, mgr), st)
	entry.SetRisk(service.BasicOrderRisk{})

	gw := &formalGatewayAPI{entry: entry, query: querySvc}
	s := New(gw)
	s.SetStore(ob, mgr, st)
	mux := http.NewServeMux()
	s.RegisterMux(mux)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		srv.Close()
		// 测试结束后清理本次 api-% 命名空间，避免残留孤儿投影/预留污染共享测试库。
		cleanAPINamespace(t, st.DB(), context.Background())
		mgr.Close()
		st.Close()
	})
	return &apiWriteEnv{srv: srv, mux: mux, entry: entry, mgr: mgr, st: st, ob: ob, db: st.DB()}
}

// cleanAPINamespace 只删除 api-% 测试命名空间内的行，绝不做全表 DELETE/TRUNCATE。
// 顺序满足引用关系：position_fill_applied 必须严格先于 fills；positions 也必须在 fills 之前删除，
// 因为它需要借助 fills 识别本次测试用户。positions 仅删除「本命名空间 fills 涉及、且无其它命名空间
// fills/orders 支撑」的用户持仓，绝不触碰其他测试或有效持仓。
func cleanAPINamespace(t *testing.T, db *sql.DB, ctx context.Context) {
	t.Helper()
	for _, q := range []string{
		`DELETE FROM position_fill_applied WHERE fill_id IN (SELECT id FROM fills WHERE maker_order_id LIKE $1 OR taker_order_id LIKE $1)`,
		`DELETE FROM positions p WHERE p.user_addr IN (
			SELECT maker_user FROM fills WHERE maker_order_id LIKE $1 OR taker_order_id LIKE $1
			UNION SELECT taker_user FROM fills WHERE maker_order_id LIKE $1 OR taker_order_id LIKE $1
		) AND NOT EXISTS (
			SELECT 1 FROM fills f WHERE (f.maker_user = p.user_addr OR f.taker_user = p.user_addr)
			AND NOT (f.maker_order_id LIKE $1 OR f.taker_order_id LIKE $1)
		) AND NOT EXISTS (
			SELECT 1 FROM orders o WHERE o.user_addr = p.user_addr AND NOT (o.id LIKE $1)
		)`,
		`DELETE FROM fills WHERE maker_order_id LIKE $1 OR taker_order_id LIKE $1`,
		`DELETE FROM outbox_events WHERE aggregate_id LIKE $1`,
		`DELETE FROM margin_reservations WHERE order_id LIKE $1`,
		`DELETE FROM margin_ledger WHERE order_id LIKE $1`,
		`DELETE FROM order_signatures WHERE id LIKE $1`,
		`DELETE FROM orders WHERE id LIKE $1`,
	} {
		if _, err := db.ExecContext(ctx, q, "api-%"); err != nil {
			t.Logf("api namespace cleanup: %v", err)
		}
	}
}

func (e *apiWriteEnv) do(method, target string, body any) *httptest.ResponseRecorder {
	var bodyReader io.Reader = strings.NewReader("")
	if body != nil {
		b, _ := json.Marshal(body)
		bodyReader = strings.NewReader(string(b))
	}
	req := httptest.NewRequest(method, e.srv.URL+target, bodyReader)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w
}

func (e *apiWriteEnv) fund(t *testing.T, addr common.Address, amount int64) {
	t.Helper()
	if err := e.mgr.Deposit(context.Background(), addr.Hex(), big.NewInt(amount), "api-deposit:"+addr.Hex()); err != nil {
		t.Fatalf("deposit: %v", err)
	}
}

func apiKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	return k
}

func apiMaker(t *testing.T, key *ecdsa.PrivateKey) common.Address {
	t.Helper()
	return crypto.PubkeyToAddress(key.PublicKey)
}

func apiSignedOrder(t *testing.T, key *ecdsa.PrivateKey, clientID string, isLong bool, price, qty, nonce int64) *types.OrderRequest {
	t.Helper()
	maker := crypto.PubkeyToAddress(key.PublicKey)
	expiry := time.Now().Add(time.Hour).Unix()
	o := &signing.Order{
		Maker:      maker,
		Taker:      common.Address{},
		BaseToken:  apiBaseToken,
		QuoteToken: apiQuoteTok,
		IsLong:     isLong,
		Price:      big.NewInt(price),
		Qty:        big.NewInt(qty),
		Nonce:      big.NewInt(nonce),
		Expiry:     big.NewInt(expiry),
		FeeRate:    big.NewInt(0),
	}
	sig, err := signing.SignOrder(o, key, apiChainID, apiDexAddr)
	if err != nil {
		t.Fatalf("sign order: %v", err)
	}
	return &types.OrderRequest{
		ClientOrderID: clientID,
		Symbol:        "BTC-PERP",
		Maker:         maker.Hex(),
		Taker:         common.Address{}.Hex(),
		BaseToken:     apiBaseToken.Hex(),
		QuoteToken:    apiQuoteTok.Hex(),
		IsLong:        isLong,
		Price:         strconv.FormatInt(price, 10),
		Qty:           strconv.FormatInt(qty, 10),
		Nonce:         strconv.FormatInt(nonce, 10),
		Expiry:        expiry,
		FeeRate:       "0",
		Signature:     "0x" + common.Bytes2Hex(sig),
	}
}

func apiCancelSig(t *testing.T, key *ecdsa.PrivateKey, orderID string, nonce, expiry int64) string {
	t.Helper()
	maker := crypto.PubkeyToAddress(key.PublicKey)
	digest := auth.CancelDigest(maker, orderID, big.NewInt(nonce), big.NewInt(expiry), apiChainID, apiDexAddr)
	sig, err := crypto.Sign(digest.Bytes(), key)
	if err != nil {
		t.Fatalf("sign cancel: %v", err)
	}
	sig[64] += 27
	return "0x" + common.Bytes2Hex(sig)
}

func (e *apiWriteEnv) cancel(t *testing.T, key *ecdsa.PrivateKey, orderID string) error {
	t.Helper()
	expiry := time.Now().Add(time.Hour).Unix()
	return e.entry.CancelOrder(context.Background(), orderID, crypto.PubkeyToAddress(key.PublicKey).Hex(),
		apiCancelSig(t, key, orderID, 1, expiry), "1", strconv.FormatInt(expiry, 10))
}

func (e *apiWriteEnv) placeOrder(t *testing.T, key *ecdsa.PrivateKey, clientID string, isLong bool, price, qty, nonce int64) (*httptest.ResponseRecorder, *types.OrderRequest) {
	t.Helper()
	req := apiSignedOrder(t, key, clientID, isLong, price, qty, nonce)
	w := e.do("POST", "/api/orders", req)
	return w, req
}

func (e *apiWriteEnv) cancelOrder(t *testing.T, key *ecdsa.PrivateKey, orderID string) *httptest.ResponseRecorder {
	t.Helper()
	expiry := time.Now().Add(time.Hour).Unix()
	req := httptest.NewRequest("DELETE", e.srv.URL+"/api/orders", nil)
	q := req.URL.Query()
	q.Set("id", orderID)
	q.Set("maker", crypto.PubkeyToAddress(key.PublicKey).Hex())
	q.Set("sig", apiCancelSig(t, key, orderID, 1, expiry))
	q.Set("nonce", "1")
	q.Set("expiry", strconv.FormatInt(expiry, 10))
	req.URL.RawQuery = q.Encode()
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w
}

func (e *apiWriteEnv) getOrder(t *testing.T, orderID, user string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", e.srv.URL+"/api/orders/"+orderID, nil)
	q := req.URL.Query()
	q.Set("user", user)
	req.URL.RawQuery = q.Encode()
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w
}

func (e *apiWriteEnv) getFills(t *testing.T, user string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", e.srv.URL+"/api/fills", nil)
	q := req.URL.Query()
	q.Set("user", user)
	req.URL.RawQuery = q.Encode()
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, req)
	return w
}

func TestAPI_PlaceOrderRealPath(t *testing.T) {
	e := newAPIWriteEnv(t)
	key := apiKey(t)
	e.fund(t, apiMaker(t, key), apiExecFund)
	w, _ := e.placeOrder(t, key, "api-open-1", true, apiExecPrice, 100, 1)
	if w.Code != http.StatusOK {
		t.Fatalf("place order status %d body=%s", w.Code, w.Body.String())
	}
	var res types.OrderResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if res.ClientOrderID != "api-open-1" || res.Status != "OPEN" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestAPI_SignatureInvalidRejected(t *testing.T) {
	e := newAPIWriteEnv(t)
	key := apiKey(t)
	e.fund(t, apiMaker(t, key), apiExecFund)
	req := apiSignedOrder(t, key, "api-badsig", true, apiExecPrice, 100, 1)
	// 篡改签名，验证正式验签失败被映射为 400。
	req.Signature = "0x" + strings.Repeat("11", 65)
	w := e.do("POST", "/api/orders", req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400 for bad signature, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestAPI_DuplicateOrderIdempotent(t *testing.T) {
	e := newAPIWriteEnv(t)
	key := apiKey(t)
	e.fund(t, apiMaker(t, key), apiExecFund)
	req := apiSignedOrder(t, key, "api-dup-1", true, apiExecPrice, 100, 1)
	w1 := e.do("POST", "/api/orders", req)
	if w1.Code != http.StatusOK {
		t.Fatalf("first place %d body=%s", w1.Code, w1.Body.String())
	}
	w2 := e.do("POST", "/api/orders", req)
	if w2.Code != http.StatusOK {
		t.Fatalf("second place must be idempotent 200, got %d body=%s", w2.Code, w2.Body.String())
	}
	var r1, r2 types.OrderResult
	_ = json.Unmarshal(w1.Body.Bytes(), &r1)
	_ = json.Unmarshal(w2.Body.Bytes(), &r2)
	if r1.Status != r2.Status || r1.ClientOrderID != r2.ClientOrderID {
		t.Fatalf("idempotent mismatch: %+v vs %+v", r1, r2)
	}
	var n int
	if err := e.db.QueryRowContext(context.Background(), `SELECT count(*) FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1`, "api-dup-1").Scan(&n); err != nil {
		t.Fatalf("fill count: %v", err)
	}
	if n != 0 {
		t.Fatalf("duplicate place must not create fills, got %d", n)
	}
}

func TestAPI_MarginInsufficientRejected(t *testing.T) {
	e := newAPIWriteEnv(t)
	key := apiKey(t) // 不注资
	w, _ := e.placeOrder(t, key, "api-nofund-1", true, apiExecPrice, 100, 1)
	if w.Code != http.StatusForbidden {
		t.Fatalf("want 403 for insufficient margin, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestAPI_FullFillThroughHTTP(t *testing.T) {
	e := newAPIWriteEnv(t)
	makerKey, takerKey := apiKey(t), apiKey(t)
	e.fund(t, apiMaker(t, makerKey), apiExecFund)
	e.fund(t, apiMaker(t, takerKey), apiExecFund)
	if w, _ := e.placeOrder(t, makerKey, "api-full-maker", false, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("maker place %d body=%s", w.Code, w.Body.String())
	}
	w, _ := e.placeOrder(t, takerKey, "api-full-taker", true, apiExecPrice, 100, 1)
	if w.Code != http.StatusOK {
		t.Fatalf("taker place %d body=%s", w.Code, w.Body.String())
	}
	var res types.OrderResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Status != "FILLED" || len(res.Fills) != 1 {
		t.Fatalf("taker must be FILLED with 1 fill, got %+v", res)
	}
}

func TestAPI_PartialFillThroughHTTP(t *testing.T) {
	e := newAPIWriteEnv(t)
	makerKey, takerKey := apiKey(t), apiKey(t)
	e.fund(t, apiMaker(t, makerKey), apiExecFund)
	e.fund(t, apiMaker(t, takerKey), apiExecFund)
	if w, _ := e.placeOrder(t, makerKey, "api-part-maker", false, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("maker place %d", w.Code)
	}
	w, _ := e.placeOrder(t, takerKey, "api-part-taker", true, apiExecPrice, 40, 1)
	if w.Code != http.StatusOK {
		t.Fatalf("taker place %d body=%s", w.Code, w.Body.String())
	}
	var res types.OrderResult
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Status != "FILLED" || len(res.Fills) != 1 {
		t.Fatalf("taker 40/40 must be FILLED, got %+v", res)
	}
	// maker 应变为 PARTIAL。
	got := e.getOrder(t, "api-part-maker", apiMaker(t, makerKey).Hex())
	if got.Code != http.StatusOK {
		t.Fatalf("get maker %d body=%s", got.Code, got.Body.String())
	}
	var view types.OrderView
	_ = json.Unmarshal(got.Body.Bytes(), &view)
	if view.Status != "PARTIAL" || view.FilledQty != "40" {
		t.Fatalf("maker must be PARTIAL 40, got %+v", view)
	}
}

func TestAPI_CancelThroughHTTP(t *testing.T) {
	e := newAPIWriteEnv(t)
	key := apiKey(t)
	maker := apiMaker(t, key)
	e.fund(t, maker, apiExecFund)
	if w, _ := e.placeOrder(t, key, "api-cancel-1", true, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("place %d", w.Code)
	}
	w := e.cancelOrder(t, key, "api-cancel-1")
	if w.Code != http.StatusOK {
		t.Fatalf("cancel %d body=%s", w.Code, w.Body.String())
	}
	got := e.getOrder(t, "api-cancel-1", maker.Hex())
	if got.Code != http.StatusOK {
		t.Fatalf("get after cancel %d", got.Code)
	}
	var view types.OrderView
	_ = json.Unmarshal(got.Body.Bytes(), &view)
	if view.Status != "CANCELLED" {
		t.Fatalf("order must be CANCELLED, got %s", view.Status)
	}
}

func TestAPI_CancelFilledRejected(t *testing.T) {
	e := newAPIWriteEnv(t)
	makerKey, takerKey := apiKey(t), apiKey(t)
	e.fund(t, apiMaker(t, makerKey), apiExecFund)
	e.fund(t, apiMaker(t, takerKey), apiExecFund)
	if w, _ := e.placeOrder(t, makerKey, "api-cf-maker", false, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("maker place %d", w.Code)
	}
	if w, _ := e.placeOrder(t, takerKey, "api-cf-taker", true, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("taker place %d", w.Code)
	}
	w := e.cancelOrder(t, makerKey, "api-cf-maker")
	if w.Code != http.StatusConflict {
		t.Fatalf("cancel filled must be 409, got %d body=%s", w.Code, w.Body.String())
	}
}

func TestAPI_UserIsolation(t *testing.T) {
	e := newAPIWriteEnv(t)
	ownerKey, otherKey := apiKey(t), apiKey(t)
	owner, other := apiMaker(t, ownerKey), apiMaker(t, otherKey)
	e.fund(t, owner, apiExecFund)
	e.fund(t, other, apiExecFund)
	if w, _ := e.placeOrder(t, ownerKey, "api-iso-1", true, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("owner place %d", w.Code)
	}
	// 他人撤单必须 404，且不泄露订单。
	if w := e.cancelOrder(t, otherKey, "api-iso-1"); w.Code != http.StatusNotFound {
		t.Fatalf("other user cancel must be 404, got %d body=%s", w.Code, w.Body.String())
	}
	// 他人查询必须 404。
	if w := e.getOrder(t, "api-iso-1", other.Hex()); w.Code != http.StatusNotFound {
		t.Fatalf("other user get must be 404, got %d", w.Code)
	}
	// 原 owner 仍可见。
	if w := e.getOrder(t, "api-iso-1", owner.Hex()); w.Code != http.StatusOK {
		t.Fatalf("owner get must be 200, got %d", w.Code)
	}
}

func TestAPI_QueryFills(t *testing.T) {
	e := newAPIWriteEnv(t)
	makerKey, takerKey := apiKey(t), apiKey(t)
	taker := apiMaker(t, takerKey)
	e.fund(t, apiMaker(t, makerKey), apiExecFund)
	e.fund(t, taker, apiExecFund)
	if w, _ := e.placeOrder(t, makerKey, "api-fills-maker", false, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("maker place %d", w.Code)
	}
	if w, _ := e.placeOrder(t, takerKey, "api-fills-taker", true, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("taker place %d", w.Code)
	}
	w := e.getFills(t, taker.Hex())
	if w.Code != http.StatusOK {
		t.Fatalf("get fills %d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Fills []types.FillView `json:"fills"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode fills: %v", err)
	}
	if len(resp.Fills) != 1 {
		t.Fatalf("taker must have 1 fill, got %d", len(resp.Fills))
	}
}

// TestAPI_NoOrphanPositionFillApplied 验证 API 测试写入流程不会制造新的孤儿投影记录：
// 每一条 position_fill_applied 都必须能对应到仍然存在的 fills 行，且不得存在指向已删除 Fill 的孤立记录。
func TestAPI_NoOrphanPositionFillApplied(t *testing.T) {
	e := newAPIWriteEnv(t)
	makerKey, takerKey := apiKey(t), apiKey(t)
	e.fund(t, apiMaker(t, makerKey), apiExecFund)
	e.fund(t, apiMaker(t, takerKey), apiExecFund)
	if w, _ := e.placeOrder(t, makerKey, "api-orphan-m", false, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("maker place %d body=%s", w.Code, w.Body.String())
	}
	if w, _ := e.placeOrder(t, takerKey, "api-orphan-t", true, apiExecPrice, 100, 1); w.Code != http.StatusOK {
		t.Fatalf("taker place %d body=%s", w.Code, w.Body.String())
	}

	// 全局孤儿检查：任何 position_fill_applied 记录都必须有对应的 fills 行存在。
	var orphan int
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM position_fill_applied a WHERE NOT EXISTS (SELECT 1 FROM fills f WHERE f.id = a.fill_id)`).Scan(&orphan); err != nil {
		t.Fatalf("orphan query: %v", err)
	}
	if orphan != 0 {
		t.Fatalf("position_fill_applied must have no orphan rows, got %d", orphan)
	}

	// margin_reservations 若指向 api-% 订单，则该订单必须仍存在（不得留下孤儿预留）。
	var orphanReserve int
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM margin_reservations mr WHERE mr.order_id LIKE 'api-%' AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.id = mr.order_id)`).Scan(&orphanReserve); err != nil {
		t.Fatalf("orphan reservation query: %v", err)
	}
	if orphanReserve != 0 {
		t.Fatalf("margin_reservations must not be orphaned for api-%% namespace, got %d", orphanReserve)
	}
}
