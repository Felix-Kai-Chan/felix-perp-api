package service

import (
	"context"
	"crypto/ecdsa"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/config"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	obtypes "github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/types"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const execTestPrice int64 = 10_000_000_000_000
const execTestFund int64 = 1_000_000_000_000_000_000

// execEnv 是真实 Margin + Matcher + Store + PostgreSQL 的执行环境。
// 只连接 TEST_DATABASE_URL 指定的库，并硬校验 current_database()；不执行任何迁移。
type execEnv struct {
	entry  *OrderEntry
	mgr    *margin.Manager
	st     *store.Store
	ob     *book.Orderbook
	db     *sql.DB
	prefix string
	cfg    *config.Config
}

func newExecEnv(t *testing.T) *execEnv {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set; skipping formal execution PostgreSQL integration test")
	}
	ctx := context.Background()
	cfg := &config.Config{
		SQLite:   config.SQLiteConfig{Path: t.TempDir() + "/events.db"},
		Postgres: config.PostgresConfig{DSN: dsn},
		Redis: config.RedisConfig{
			Addr:        "localhost:6379",
			DB:          15,
			SnapshotKey: fmt.Sprintf("felix:formal-exec:%d", time.Now().UnixNano()),
		},
		Snapshot: config.SnapshotConfig{IntervalSeconds: 3600, EveryNEvents: 1000000},
	}
	ob := book.NewOrderbook()
	st, err := store.New(ctx, cfg, ob)
	if err != nil {
		t.Fatalf("store.New: %v (redis on localhost:6379 must be reachable)", err)
	}
	var dbName string
	if err := st.DB().QueryRowContext(ctx, `SELECT current_database()`).Scan(&dbName); err != nil {
		st.Close()
		t.Fatalf("current_database: %v", err)
	}
	if dbName != serviceTestDatabase {
		st.Close()
		t.Fatalf("refusing to run: connected database %q is not %q", dbName, serviceTestDatabase)
	}
	if err := ensureExecSchema(ctx, st.DB()); err != nil {
		st.Close()
		t.Fatalf("required schema missing (tests must not run migrations): %v", err)
	}
	mgr, err := margin.New(dsn)
	if err != nil {
		st.Close()
		t.Fatalf("margin.New: %v", err)
	}
	m := matcher.NewMatcher(ob)
	m.SetStore(st)
	entry := NewProductionOrderEntry(formalVerifier(), NewPGOrderRepository(st.DB()), NewOrderQueryService(st.DB()), mgr, m, st, ob)
	prefix := fmt.Sprintf("f2-%d-", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanupExecNamespace(t, st.DB(), prefix)
		mgr.Close()
		st.Close()
	})
	return &execEnv{entry: entry, mgr: mgr, st: st, ob: ob, db: st.DB(), prefix: prefix, cfg: cfg}
}

