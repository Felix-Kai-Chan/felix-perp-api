package service

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/types"
)

const formalTestDatabase = "felix_perp_test"

// formalPGEnv 是正式 Service 的真实 PostgreSQL 测试环境。
// 只连接 TEST_DATABASE_URL 显式指定的数据库，并硬校验 current_database()。
type formalPGEnv struct {
	db      *sql.DB
	prefix  string
	query   *OrderQueryService
	repo    OrderRepository
	baseURL string
}

func newFormalPGEnv(t *testing.T) *formalPGEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping formal service PostgreSQL integration test")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	db.SetMaxOpenConns(10)
	ctx := context.Background()
	var name string
	if err := db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		db.Close()
		t.Fatalf("query current_database: %v", err)
	}
	if name != formalTestDatabase {
		db.Close()
		t.Fatalf("refusing to run: connected database %q is not %q", name, formalTestDatabase)
	}

	prefix := "formal-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-"
	env := &formalPGEnv{db: db, prefix: prefix, query: NewOrderQueryService(db), repo: NewPGOrderRepository(db), baseURL: dsn}
	t.Cleanup(func() {
		cleanupFormalNamespace(t, db, prefix)
		db.Close()
	})
	return env
}

func (e *formalPGEnv) id(suffix string) string { return e.prefix + suffix }

// cleanupFormalNamespace 只删除本次测试命名空间内的行，不做业务表清空。
func cleanupFormalNamespace(t *testing.T, db *sql.DB, prefix string) {
	t.Helper()
	ctx := context.Background()
	like := prefix + "%"
	if _, err := db.ExecContext(ctx, `DELETE FROM position_fill_applied WHERE fill_id IN (
		SELECT id FROM fills WHERE maker_order_id LIKE $1 OR taker_order_id LIKE $1)`, like); err != nil {
		t.Logf("cleanup position_fill_applied: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM fills WHERE maker_order_id LIKE $1 OR taker_order_id LIKE $1`, like); err != nil {
		t.Logf("cleanup fills: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM order_signatures WHERE id LIKE $1`, like); err != nil {
		t.Logf("cleanup order_signatures: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM orders WHERE id LIKE $1`, like); err != nil {
		t.Logf("cleanup orders: %v", err)
	}
}

func (e *formalPGEnv) orderRow(t *testing.T, id string) (status, filledQty, userAddr, side, price, qty string, originalQty string, expiry int64, ok bool) {
	t.Helper()
	err := e.db.QueryRowContext(context.Background(), `
		SELECT status, filled_qty::text, user_addr, side, price::text, qty::text,
		       COALESCE(original_qty, qty)::text, expiry
		FROM orders WHERE id=$1`, id).
		Scan(&status, &filledQty, &userAddr, &side, &price, &qty, &originalQty, &expiry)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", "", "", "", "", 0, false
	}
	if err != nil {
		t.Fatalf("read order row %s: %v", id, err)
	}
	return status, filledQty, userAddr, side, price, qty, originalQty, expiry, true
}

func (e *formalPGEnv) countRows(t *testing.T, table, column, id string) int {
	t.Helper()
	var n int
	q := "SELECT count(*) FROM " + table + " WHERE " + column + "=$1"
	if err := e.db.QueryRowContext(context.Background(), q, id).Scan(&n); err != nil {
		t.Fatalf("count %s %s: %v", table, id, err)
	}
	return n
}

func TestOrderEntryPG_ClaimPersistsOrderAndSignature(t *testing.T) {
	env := newFormalPGEnv(t)
	key := formalKey(t)
	id := env.id("claim-1")
	req := formalSignedRequest(t, key, id, true, formalTestPrice, 10, 1)

	exec := &recordingExecutor{}
	entry := NewOrderEntry(formalVerifier(), env.repo, env.query, exec, nil, nil, nil)
	res, err := entry.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatalf("place order: %v", err)
	}
	if res.Status != "OPEN" || res.ClientOrderID != id {
		t.Fatalf("unexpected result: %+v", res)
	}
	if exec.calls != 1 {
		t.Fatalf("new claim must reach the execution stage once, got %d", exec.calls)
	}

	status, filled, user, side, price, qty, original, expiry, ok := env.orderRow(t, id)
	if !ok {
		t.Fatal("claim must persist an orders row")
	}
	if status != "OPEN" || filled != "0" {
		t.Fatalf("order row: want OPEN/0, got %s/%s", status, filled)
	}
	if side != "buy" || !strings.EqualFold(user, req.Maker) {
		t.Fatalf("order row identity: want buy/%s, got %s/%s", req.Maker, side, user)
	}
	if price != req.Price || qty != req.Qty || original != req.Qty || expiry != req.Expiry {
		t.Fatalf("order row terms mismatch: %s/%s/%s/%d", price, qty, original, expiry)
	}

	var maker, sigNonce, sigPrice, sigQty string
	var isLong bool
	var sigExpiry int64
	if err := env.db.QueryRowContext(context.Background(), `
		SELECT maker, nonce, price, qty, is_long, expiry FROM order_signatures WHERE id=$1`, id).
		Scan(&maker, &sigNonce, &sigPrice, &sigQty, &isLong, &sigExpiry); err != nil {
		t.Fatalf("claim must persist the signature row: %v", err)
	}
	if !strings.EqualFold(maker, req.Maker) || !isLong {
		t.Fatalf("signature identity mismatch: %s/%v", maker, isLong)
	}
	if sigNonce != req.Nonce || sigPrice != req.Price || sigQty != req.Qty || sigExpiry != req.Expiry {
		t.Fatalf("signature terms mismatch: %s/%s/%s/%d", sigNonce, sigPrice, sigQty, sigExpiry)
	}
}

func TestOrderEntryPG_DuplicateSameRequestIsIdempotent(t *testing.T) {
	env := newFormalPGEnv(t)
	key := formalKey(t)
	id := env.id("dup-1")
	req := formalSignedRequest(t, key, id, true, formalTestPrice, 10, 1)

	exec := &recordingExecutor{}
	entry := NewOrderEntry(formalVerifier(), env.repo, env.query, exec, nil, nil, nil)
	first, err := entry.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatalf("first place: %v", err)
	}
	second, err := entry.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatalf("duplicate same params must not error: %v", err)
	}
	if first.Status != second.Status || second.ClientOrderID != id {
		t.Fatalf("duplicate result mismatch: first=%+v second=%+v", first, second)
	}
	if exec.calls != 1 {
		t.Fatalf("duplicate request must not re-execute: calls=%d", exec.calls)
	}
	if n := env.countRows(t, "orders", "id", id); n != 1 {
		t.Fatalf("want exactly 1 order row, got %d", n)
	}
	if n := env.countRows(t, "order_signatures", "id", id); n != 1 {
		t.Fatalf("want exactly 1 signature row, got %d", n)
	}
}

