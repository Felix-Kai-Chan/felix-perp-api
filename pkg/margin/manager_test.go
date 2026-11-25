package margin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"sync"
	"testing"
)

// 测试用规模：price=1000, qty=1e8 → required = qty*price/leverage = 1e10（int64 可容纳）。
var (
	testPrice = big.NewInt(1000)
	testQty   = big.NewInt(100000000)
	testFund  = big.NewInt(1000000000000000) // 1e15，远大于单笔保证金
)

func testDSN() string {
	if v := os.Getenv("FELIX_TEST_DSN"); v != "" {
		return v
	}
	if v := os.Getenv("TEST_DATABASE_URL"); v != "" {
		return v
	}
	return ""
}

const marginTestDatabase = "felix_perp_test"

// marginTestUser 是本包测试专用账户，与 orderbook store 测试使用的地址隔离。
const marginTestUser = "0xcccccccccccccccccccccccccccccccccccccccc"

func verifyMarginTestDatabase(ctx context.Context, db *sql.DB) error {
	var name string
	if err := db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		return fmt.Errorf("query current_database: %w", err)
	}
	if name != marginTestDatabase {
		return fmt.Errorf("connected database %q is not %q", name, marginTestDatabase)
	}
	return nil
}

func newTestManager(t *testing.T) *Manager {
	t.Helper()
	dsn := testDSN()
	if dsn == "" {
		t.Skip("no TEST_DATABASE_URL / FELIX_TEST_DSN set; skipping DB-backed margin test")
	}
	m, err := New(dsn)
	if err != nil {
		t.Fatalf("new margin manager: %v", err)
	}
	ctx := context.Background()
	if err := m.EnsureSchema(ctx); err != nil {
		m.Close()
		t.Fatalf("ensure schema: %v", err)
	}
	if err := verifyMarginTestDatabase(ctx, m.db); err != nil {
		m.Close()
		t.Fatalf("refusing to run margin test: %v", err)
	}
	// 仅清理本包测试账户的保证金数据，不做全表 DELETE（避免跨包并行互相删除）。
	for _, q := range []string{
		`DELETE FROM margin_ledger WHERE user_addr=$1`,
		`DELETE FROM margin_reservations WHERE user_addr=$1`,
		`DELETE FROM position_margin WHERE user_addr=$1`,
		`DELETE FROM account_margin WHERE user_addr=$1`,
	} {
		if _, err := m.db.ExecContext(ctx, q, marginTestUser); err != nil {
			m.Close()
			t.Fatalf("clean margin test data: %v", err)
		}
	}
	return m
}

func mustBalance(t *testing.T, m *Manager, user string) Account {
	t.Helper()
	acc, err := m.Balance(context.Background(), user)
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	return acc
}

// assertBuckets 校验四桶一致：Available = Balance - OrderReserved - PositionReserved。
func assertBuckets(t *testing.T, acc Account, wantBalance, wantOrder, wantPos *big.Int) {
	t.Helper()
	if acc.Balance.Cmp(wantBalance) != 0 {
		t.Fatalf("balance=%s want=%s", acc.Balance, wantBalance)
	}
	if acc.OrderReserved.Cmp(wantOrder) != 0 {
		t.Fatalf("orderReserved=%s want=%s", acc.OrderReserved, wantOrder)
	}
	if acc.PositionReserved.Cmp(wantPos) != 0 {
		t.Fatalf("positionReserved=%s want=%s", acc.PositionReserved, wantPos)
	}
	wantAvail := new(big.Int).Sub(new(big.Int).Sub(wantBalance, wantOrder), wantPos)
	if acc.Available.Cmp(wantAvail) != 0 {
		t.Fatalf("available=%s want=%s", acc.Available, wantAvail)
	}
}

func TestBalance_EmptyAccount(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	acc := mustBalance(t, m, user)
	if acc.Balance.Sign() != 0 || acc.OrderReserved.Sign() != 0 ||
		acc.PositionReserved.Sign() != 0 || acc.Available.Sign() != 0 {
		t.Fatalf("empty account should be zero: %+v", acc)
	}
}

// TestReserve_Normal —— 下单冻结：Available -> OrderReserved，Balance 不变。
func TestReserve_Normal(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-1"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	assertBuckets(t, mustBalance(t, m, user), testFund, required, big.NewInt(0))
}