// ensureExecSchema 只校验本批次依赖的表存在；缺失即报告缺项，不在测试中执行迁移。
func ensureExecSchema(ctx context.Context, db *sql.DB) error {
	for _, table := range []string{"orders", "order_signatures", "fills", "positions", "position_fill_applied", "outbox_events", "margin_reservations", "margin_ledger"} {
		var exists bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_tables WHERE schemaname=current_schema() AND tablename=$1)`, table).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			return fmt.Errorf("missing table %q", table)
		}
	}
	return nil
}

// cleanupExecNamespace 只删除本次测试命名空间内的行，不做全表清空。
// position_fill_applied 与 positions 必须在 fills 之前删除（位置清理需借助 fills 识别测试用户）。
// positions 仅删除「本命名空间 fills 涉及、且无其它命名空间 fills/orders 支撑」的用户持仓。
func cleanupExecNamespace(t *testing.T, db *sql.DB, prefix string) {
	t.Helper()
	ctx := context.Background()
	like := prefix + "%"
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
		if _, err := db.ExecContext(ctx, q, like); err != nil {
			t.Logf("namespace cleanup: %v", err)
		}
	}
}

func (e *execEnv) id(name string) string { return e.prefix + name }

func (e *execEnv) fund(t *testing.T, addr common.Address, amount int64) {
	t.Helper()
	if err := e.mgr.Deposit(context.Background(), addr.Hex(), big.NewInt(amount), "f2-deposit:"+e.prefix+addr.Hex()); err != nil {
		t.Fatalf("deposit: %v", err)
	}
}

func (e *execEnv) balance(t *testing.T, addr common.Address) margin.Account {
	t.Helper()
	acc, err := e.mgr.Balance(context.Background(), addr.Hex())
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	return acc
}

func (e *execEnv) orderRow(t *testing.T, id string) (status, filled, original string) {
	t.Helper()
	if err := e.db.QueryRowContext(context.Background(), `SELECT status, filled_qty::text, COALESCE(original_qty,qty)::text FROM orders WHERE id=$1`, id).Scan(&status, &filled, &original); err != nil {
		t.Fatalf("order row %s: %v", id, err)
	}
	return
}

func (e *execEnv) fillCount(t *testing.T, orderID string) int {
	t.Helper()
	var n int
	if err := e.db.QueryRowContext(context.Background(), `SELECT count(*) FROM fills WHERE maker_order_id=$1 OR taker_order_id=$1`, orderID).Scan(&n); err != nil {
		t.Fatalf("fill count: %v", err)
	}
	return n
}

func (e *execEnv) orderIDExists(t *testing.T, id string) bool {
	t.Helper()
	var n int
	if err := e.db.QueryRowContext(context.Background(), `SELECT count(*) FROM orders WHERE id=$1`, id).Scan(&n); err != nil {
		t.Fatalf("order exists: %v", err)
	}
	return n > 0
}

func execAddr(key *ecdsa.PrivateKey) common.Address { return crypto.PubkeyToAddress(key.PublicKey) }

func TestFormalExecPG_GTCNoLiquidityReservesAndRests(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	id := e.id("rest")
	e.fund(t, addr, execTestFund)

	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 100, 1))
	if err != nil {
		t.Fatalf("place order: %v", err)
	}
	if res.Status != "OPEN" || !res.EnteredBook || res.RemainingQty != "100" || len(res.Fills) != 0 {
		t.Fatalf("GTC rest result wrong: %+v", res)
	}
	if _, ok := e.ob.GetOrder(id); !ok {
		t.Fatal("GTC remainder must rest in orderbook")
	}
	var reservationCount int
	if err := e.db.QueryRowContext(context.Background(), `SELECT count(*) FROM margin_reservations WHERE order_id=$1`, id).Scan(&reservationCount); err != nil || reservationCount != 1 {
		t.Fatalf("reserve rows=%d err=%v", reservationCount, err)
	}
	want := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))
	if acc := e.balance(t, addr); acc.OrderReserved.Cmp(want) != 0 {
		t.Fatalf("orderReserved=%s want=%s", acc.OrderReserved, want)
	}
	status, filled, original := e.orderRow(t, id)
	if status != "OPEN" || filled != "0" || original != "100" {
		t.Fatalf("order row status=%s filled=%s original=%s", status, filled, original)
	}
}

func TestFormalExecPG_FullFillPersistsFillAndMigratesMargin(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	maker, taker := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, maker, execTestFund)
	e.fund(t, taker, execTestFund)
	makerID, takerID := e.id("full-maker"), e.id("full-taker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 1))
	if err != nil {
		t.Fatalf("taker place: %v", err)
	}
	if res.Status != "FILLED" || !res.FullyFilled || len(res.Fills) != 1 || res.Fills[0].FillID <= 0 {
		t.Fatalf("full fill result wrong: %+v", res)
	}
	if e.fillCount(t, takerID) != 1 {
		t.Fatal("fill must be persisted exactly once")
	}
	if _, ok := e.ob.GetOrder(makerID); ok {
		t.Fatal("fully consumed maker must leave the book")
	}
	if _, ok := e.ob.GetOrder(takerID); ok {
		t.Fatal("fully filled taker must not rest")
	}
	status, filled, original := e.orderRow(t, takerID)
	if status != "FILLED" || filled != "100" || original != "100" {
		t.Fatalf("taker row status=%s filled=%s original=%s", status, filled, original)
	}
	want := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))
	for name, addr := range map[string]common.Address{"maker": maker, "taker": taker} {
		acc := e.balance(t, addr)
		if acc.OrderReserved.Sign() != 0 {
			t.Fatalf("%s orderReserved must be 0 after fill, got %s", name, acc.OrderReserved)
		}
		if acc.PositionReserved.Cmp(want) != 0 {
			t.Fatalf("%s positionReserved=%s want=%s", name, acc.PositionReserved, want)
		}
	}
}

func TestFormalExecPG_PartialFillKeepsRemainder(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	maker, taker := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, maker, execTestFund)
	e.fund(t, taker, execTestFund)
	makerID, takerID := e.id("part-maker"), e.id("part-taker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker place: %v", err)
	}
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 50, 1))
	if err != nil {
		t.Fatalf("taker place: %v", err)
	}
	if res.Status != "FILLED" || len(res.Fills) != 1 {
		t.Fatalf("taker should be fully filled: %+v", res)
	}
	status, filled, original := e.orderRow(t, makerID)
	if status != "PARTIAL" || filled != "50" || original != "100" {
		t.Fatalf("maker row status=%s filled=%s original=%s", status, filled, original)
	}
	rested, ok := e.ob.GetOrder(makerID)
	if !ok || rested.Qty.String() != "50" {
		t.Fatalf("maker remainder must rest with qty 50, got %+v present=%v", rested, ok)
	}
}

func TestFormalExecPG_MultipleCounterparties(t *testing.T) {
	e := newExecEnv(t)
	key1, key2, takerKey := formalKey(t), formalKey(t), formalKey(t)
	for _, k := range []*ecdsa.PrivateKey{key1, key2, takerKey} {
		e.fund(t, execAddr(k), execTestFund)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key1, e.id("mk1"), false, execTestPrice, 30, 1)); err != nil {
		t.Fatalf("maker1: %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key2, e.id("mk2"), false, execTestPrice, 30, 1)); err != nil {
		t.Fatalf("maker2: %v", err)
	}
	takerID := e.id("multi-taker")
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 1))
	if err != nil {
		t.Fatalf("taker: %v", err)
	}
	if res.Status != "PARTIAL" || len(res.Fills) != 2 || res.FilledQty != "60" || res.RemainingQty != "40" || !res.EnteredBook {
		t.Fatalf("multi-maker result wrong: %+v", res)
	}
	if e.fillCount(t, takerID) != 2 {
		t.Fatalf("expected 2 persisted fills, got %d", e.fillCount(t, takerID))
	}
	if rested, ok := e.ob.GetOrder(takerID); !ok || rested.Qty.String() != "40" {
		t.Fatalf("taker remainder must rest 40, got %+v present=%v", rested, ok)
	}
}

func TestFormalExecPG_STPCancelsRemainderOnly(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	makerID, takerID := e.id("stp-maker"), e.id("stp-taker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, takerID, true, execTestPrice, 100, 2))
	if err != nil {
		t.Fatalf("taker: %v", err)
	}
	if res.Status != "CANCELLED" || !res.StoppedBySTP || len(res.Fills) != 0 || res.EnteredBook {
		t.Fatalf("STP result wrong: %+v", res)
	}
	if _, ok := e.ob.GetOrder(takerID); ok {
		t.Fatal("STP taker must not rest")
	}
	if _, ok := e.ob.GetOrder(makerID); !ok {
		t.Fatal("self maker must remain")
	}
	status, _, _ := e.orderRow(t, takerID)
	if status != "CANCELLED" {
		t.Fatalf("STP taker row must be CANCELLED, got %s", status)
	}
	// 仅 maker 的冻结仍在；taker 的冻结已释放。
	want := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))
	if acc := e.balance(t, addr); acc.OrderReserved.Cmp(want) != 0 {
		t.Fatalf("orderReserved=%s want only maker reservation=%s", acc.OrderReserved, want)
	}
	if st, reserved := e.reservationStatus(t, takerID); st != "CLOSED" || reserved != "0" {
		t.Fatalf("STP taker reservation must be CLOSED/0, got %s/%s", st, reserved)
	}

	// Simulate a process restart with a fresh Store, orderbook and Margin manager.
	restartedBook := book.NewOrderbook()
	restartedStore, err := store.New(context.Background(), e.cfg, restartedBook)
	if err != nil {
		t.Fatalf("restart store: %v", err)
	}
	defer restartedStore.Close()
	if err := restartedStore.RebuildBook(context.Background()); err != nil {
		t.Fatalf("restart rebuild: %v", err)
	}
	restartedMatcher := matcher.NewMatcher(restartedBook)
	restartedMatcher.SetStore(restartedStore)
	restartedMargin, err := margin.New(e.cfg.Postgres.DSN)
	if err != nil {
		t.Fatalf("restart margin: %v", err)
	}
	defer restartedMargin.Close()
	repo := NewPGOrderRepository(restartedStore.DB())
	query := NewOrderQueryService(restartedStore.DB())
	_ = NewProductionOrderEntry(formalVerifier(), repo, query, restartedMargin, restartedMatcher, restartedStore, restartedBook)
	coordinator := NewRecoveryCoordinator(restartedStore.DB(), repo, restartedStore,
		NewCancelPort(restartedStore, restartedBook, repo, restartedMargin), restartedMargin, restartedStore)
	for i := 0; i < 2; i++ {
		report, err := coordinator.Recover(context.Background())
		if err != nil {
			t.Fatalf("restart recovery %d: %v", i+1, err)
		}
		if report.ClaimedOrders != 0 || report.CancelReleasePending != 0 || report.CancelReleaseDone != 0 {
			t.Fatalf("recovery %d must not redo STP terminal work: %+v", i+1, report)
		}
		if _, ok := restartedBook.GetOrder(takerID); ok {
			t.Fatalf("terminal STP taker re-entered book after recovery %d", i+1)
		}
		if _, ok := restartedBook.GetOrder(makerID); !ok {
			t.Fatalf("resting maker missing after recovery %d", i+1)
		}
		if status, _, _ := e.orderRow(t, takerID); status != OrderStatusCancelled {
			t.Fatalf("STP taker status changed after recovery %d: %s", i+1, status)
		}
		if status, reserved := e.reservationStatus(t, takerID); status != "CLOSED" || reserved != "0" {
			t.Fatalf("STP reservation changed after recovery %d: %s/%s", i+1, status, reserved)
		}
		if n := e.releaseLedgerCount(t, takerID); n != 1 {
			t.Fatalf("STP release ledger count after recovery %d: %d", i+1, n)
		}
	}
	if n := e.fillCount(t, takerID); n != 0 {
		t.Fatalf("STP must not create fills, got %d", n)
	}
}

func TestFormalExecPG_FullFillPersistsPositionAndPnL(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	maker, taker := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, maker, execTestFund)
	e.fund(t, taker, execTestFund)
	makerID, takerID := e.id("pnl-maker"), e.id("pnl-taker")
	required := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))
	priceStr := fmt.Sprintf("%d", execTestPrice)

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 2))
	if err != nil {
		t.Fatalf("taker: %v", err)
	}
	if res.Status != "FILLED" || !res.FullyFilled || len(res.Fills) != 1 || res.Fills[0].FillID <= 0 {
		t.Fatalf("full fill result wrong: %+v", res)
	}

	var fillPrice, fillQty, fillMakerOrder, fillTakerOrder, fillMakerUser, fillTakerUser, fillEventID string
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT price::text, qty::text, maker_order_id, taker_order_id, maker_user, taker_user, fill_event_id
		 FROM fills WHERE id=$1`, res.Fills[0].FillID).Scan(
		&fillPrice, &fillQty, &fillMakerOrder, &fillTakerOrder, &fillMakerUser, &fillTakerUser, &fillEventID); err != nil {
		t.Fatalf("fill row: %v", err)
	}
	if fillPrice != priceStr || fillQty != "100" ||
		fillMakerOrder != makerID || fillTakerOrder != takerID ||
		fillMakerUser != maker.Hex() || fillTakerUser != taker.Hex() || fillEventID == "" {
		t.Fatalf("fill fields wrong")
	}
	for _, id := range []string{makerID, takerID} {
		status, filled, original := e.orderRow(t, id)
		if status != OrderStatusFilled || filled != "100" || original != "100" {
			t.Fatalf("order %s status=%s filled=%s original=%s", id, status, filled, original)
		}
	}
	checkPos := func(user common.Address, wantSide, wantQty, wantAvg string) {
		t.Helper()
		var side, qty, avg string
		if err := e.db.QueryRowContext(context.Background(),
			`SELECT side, qty::text, avg_price::text FROM positions WHERE user_addr=$1 AND symbol='BTC-PERP'`, user.Hex()).Scan(
			&side, &qty, &avg); err != nil {
			t.Fatalf("position %s: %v", user.Hex(), err)
		}
		if side != wantSide || qty != wantQty || avg != wantAvg {
			t.Fatalf("position %s side=%s qty=%s avg=%s; want %s/%s/%s", user.Hex(), side, qty, avg, wantSide, wantQty, wantAvg)
		}
	}
	checkPos(maker, "SHORT", "100", priceStr)
	checkPos(taker, "LONG", "100", priceStr)
	for _, addr := range []common.Address{maker, taker} {
		acc := e.balance(t, addr)
		if acc.OrderReserved.Sign() != 0 {
			t.Fatalf("%s orderReserved must be 0 after fill, got %s", addr.Hex(), acc.OrderReserved)
		}
		if acc.PositionReserved.Cmp(required) != 0 {
			t.Fatalf("%s positionReserved=%s want=%s", addr.Hex(), acc.PositionReserved, required)
		}
		if acc.Available.Cmp(new(big.Int).Sub(big.NewInt(execTestFund), required)) != 0 {
			t.Fatalf("%s available wrong: %s", addr.Hex(), acc.Available)
		}
	}
	for _, addr := range []common.Address{maker, taker} {
		var realized string
		if err := e.db.QueryRowContext(context.Background(),
			`SELECT COALESCE(realized_pnl,'0') FROM account_margin WHERE user_addr=$1`, addr.Hex()).Scan(&realized); err != nil {
			t.Fatalf("account margin %s: %v", addr.Hex(), err)
		}
		if realized != "0" {
			t.Fatalf("%s realized_pnl must be 0 on open, got %s", addr.Hex(), realized)
		}
	}
	var kinds []string
	rows, err := e.db.QueryContext(context.Background(),
		`SELECT kind FROM margin_ledger WHERE user_addr=$1 AND order_id=$2 ORDER BY id`, maker.Hex(), makerID)
	if err != nil {
		t.Fatalf("ledger query: %v", err)
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			t.Fatalf("ledger scan: %v", err)
		}
		kinds = append(kinds, k)
	}
	rows.Close()
	if len(kinds) != 2 || kinds[0] != margin.KindReserve || kinds[1] != margin.KindFillToPosition {
		t.Fatalf("maker ledger kinds wrong: %v", kinds)
	}
	var pub interface{}
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT published_at FROM outbox_events WHERE aggregate_id=$1 AND event_type='FILL' ORDER BY id DESC LIMIT 1`, makerID).Scan(&pub); err != nil {
		t.Fatalf("outbox event: %v", err)
	}
	if pub != nil {
		t.Fatalf("outbox event must be unpublished right after commit, got %v", pub)
	}
	// 没有配置 Publisher 时 Worker 不会把事件误标记为已发布（fail-closed）；
	// 真实 Kafka 投递由 orderbook/pkg/store/outbox_pg_test.go 验证。
	runCtx, runCancel := context.WithCancel(context.Background())
	defer runCancel()
	e.st.Run(runCtx)
	time.Sleep(1200 * time.Millisecond) // 至少两个 Worker tick
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT published_at FROM outbox_events WHERE aggregate_id=$1 AND event_type='FILL' ORDER BY id DESC LIMIT 1`, makerID).Scan(&pub); err != nil {
		t.Fatalf("outbox status after no-publisher drain: %v", err)
	}
	if pub != nil {
		t.Fatalf("outbox event must remain unpublished without a publisher, got %v", pub)
	}
	if e.fillCount(t, takerID) != 1 {
		t.Fatalf("outbox delivery must not duplicate fill, got %d", e.fillCount(t, takerID))
	}
}