func TestOrderEntryPG_RestartKeepsIdempotency(t *testing.T) {
	env := newFormalPGEnv(t)
	key := formalKey(t)
	id := env.id("restart-1")
	req := formalSignedRequest(t, key, id, true, formalTestPrice, 10, 1)

	exec := &recordingExecutor{}
	first := NewOrderEntry(formalVerifier(), env.repo, env.query, exec, nil, nil, nil)
	if _, err := first.PlaceOrder(context.Background(), req); err != nil {
		t.Fatalf("first place: %v", err)
	}

	// 模拟进程重启：全新仓储 / 全新入口 / 全新连接池，只依赖数据库状态。
	restartDB, err := sql.Open("pgx", env.baseURL)
	if err != nil {
		t.Fatalf("open second connection: %v", err)
	}
	defer restartDB.Close()
	exec2 := &recordingExecutor{}
	second := NewOrderEntry(formalVerifier(), NewPGOrderRepository(restartDB), NewOrderQueryService(restartDB), exec2, nil, nil, nil)

	res, err := second.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatalf("restart duplicate must be idempotent: %v", err)
	}
	if res.Status != "OPEN" || exec2.calls != 0 {
		t.Fatalf("restart duplicate must not re-execute: status=%s calls=%d", res.Status, exec2.calls)
	}
}