func TestReserve_InsufficientFails(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-insuff"

	if err := m.Deposit(ctx, user, big.NewInt(1), idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); !errors.Is(err, ErrInsufficientMargin) {
		t.Fatalf("expected insufficient margin error, got %v", err)
	}
	// 事务完整回滚：账户不应残留冻结，预约/账本不应写入。
	assertBuckets(t, mustBalance(t, m, user), big.NewInt(1), big.NewInt(0), big.NewInt(0))
	var resCount, ledgerCount int
	_ = m.db.QueryRowContext(ctx, `SELECT count(*) FROM margin_reservations WHERE order_id=$1`, orderID).Scan(&resCount)
	_ = m.db.QueryRowContext(ctx, `SELECT count(*) FROM margin_ledger WHERE order_id=$1`, orderID).Scan(&ledgerCount)
	if resCount != 0 || ledgerCount != 0 {
		t.Fatalf("insufficient reserve must roll back fully: reservations=%d ledger=%d", resCount, ledgerCount)
	}
}

func TestReserve_ConcurrentOrdersSerialize(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			oid := "order-conc-" + strconv.Itoa(i)
			if err := m.Reserve(ctx, user, oid, required, testQty, idemReserve(oid)); err != nil {
				t.Logf("concurrent reserve %d failed: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	expectedReserved := new(big.Int).Mul(required, big.NewInt(5))
	assertBuckets(t, mustBalance(t, m, user), testFund, expectedReserved, big.NewInt(0))
}

func TestReserve_DuplicateSubmitIdempotent(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-dup"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	key := idemReserve(orderID)

	if err := m.Reserve(ctx, user, orderID, required, testQty, key); err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	if err := m.Reserve(ctx, user, orderID, required, testQty, key); err != nil {
		t.Fatalf("second reserve (idempotent) should succeed: %v", err)
	}
	assertBuckets(t, mustBalance(t, m, user), testFund, required, big.NewInt(0))
}

// fillWithRatio 对 orderID 做一次成交 fillQty，迁移 OrderReserved -> PositionReserved。
func fillWithRatio(t *testing.T, m *Manager, orderID string, fillIdx string, fillQty *big.Int) {
	t.Helper()
	if err := m.ReleaseFill(context.Background(), orderID, fillIdx, fillQty, testQty,
		new(big.Int).Div(testPrice, big.NewInt(Leverage)), idemFill(orderID, fillIdx)); err != nil {
		t.Fatalf("release fill %s/%s: %v", orderID, fillIdx, err)
	}
}

// TestFill_PartialMovesToPosition —— 部分成交：OrderReserved -> PositionReserved，Available 不增加。
func TestFill_PartialMovesToPosition(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-partial"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	before := mustBalance(t, m, user)

	fillQty := big.NewInt(30000000) // 30%
	fillWithRatio(t, m, orderID, "0", fillQty)

	// 期望迁移量 = required * 30%。
	moved := new(big.Int).Mul(required, fillQty)
	moved.Div(moved, testQty)
	wantOrder := new(big.Int).Sub(required, moved)
	assertBuckets(t, mustBalance(t, m, user), testFund, wantOrder, moved)

	// 关键：Available 不应因成交而增加（成交只做桶间迁移）。
	if after := mustBalance(t, m, user); after.Available.Cmp(before.Available) != 0 {
		t.Fatalf("available changed by fill: before=%s after=%s (should be equal)", before.Available, after.Available)
	}
	// 仓位级追踪一致。
	posRes, err := m.PositionReserved(ctx, user, DefaultSymbol)
	if err != nil {
		t.Fatalf("position reserved: %v", err)
	}
	if posRes.Cmp(moved) != 0 {
		t.Fatalf("position_margin=%s want=%s", posRes, moved)
	}
}

// TestFill_MultiplePartial —— 多次部分成交累加迁移。
func TestFill_MultiplePartial(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-multi"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}

	fillWithRatio(t, m, orderID, "0", big.NewInt(30000000)) // 30%
	fillWithRatio(t, m, orderID, "1", big.NewInt(30000000)) // 30%

	totalMoved := new(big.Int).Mul(required, big.NewInt(60000000))
	totalMoved.Div(totalMoved, testQty)
	wantOrder := new(big.Int).Sub(required, totalMoved)
	assertBuckets(t, mustBalance(t, m, user), testFund, wantOrder, totalMoved)
}

// TestFill_FullMovesToPosition —— 完全成交：剩余 OrderReserved 全部转入 PositionReserved。
func TestFill_FullMovesToPosition(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-full"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fillWithRatio(t, m, orderID, "0", testQty)

	// OrderReserved=0，PositionReserved=required，Available 仍为 fund-required（不回到 fund）。
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), required)
}