func TestFormalExecPG_PartialFillPositionsAndMargin(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	maker, taker := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, maker, execTestFund)
	e.fund(t, taker, execTestFund)
	makerID, takerID := e.id("ppos-maker"), e.id("ppos-taker")
	required := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))
	priceStr := fmt.Sprintf("%d", execTestPrice)
	part40 := new(big.Int).Mul(required, big.NewInt(40))
	part40.Div(part40, big.NewInt(100))
	rem60 := new(big.Int).Sub(required, part40)

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 40, 2))
	if err != nil {
		t.Fatalf("taker: %v", err)
	}
	if res.Status != "FILLED" || len(res.Fills) != 1 || res.Fills[0].Qty != "40" {
		t.Fatalf("taker 40 should fully fill: %+v", res)
	}
	status, filled, original := e.orderRow(t, makerID)
	if status != OrderStatusPartial || filled != "40" || original != "100" {
		t.Fatalf("maker PARTIAL 40/100: %s/%s/%s", status, filled, original)
	}
	rested, ok := e.ob.GetOrder(makerID)
	if !ok || rested.Qty.String() != "60" {
		t.Fatalf("maker remainder must rest 60, got %+v present=%v", rested, ok)
	}
	if _, ok := e.ob.GetOrder(takerID); ok {
		t.Fatal("fully filled taker must not rest")
	}
	checkPos := func(user common.Address, wantSide, wantQty string) {
		t.Helper()
		var side, qty, avg string
		if err := e.db.QueryRowContext(context.Background(),
			`SELECT side, qty::text, avg_price::text FROM positions WHERE user_addr=$1 AND symbol='BTC-PERP'`, user.Hex()).Scan(
			&side, &qty, &avg); err != nil {
			t.Fatalf("position %s: %v", user.Hex(), err)
		}
		if side != wantSide || qty != wantQty || avg != priceStr {
			t.Fatalf("position %s side=%s qty=%s avg=%s; want %s/%s/%s", user.Hex(), side, qty, avg, wantSide, wantQty, priceStr)
		}
	}
	checkPos(taker, "LONG", "40")
	checkPos(maker, "SHORT", "40")
	acc := e.balance(t, taker)
	if acc.OrderReserved.Sign() != 0 || acc.PositionReserved.Cmp(part40) != 0 {
		t.Fatalf("taker buckets wrong: orderReserved=%s positionReserved=%s want 0/%s", acc.OrderReserved, acc.PositionReserved, part40)
	}
	if acc.Available.Cmp(new(big.Int).Sub(new(big.Int).Sub(big.NewInt(execTestFund), big.NewInt(0)), part40)) != 0 {
		t.Fatalf("taker available wrong: %s", acc.Available)
	}
	acc = e.balance(t, maker)
	if acc.OrderReserved.Cmp(rem60) != 0 || acc.PositionReserved.Cmp(part40) != 0 {
		t.Fatalf("maker buckets wrong: orderReserved=%s positionReserved=%s want %s/%s", acc.OrderReserved, acc.PositionReserved, rem60, part40)
	}
}