func TestOrderEntryPG_ConflictDifferentTerms(t *testing.T) {
	env := newFormalPGEnv(t)
	key := formalKey(t)
	id := env.id("conflict-1")
	entry := NewOrderEntry(formalVerifier(), env.repo, env.query, &recordingExecutor{}, nil, nil, nil)

	if _, err := entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, formalTestPrice, 10, 1)); err != nil {
		t.Fatalf("first place: %v", err)
	}
	// 同 ID、同用户、不同 qty。
	_, err := entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, formalTestPrice, 20, 2))
	if !errors.Is(err, ErrOrderIDConflict) {
		t.Fatalf("different qty: want ErrOrderIDConflict, got %v", err)
	}
	// 同 ID、同参数、不同签名 nonce 属于不同签名订单。
	_, err = entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, formalTestPrice, 10, 7))
	if !errors.Is(err, ErrOrderIDConflict) {
		t.Fatalf("different nonce: want ErrOrderIDConflict, got %v", err)
	}
	// 同 ID、不同用户。
	otherKey := formalKey(t)
	_, err = entry.PlaceOrder(context.Background(), formalSignedRequest(t, otherKey, id, true, formalTestPrice, 10, 1))
	if !errors.Is(err, ErrOrderIDConflict) {
		t.Fatalf("different user: want ErrOrderIDConflict, got %v", err)
	}
}

func TestOrderEntryPG_ConcurrentClaimsCreateSingleOrder(t *testing.T) {
	env := newFormalPGEnv(t)
	key := formalKey(t)
	id := env.id("concurrent-1")
	req := formalSignedRequest(t, key, id, true, formalTestPrice, 10, 1)

	exec := newCountingExecutor()
	entry := NewOrderEntry(formalVerifier(), env.repo, env.query, exec, nil, nil, nil)

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	results := make([]*types.OrderResult, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], errs[i] = entry.PlaceOrder(context.Background(), req)
		}(i)
	}
	wg.Wait()

	claimedOK := 0
	for i := 0; i < n; i++ {
		switch {
		case errs[i] == nil:
			claimedOK++
			if results[i] == nil || results[i].Status != "OPEN" {
				t.Fatalf("goroutine %d returned bad result %+v", i, results[i])
			}
		case errors.Is(errs[i], ErrOrderStateUnavailable):
			// claim 冲突后订单行暂不可见：允许可重试错误，但不得重建订单。
		default:
			t.Fatalf("goroutine %d unexpected error: %v", i, errs[i])
		}
	}
	if claimedOK == 0 {
		t.Fatal("at least one request must succeed")
	}
	if exec.calls != 1 {
		t.Fatalf("concurrent duplicate must execute exactly once, got %d", exec.calls)
	}
	if c := env.countRows(t, "orders", "id", id); c != 1 {
		t.Fatalf("want exactly 1 order row, got %d", c)
	}
	if c := env.countRows(t, "order_signatures", "id", id); c != 1 {
		t.Fatalf("want exactly 1 signature row, got %d", c)
	}
}

func TestOrderEntryPG_ExecutionNotReadyLeavesNoState(t *testing.T) {
	env := newFormalPGEnv(t)
	key := formalKey(t)
	id := env.id("noready-1")
	req := formalSignedRequest(t, key, id, true, formalTestPrice, 10, 1)

	entry := NewOrderEntry(formalVerifier(), env.repo, env.query, nil, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrExecutionNotReady) {
		t.Fatalf("want ErrExecutionNotReady, got %v", err)
	}
	if c := env.countRows(t, "orders", "id", id); c != 0 {
		t.Fatalf("rolled back claim must leave no order row, got %d", c)
	}
	if c := env.countRows(t, "order_signatures", "id", id); c != 0 {
		t.Fatalf("rolled back claim must leave no signature row, got %d", c)
	}

	// 执行阶段就绪后，同一订单 ID 必须可以重新下单。
	exec := &recordingExecutor{}
	ready := NewOrderEntry(formalVerifier(), env.repo, env.query, exec, nil, nil, nil)
	res, err := ready.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatalf("retry after rollback: %v", err)
	}
	if res.Status != "OPEN" || exec.calls != 1 {
		t.Fatalf("retry must claim and execute once: %+v calls=%d", res, exec.calls)
	}
}