// TestFill_DuplicateNoDoubleTransfer —— 重复消费同一 Fill 不重复迁移。
func TestFill_DuplicateNoDoubleTransfer(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-fill-dup"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	key := idemFill(orderID, "0")
	fillQty := big.NewInt(50000000)
	if err := m.ReleaseFill(ctx, orderID, "0", fillQty, testQty, new(big.Int).Div(testPrice, big.NewInt(Leverage)), key); err != nil {
		t.Fatalf("first fill: %v", err)
	}
	afterFirst := mustBalance(t, m, user)
	// 同 key 再来一次：幂等跳过。
	if err := m.ReleaseFill(ctx, orderID, "0", fillQty, testQty, new(big.Int).Div(testPrice, big.NewInt(Leverage)), key); err != nil {
		t.Fatalf("duplicate fill should be idempotent: %v", err)
	}
	afterSecond := mustBalance(t, m, user)
	if afterFirst.PositionReserved.Cmp(afterSecond.PositionReserved) != 0 ||
		afterFirst.OrderReserved.Cmp(afterSecond.OrderReserved) != 0 {
		t.Fatalf("duplicate fill moved margin again: first=%+v second=%+v", afterFirst, afterSecond)
	}
}

// TestCancel_ReleasesRemainingOnly —— 撤单只释放剩余未成交部分，PositionReserved 不变。
func TestCancel_ReleasesRemainingOnly(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-cancel"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	// 先成交 40%，再撤剩余 60%。
	fillQty := big.NewInt(40000000)
	fillWithRatio(t, m, orderID, "0", fillQty)
	moved := new(big.Int).Mul(required, fillQty)
	moved.Div(moved, testQty)

	if err := m.ReleaseCancel(ctx, orderID, idemCancel(orderID)); err != nil {
		t.Fatalf("release cancel: %v", err)
	}
	// OrderReserved -> 0；PositionReserved 保持已成交部分；Available 释放剩余 60%。
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), moved)
	// 仓位级追踪不变。
	posRes, err := m.PositionReserved(ctx, user, DefaultSymbol)
	if err != nil {
		t.Fatalf("position reserved: %v", err)
	}
	if posRes.Cmp(moved) != 0 {
		t.Fatalf("position reserved must not change on cancel: %s want=%s", posRes, moved)
	}
}

// TestCancel_Duplicate —— 重复撤单不重复释放。
func TestCancel_Duplicate(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-cancel-dup"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	if err := m.ReleaseCancel(ctx, orderID, idemCancel(orderID)); err != nil {
		t.Fatalf("first cancel: %v", err)
	}
	// 同 key 重复撤单：幂等 nil。
	if err := m.ReleaseCancel(ctx, orderID, idemCancel(orderID)); err != nil {
		t.Fatalf("same-key duplicate cancel should be idempotent: %v", err)
	}
	// 不同 key 对已关闭预约：ErrAlreadyReleased。
	if err := m.ReleaseCancel(ctx, orderID, idemCancel(orderID)+"-dup"); !errors.Is(err, ErrAlreadyReleased) {
		t.Fatalf("expected ErrAlreadyReleased on cross-key duplicate cancel, got %v", err)
	}
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), big.NewInt(0))
}

// TestReleasePosition_Interface —— 平仓释放接口：PositionReserved -> Available，幂等。
func TestReleasePosition_Interface(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-close"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fillWithRatio(t, m, orderID, "0", testQty) // 全成交 → PositionReserved = required

	if err := m.ReleasePosition(ctx, user, DefaultSymbol, required, "close-1"); err != nil {
		t.Fatalf("release position: %v", err)
	}
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), big.NewInt(0))
	// 幂等：同 refID 重复释放不生效。
	if err := m.ReleasePosition(ctx, user, DefaultSymbol, required, "close-1"); err != nil {
		t.Fatalf("duplicate release position should be idempotent: %v", err)
	}
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), big.NewInt(0))
}

// TestLedger_Traceability —— 账本记录每次桶间迁移。
func TestLedger_Traceability(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := "0xcccccccccccccccccccccccccccccccccccccccc"
	orderID := "order-ledger"

	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fillWithRatio(t, m, orderID, "0", testQty)
	if err := m.ReleasePosition(ctx, user, DefaultSymbol, required, "close-ledger"); err != nil {
		t.Fatalf("release position: %v", err)
	}

	entries, err := m.Ledger(ctx, user, 10)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	// 最新在前：RELEASE_POSITION, FILL_TO_POSITION, RESERVE, DEPOSIT
	want := []string{KindReleasePosition, KindFillToPosition, KindReserve, KindDeposit}
	if len(entries) != len(want) {
		t.Fatalf("expected %d ledger entries, got %d", len(want), len(entries))
	}
	for i, k := range want {
		if entries[i].Kind != k {
			t.Fatalf("ledger[%d].kind=%s want=%s", i, entries[i].Kind, k)
		}
		if entries[i].IdemKey == "" {
			t.Fatalf("ledger[%d] missing idem key", i)
		}
	}
}

// --- 幂等键构造 helpers（与 manager 内部约定一致） ---

func idemDeposit(user string) string            { return "deposit:" + user }
func idemReserve(orderID string) string         { return "reserve:" + orderID }
func idemFill(orderID, fillIndex string) string { return "fill:" + orderID + ":" + fillIndex }
func idemCancel(orderID string) string          { return "cancel:" + orderID }