func TestFormalExecPG_ReducePositionRealizesPnL(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	maker, taker := execAddr(makerKey), execAddr(takerKey)
	e.fund(t, maker, execTestFund)
	e.fund(t, taker, execTestFund)
	price1 := int64(10_000_000_000_000)
	price2 := int64(11_000_000_000_000)
	realized := new(big.Int).Sub(big.NewInt(price2), big.NewInt(price1))
	realized.Mul(realized, big.NewInt(100)) // qty=100
	realized.Mul(realized, big.NewInt(100)) // 1e16 -> 账本 1e18

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, e.id("a-long"), true, price1, 100, 1)); err != nil {
		t.Fatalf("a buy: %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, e.id("b-short"), false, price1, 100, 2)); err != nil {
		t.Fatalf("b sell: %v", err)
	}
	if side, qty, ok := positionOf(e, maker.Hex()); !ok || side != "LONG" || qty != "100" {
		t.Fatalf("maker want LONG 100 after open, got %s/%s ok=%v", side, qty, ok)
	}
	if side, qty, ok := positionOf(e, taker.Hex()); !ok || side != "SHORT" || qty != "100" {
		t.Fatalf("taker want SHORT 100 after open, got %s/%s ok=%v", side, qty, ok)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, e.id("a-sell"), false, price2, 100, 3)); err != nil {
		t.Fatalf("a sell: %v", err)
	}
	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, e.id("b-buy"), true, price2, 100, 4)); err != nil {
		t.Fatalf("b buy: %v", err)
	}
	for _, id := range []string{e.id("a-long"), e.id("b-short"), e.id("a-sell"), e.id("b-buy")} {
		status, filled, _ := e.orderRow(t, id)
		if status != OrderStatusFilled || filled != "100" {
			t.Fatalf("order %s expect FILLED 100, got %s/%s", id, status, filled)
		}
	}
	if side, _, ok := positionOf(e, maker.Hex()); ok {
		t.Fatalf("maker position should be closed after reduce, got %s", side)
	}
	if side, _, ok := positionOf(e, taker.Hex()); ok {
		t.Fatalf("taker position should be closed after reduce, got %s", side)
	}
	checkRealizedPnL := func(user common.Address, want string) {
		t.Helper()
		var got string
		if err := e.db.QueryRowContext(context.Background(),
			`SELECT COALESCE(realized_pnl,'0') FROM account_margin WHERE user_addr=$1`, user.Hex()).Scan(&got); err != nil {
			t.Fatalf("realized pnl %s: %v", user.Hex(), err)
		}
		if got != want {
			t.Fatalf("%s realized_pnl=%s want=%s", user.Hex(), got, want)
		}
	}
	checkRealizedPnL(maker, realized.String())
	checkRealizedPnL(taker, new(big.Int).Neg(realized).String())
	var n int
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM fills f JOIN orders o ON o.id=f.taker_order_id WHERE f.price=$1 AND f.qty='100' AND o.id IN ($2,$3)`, fmt.Sprintf("%d", price2), e.id("b-buy"), e.id("a-sell")).Scan(&n); err != nil || n != 1 {
		t.Fatalf("expect 1 fill at price2 qty 100, got %d err=%v", n, err)
	}
}

func positionOf(e *execEnv, user string) (side, qty string, ok bool) {
	var sideText, qtyText string
	err := e.db.QueryRowContext(context.Background(),
		`SELECT side, qty::text FROM positions WHERE user_addr=$1 AND symbol='BTC-PERP'`, user).Scan(&sideText, &qtyText)
	if err != nil {
		return "", "", false
	}
	return sideText, qtyText, true
}

func TestFormalExecPG_QueryReadsAfterExecution(t *testing.T) {
	e := newExecEnv(t)
	makerKey, takerKey := formalKey(t), formalKey(t)
	taker := execAddr(takerKey)
	e.fund(t, execAddr(makerKey), execTestFund)
	e.fund(t, taker, execTestFund)
	makerID, takerID := e.id("q-maker"), e.id("q-taker")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, makerKey, makerID, false, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("maker: %v", err)
	}
	res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, takerKey, takerID, true, execTestPrice, 100, 2))
	if err != nil {
		t.Fatalf("taker: %v", err)
	}
	if res.Status != "FILLED" || len(res.Fills) != 1 {
		t.Fatalf("precondition full fill: %+v err=%v", res, err)
	}

	querySvc := NewOrderQueryService(e.db)
	ctx := context.Background()

	got, err := querySvc.GetOrder(ctx, takerID, taker.Hex())
	if err != nil || got.OrderID != takerID || got.Status != OrderStatusFilled || got.FilledQty != "100" || got.RemainingQty != "0" {
		t.Fatalf("query order after execution: %+v err=%v", got, err)
	}
	if _, err := querySvc.GetOrder(ctx, takerID, execAddr(makerKey).Hex()); !errors.Is(err, ErrOrderNotFound) {
		t.Fatalf("cross-user get: want ErrOrderNotFound, got %v", err)
	}

	fills, _, err := querySvc.ListUserFills(ctx, taker.Hex(), "", "", 10)
	if err != nil || len(fills) != 1 {
		t.Fatalf("query fills after execution: %d err=%v", len(fills), err)
	}
	if fills[0].MakerOrderID != makerID || fills[0].TakerOrderID != takerID || fills[0].FillID <= 0 {
		t.Fatalf("fill view wrong: %+v", fills[0])
	}

	openOrders, _, err := querySvc.ListUserOrders(ctx, taker.Hex(), OrderStatusOpen, "", 0)
	if err != nil || len(openOrders) != 0 {
		t.Fatalf("taker should have no open orders, got %d err=%v", len(openOrders), err)
	}
}

func TestFormalExecPG_ConcurrentSameUserNoOverReserve(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	required := margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))
	e.fund(t, addr, new(big.Int).Mul(required, big.NewInt(2)).Int64())

	const n = 3
	type attempt struct {
		res *types.OrderResult
		err error
	}
	out := make([]attempt, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id := e.id(fmt.Sprintf("conc-%d", i))
			res, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 100, int64(i+1)))
			out[i] = attempt{res: res, err: err}
			_ = id
		}(i)
	}
	close(start)
	wg.Wait()

	success := 0
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		id := e.id(fmt.Sprintf("conc-%d", i))
		ids = append(ids, id)
		if out[i].err != nil {
			if !errors.Is(out[i].err, ErrInsufficientFunds) {
				t.Fatalf("goroutine %d unexpected error: %v", i, out[i].err)
			}
			continue
		}
		if out[i].res == nil || out[i].res.Status != OrderStatusOpen || !out[i].res.EnteredBook {
			t.Fatalf("goroutine %d bad result: %+v err=%v", i, out[i].res, out[i].err)
		}
		success++
	}
	if success != 2 {
		t.Fatalf("expect exactly 2 successful reservations under limited funds, got %d", success)
	}

	acc := e.balance(t, addr)
	wantReserved := new(big.Int).Mul(required, big.NewInt(2))
	if acc.OrderReserved.Cmp(wantReserved) != 0 {
		t.Fatalf("orderReserved=%s want=%s (no over-reserve allowed)", acc.OrderReserved, wantReserved)
	}
	if acc.PositionReserved.Sign() != 0 {
		t.Fatalf("positionReserved must be 0, got %s", acc.PositionReserved)
	}
	var openCount int
	if err := e.db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM orders WHERE user_addr=$1 AND status='OPEN'`, addr.Hex()).Scan(&openCount); err != nil || openCount != 2 {
		t.Fatalf("open orders=%d want 2", openCount)
	}
	for _, id := range ids {
		if e.fillCount(t, id) != 0 {
			t.Fatalf("no crossing among same-user bids, but order %s has fills", id)
		}
	}
}