// TestOrderEntryPG_TamperedTIFIsRejected：TIF 已纳入 EIP-712 签名载荷，签名后改写 TIF
// 会导致验签失败，不留下订单或签名记录。
func TestOrderEntryPG_TamperedTIFIsRejected(t *testing.T) {
	env := newFormalPGEnv(t)
	key := formalKey(t)
	id := env.id("ioc-1")
	// 先按 GTC 签名，再把请求 TIF 改成 IOC：摘要已被篡改，验签必须拒绝。
	req := formalSignedRequest(t, key, id, true, formalTestPrice, 10, 1)
	req.TimeInForce = "IOC"

	exec := &recordingExecutor{}
	entry := NewOrderEntry(formalVerifier(), env.repo, env.query, exec, nil, nil, nil)
	if _, err := entry.PlaceOrder(context.Background(), req); !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("want ErrSignatureInvalid for tampered TIF, got %v", err)
	}
	if c := env.countRows(t, "orders", "id", id); c != 0 {
		t.Fatalf("tampered TIF must not create order rows, got %d", c)
	}
	if c := env.countRows(t, "order_signatures", "id", id); c != 0 {
		t.Fatalf("tampered TIF must not create signature rows, got %d", c)
	}
	if exec.calls != 0 {
		t.Fatalf("tampered TIF must not execute, got %d", exec.calls)
	}
}

func TestOrderEntryPG_HealsMissingSignatureOnDuplicate(t *testing.T) {
	env := newFormalPGEnv(t)
	key := formalKey(t)
	id := env.id("heal-1")
	req := formalSignedRequest(t, key, id, true, formalTestPrice, 10, 1)

	// 模拟历史订单：orders 行存在但没有签名记录。
	ctx := context.Background()
	if _, err := env.db.ExecContext(ctx, `
		INSERT INTO orders (id, user_addr, side, price, qty, status, expiry, original_qty, filled_qty)
		VALUES ($1,$2,'buy',$3,$4,'OPEN',$5,$4,0)`,
		id, req.Maker, req.Price, req.Qty, req.Expiry); err != nil {
		t.Fatalf("seed legacy order: %v", err)
	}

	exec := &recordingExecutor{}
	entry := NewOrderEntry(formalVerifier(), env.repo, env.query, exec, nil, nil, nil)
	res, err := entry.PlaceOrder(ctx, req)
	if err != nil {
		t.Fatalf("duplicate must heal signature: %v", err)
	}
	if res.Status != "OPEN" || exec.calls != 0 {
		t.Fatalf("heal must be idempotent: %+v calls=%d", res, exec.calls)
	}
	if c := env.countRows(t, "order_signatures", "id", id); c != 1 {
		t.Fatalf("missing signature must be written exactly once, got %d", c)
	}
	if c := env.countRows(t, "orders", "id", id); c != 1 {
		t.Fatalf("order row count must stay 1, got %d", c)
	}
}

func TestOrderEntryPG_ReleaseClaimKeepsMatchedOrders(t *testing.T) {
	env := newFormalPGEnv(t)
	ctx := context.Background()
	makerID := env.id("rel-maker")
	takerID := env.id("rel-taker")

	if _, err := env.db.ExecContext(ctx, `
		INSERT INTO orders (id, user_addr, side, price, qty, status, expiry, original_qty, filled_qty)
		VALUES ($1,$2,'sell',$3,10,'FILLED',$4,10,10)`,
		makerID, "0x1111111111111111111111111111111111111111", strconv.FormatInt(formalTestPrice, 10), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatalf("seed maker: %v", err)
	}
	if _, err := env.db.ExecContext(ctx, `
		INSERT INTO fills (maker_order_id, taker_order_id, price, qty, maker_user, taker_user, symbol, price_scale, fill_event_id)
		VALUES ($1,$2,$3,'10','0x1111111111111111111111111111111111111111','0x2222222222222222222222222222222222222222','BTC-PERP',100000000,$4)`,
		makerID, takerID, strconv.FormatInt(formalTestPrice, 10), env.id("fill-event-1")); err != nil {
		t.Fatalf("seed fill: %v", err)
	}

	released, err := env.repo.ReleaseClaim(ctx, makerID)
	if err != nil {
		t.Fatalf("release claim: %v", err)
	}
	if released {
		t.Fatal("matched order must never be released")
	}
	if c := env.countRows(t, "orders", "id", makerID); c != 1 {
		t.Fatalf("matched order row must stay, got %d", c)
	}
}

type countingExecutor struct {
	mu    sync.Mutex
	calls int
}

func newCountingExecutor() *countingExecutor { return &countingExecutor{} }

func (e *countingExecutor) Execute(ctx context.Context, o *ClaimedOrder) (*types.OrderResult, error) {
	e.mu.Lock()
	e.calls++
	e.mu.Unlock()
	return &types.OrderResult{ClientOrderID: o.ID, Status: "OPEN"}, nil
}