func TestFormalExecPG_InsufficientMarginLeavesNoState(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, 1)
	id := e.id("broke")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 100, 1)); !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("want ErrInsufficientFunds, got %v", err)
	}
	if e.orderIDExists(t, id) {
		t.Fatal("failed reserve must roll back the order claim")
	}
	if _, ok := e.ob.GetOrder(id); ok {
		t.Fatal("failed reserve must not enter the book")
	}
	if acc := e.balance(t, addr); acc.OrderReserved.Sign() != 0 {
		t.Fatalf("no reservation may remain, got %s", acc.OrderReserved)
	}
	if e.fillCount(t, id) != 0 {
		t.Fatal("no fill may exist for a rejected order")
	}
}

func TestFormalExecPG_DuplicateDoesNotReexecuteOrRereserve(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	id := e.id("dup")
	req := formalSignedRequest(t, key, id, true, execTestPrice, 100, 1)

	first, err := e.entry.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	second, err := e.entry.PlaceOrder(context.Background(), req)
	if err != nil {
		t.Fatalf("duplicate must be idempotent: %v", err)
	}
	if first.Status != second.Status || second.ClientOrderID != id {
		t.Fatalf("duplicate result mismatch: first=%+v second=%+v", first, second)
	}
	var orderRows, reservations int
	if err := e.db.QueryRowContext(context.Background(), `SELECT count(*) FROM orders WHERE id=$1`, id).Scan(&orderRows); err != nil || orderRows != 1 {
		t.Fatalf("order rows=%d err=%v", orderRows, err)
	}
	if err := e.db.QueryRowContext(context.Background(), `SELECT count(*) FROM margin_reservations WHERE order_id=$1`, id).Scan(&reservations); err != nil || reservations != 1 {
		t.Fatalf("reservation rows=%d err=%v", reservations, err)
	}
	if _, ok := e.ob.GetOrder(id); !ok {
		t.Fatal("order must still rest exactly once in the book")
	}
	if acc := e.balance(t, addr); acc.OrderReserved.Cmp(margin.RequiredMargin(big.NewInt(execTestPrice), big.NewInt(100))) != 0 {
		t.Fatalf("duplicate must not double reserve: %s", acc.OrderReserved)
	}
	if e.fillCount(t, id) != 0 {
		t.Fatal("duplicate must not create fills")
	}
}

func TestFormalExecPG_ConcurrentSameOrderSingleExecution(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	id := e.id("conc")
	req := formalSignedRequest(t, key, id, true, execTestPrice, 100, 1)

	const n = 8
	type outcome struct {
		res *types.OrderResult
		err error
	}
	out := make([]outcome, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			res, err := e.entry.PlaceOrder(context.Background(), req)
			out[i] = outcome{res, err}
		}(i)
	}
	close(start)
	wg.Wait()

	succeeded := 0
	for i := 0; i < n; i++ {
		switch {
		case out[i].err == nil:
			succeeded++
			if out[i].res == nil || out[i].res.Status != "OPEN" {
				t.Fatalf("goroutine %d bad result: %+v", i, out[i].res)
			}
		case errors.Is(out[i].err, ErrOrderInProgress), errors.Is(out[i].err, ErrOrderStateUnavailable), errors.Is(out[i].err, ErrOrderIDConflict):
			// 并发重复请求：允许可重试/冲突结果，但不得再次执行。
		default:
			t.Fatalf("goroutine %d unexpected error: %v", i, out[i].err)
		}
	}
	if succeeded == 0 {
		t.Fatal("at least one request must succeed")
	}
	var orderRows, reservations int
	if err := e.db.QueryRowContext(context.Background(), `SELECT count(*) FROM orders WHERE id=$1`, id).Scan(&orderRows); err != nil || orderRows != 1 {
		t.Fatalf("order rows=%d err=%v", orderRows, err)
	}
	if err := e.db.QueryRowContext(context.Background(), `SELECT count(*) FROM margin_reservations WHERE order_id=$1`, id).Scan(&reservations); err != nil || reservations != 1 {
		t.Fatalf("reservation rows=%d err=%v", reservations, err)
	}
}

func TestFormalExecPG_HaltRejectsBeforeClaimAndReserve(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	e.st.Halt("f2 test halt")
	id := e.id("halted")

	if _, err := e.entry.PlaceOrder(context.Background(), formalSignedRequest(t, key, id, true, execTestPrice, 100, 1)); !errors.Is(err, ErrTradingHalted) {
		t.Fatalf("want ErrTradingHalted, got %v", err)
	}
	if e.orderIDExists(t, id) {
		t.Fatal("halted store must not claim an order row")
	}
	if acc := e.balance(t, addr); acc.OrderReserved.Sign() != 0 {
		t.Fatalf("halted store must not reserve margin, got %s", acc.OrderReserved)
	}
	if _, ok := e.ob.GetOrder(id); ok {
		t.Fatal("halted store must not accept orders")
	}
}

// TestFormalExecPG_IOCExecutesAndReleasesRemainder：经签名授权的 IOC 订单应被执行；
// 余量不挂单，剩余预留释放，不留下孤单/孤仓位。
func TestFormalExecPG_IOCExecutesAndReleasesRemainder(t *testing.T) {
	e := newExecEnv(t)
	key := formalKey(t)
	addr := execAddr(key)
	e.fund(t, addr, execTestFund)
	id := e.id("ioc-ok")
	req := formalSignedRequestTIF(t, key, id, true, execTestPrice, 100, 1, string(obtypes.TimeInForceIOC))

	if _, err := e.entry.PlaceOrder(context.Background(), req); err != nil {
		t.Fatalf("signed IOC order must be accepted: %v", err)
	}
	acc := e.balance(t, addr)
	status, filled, _ := e.orderRow(t, id)
	if status != OrderStatusCancelled {
		t.Fatalf("ioc without liquidity must be cancelled, got %s filled=%s", status, filled)
	}
	if filled != "0" {
		t.Fatalf("ioc without liquidity must not fill, got %s", filled)
	}
	if acc := e.balance(t, addr); acc.OrderReserved.Sign() != 0 {
		t.Fatalf("ioc remainder reserve must be released, got %s", acc.OrderReserved)
	}
	if acc.PositionReserved.Sign() != 0 {
		t.Fatalf("ioc must not leave position margin, got %s", acc.PositionReserved)
	}
	if acc.Available.Cmp(acc.Balance) != 0 {
		t.Fatalf("ioc available must equal balance after release: avail=%s bal=%s", acc.Available, acc.Balance)
	}
	_ = status
}

// TestFormalExecPG_PartialCloseReleasesProportionalMargin 真实业务路径：部分平仓按实际
// 减少的仓位数量比例释放仓位保证金，连续减仓后完全平仓归零，且四桶 / Ledger / Position
// 跨表一致。
func TestFormalExecPG_PartialCloseReleasesProportionalMargin(t *testing.T) {
	e := newExecEnv(t)
	ctx := context.Background()
	keyA, keyB := formalKey(t), formalKey(t)
	a, b := execAddr(keyA), execAddr(keyB)
	e.fund(t, a, execTestFund)
	e.fund(t, b, execTestFund)

	price := big.NewInt(execTestPrice)
	req := func(qty int64) *big.Int { return margin.RequiredMargin(price, big.NewInt(qty)) }

	// 开仓：A 多 100 / B 空 100，双方 PositionReserved = required(100)。
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyA, e.id("pc-open-a"), true, execTestPrice, 100, 1)); err != nil {
		t.Fatalf("open a: %v", err)
	}
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyB, e.id("pc-open-b"), false, execTestPrice, 100, 2)); err != nil {
		t.Fatalf("open b: %v", err)
	}
	if acc := e.balance(t, a); acc.PositionReserved.Cmp(req(100)) != 0 {
		t.Fatalf("after open A positionReserved=%s want=%s", acc.PositionReserved, req(100))
	}

	// 部分平仓 40：A 卖 40 挂单（多头减仓）、B 买 40 吃掉（空头减仓）→ A 多 60，B 空 60。
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyA, e.id("pc-red-a"), false, execTestPrice, 40, 3)); err != nil {
		t.Fatalf("reduce maker a: %v", err)
	}
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyB, e.id("pc-red-b"), true, execTestPrice, 40, 4)); err != nil {
		t.Fatalf("reduce taker b: %v", err)
	}
	// 仓位保证金 = (已持有 required(100) + 平仓单迁入 required(40)) * 剩余 60/100。
	held := new(big.Int).Add(req(100), req(40))
	wantAfterPartial := new(big.Int).Div(new(big.Int).Mul(held, big.NewInt(60)), big.NewInt(100))
	for _, u := range []common.Address{a, b} {
		acc := e.balance(t, u)
		if acc.PositionReserved.Cmp(wantAfterPartial) != 0 {
			t.Fatalf("%s after partial close positionReserved=%s want=%s", u.Hex(), acc.PositionReserved, wantAfterPartial)
		}
		if acc.OrderReserved.Sign() != 0 {
			t.Fatalf("%s after partial close orderReserved must be 0, got %s", u.Hex(), acc.OrderReserved)
		}
		if _, _, ok := positionOf(e, u.Hex()); !ok {
			t.Fatalf("%s position must remain after partial close", u.Hex())
		}
	}
	e.assertUserFinancialConsistency(t, a, "partial-close")
	e.assertUserFinancialConsistency(t, b, "partial-close")

	// 完全平仓剩余 60：A 卖 60 挂单、B 买 60 吃掉 → 双方归零，仓位保证金全部释放。
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyA, e.id("pc-close-a"), false, execTestPrice, 60, 5)); err != nil {
		t.Fatalf("close maker a: %v", err)
	}
	if _, err := e.entry.PlaceOrder(ctx, formalSignedRequest(t, keyB, e.id("pc-close-b"), true, execTestPrice, 60, 6)); err != nil {
		t.Fatalf("close taker b: %v", err)
	}
	for _, u := range []common.Address{a, b} {
		if side, qty, ok := positionOf(e, u.Hex()); ok {
			t.Fatalf("%s must be flat, got %s/%s", u.Hex(), side, qty)
		}
		acc := e.balance(t, u)
		if acc.PositionReserved.Sign() != 0 {
			t.Fatalf("%s after full close positionReserved=%s must be 0", u.Hex(), acc.PositionReserved)
		}
		if acc.OrderReserved.Sign() != 0 {
			t.Fatalf("%s after full close orderReserved=%s must be 0", u.Hex(), acc.OrderReserved)
		}
		if acc.Available.Cmp(acc.Balance) != 0 {
			t.Fatalf("%s after full close available=%s must equal balance=%s", u.Hex(), acc.Available, acc.Balance)
		}
		// 迁入的仓位保证金必须被完全释放（无精度残留 / 无重复释放）。
		movedIn := e.ledgerKindsSum(t, u.Hex(), margin.KindFillToPosition)
		released := e.ledgerKindsSum(t, u.Hex(), margin.KindReleasePosition)
		if released.Cmp(movedIn) != 0 {
			t.Fatalf("%s released=%s must equal migrated=%s", u.Hex(), released, movedIn)
		}
	}
	e.assertUserFinancialConsistency(t, a, "full-close")
	e.assertUserFinancialConsistency(t, b, "full-close")
}
