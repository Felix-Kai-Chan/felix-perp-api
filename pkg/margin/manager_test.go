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

// ---------- 平仓保证金释放（Position Margin Release） ----------

// releasePositionMargin 在独立事务内调用 OnPositionChange（与 Fill 投影同语义）。
func releasePositionMargin(m *Manager, fillID int64, user string, oldQty, closeQty *big.Int) error {
	ctx := context.Background()
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.OnPositionChange(ctx, tx, fillID, user, DefaultSymbol, oldQty, closeQty); err != nil {
		return err
	}
	return tx.Commit()
}

func releaseLedgerRows(t *testing.T, m *Manager, user string) []LedgerEntry {
	t.Helper()
	entries, err := m.Ledger(context.Background(), user, 100)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	var out []LedgerEntry
	for _, e := range entries {
		if e.Kind == KindReleasePosition {
			out = append(out, e)
		}
	}
	return out
}

// openFilledPosition 充值、预留并全成交，使 PositionReserved 等于 required。返回 required。
func openFilledPosition(t *testing.T, m *Manager, user, orderID string) *big.Int {
	t.Helper()
	ctx := context.Background()
	if err := m.Deposit(ctx, user, testFund, idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(testPrice, testQty)
	if err := m.Reserve(ctx, user, orderID, required, testQty, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	fillWithRatio(t, m, orderID, "0", testQty)
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), required)
	return required
}

// TestPositionRelease_PartialProportional —— 部分平仓按实际减少数量比例释放。
func TestPositionRelease_PartialProportional(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	user := marginTestUser
	required := openFilledPosition(t, m, user, "pos-partial")

	closed := new(big.Int).Div(new(big.Int).Mul(testQty, big.NewInt(40)), big.NewInt(100)) // 40%
	if err := releasePositionMargin(m, 101, user, testQty, closed); err != nil {
		t.Fatalf("release: %v", err)
	}
	wantReleased := new(big.Int).Div(new(big.Int).Mul(required, closed), testQty)
	wantPos := new(big.Int).Sub(required, wantReleased)
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), wantPos)

	rows := releaseLedgerRows(t, m, user)
	if len(rows) != 1 || rows[0].Amount.Cmp(wantReleased) != 0 {
		t.Fatalf("expect 1 release ledger row of %s, got %+v", wantReleased, rows)
	}
	posRes, err := m.PositionReserved(context.Background(), user, DefaultSymbol)
	if err != nil {
		t.Fatalf("position reserved: %v", err)
	}
	if posRes.Cmp(wantPos) != 0 {
		t.Fatalf("position_margin=%s want=%s", posRes, wantPos)
	}
}

// TestPositionRelease_FullCloseReleasesAll —— 完全平仓释放该仓位全部保证金。
func TestPositionRelease_FullCloseReleasesAll(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	user := marginTestUser
	required := openFilledPosition(t, m, user, "pos-full")

	if err := releasePositionMargin(m, 102, user, testQty, testQty); err != nil {
		t.Fatalf("release: %v", err)
	}
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), big.NewInt(0))
	if rows := releaseLedgerRows(t, m, user); len(rows) != 1 || rows[0].Amount.Cmp(required) != 0 {
		t.Fatalf("expect single release of %s, got %+v", required, rows)
	}
}

// TestPositionRelease_SequentialNoDust —— 连续部分平仓后收尾，最终归零且无精度残留。
func TestPositionRelease_SequentialNoDust(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	user := marginTestUser
	required := openFilledPosition(t, m, user, "pos-seq")

	// 30% + 30% + 剩余 40%，每步都以「当前剩余仓位」为基数，模拟真实连续减仓。
	steps := []struct {
		old, closed *big.Int
	}{
		{new(big.Int).Set(testQty), new(big.Int).Div(new(big.Int).Mul(testQty, big.NewInt(30)), big.NewInt(100))},
		{new(big.Int).Div(new(big.Int).Mul(testQty, big.NewInt(70)), big.NewInt(100)), new(big.Int).Div(new(big.Int).Mul(testQty, big.NewInt(30)), big.NewInt(100))},
	}
	for i, s := range steps {
		if err := releasePositionMargin(m, int64(200+i), user, s.old, s.closed); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	remainingQty := new(big.Int).Sub(testQty, new(big.Int).Add(steps[0].closed, steps[1].closed))
	if err := releasePositionMargin(m, 300, user, remainingQty, remainingQty); err != nil {
		t.Fatalf("final close: %v", err)
	}

	acc := mustBalance(t, m, user)
	assertBuckets(t, acc, testFund, big.NewInt(0), big.NewInt(0))

	total := big.NewInt(0)
	for _, r := range releaseLedgerRows(t, m, user) {
		total.Add(total, r.Amount)
	}
	if total.Cmp(required) != 0 {
		t.Fatalf("cumulative released=%s want=%s (dust left)", total, required)
	}
}

// TestPositionRelease_IdempotentSameFill —— 同一 Fill 重复投影不重复释放。
func TestPositionRelease_IdempotentSameFill(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	user := marginTestUser
	required := openFilledPosition(t, m, user, "pos-idem")

	if err := releasePositionMargin(m, 400, user, testQty, testQty); err != nil {
		t.Fatalf("first release: %v", err)
	}
	after := mustBalance(t, m, user)
	if err := releasePositionMargin(m, 400, user, testQty, testQty); err != nil {
		t.Fatalf("duplicate release must be idempotent: %v", err)
	}
	again := mustBalance(t, m, user)
	if after.PositionReserved.Cmp(again.PositionReserved) != 0 || after.Available.Cmp(again.Available) != 0 {
		t.Fatalf("duplicate release changed buckets: before=%+v after=%+v", after, again)
	}
	if rows := releaseLedgerRows(t, m, user); len(rows) != 1 {
		t.Fatalf("duplicate release wrote extra ledger rows: %d", len(rows))
	}
	_ = required
}

// TestPositionRelease_ConcurrentSameFill —— 同一 Fill 并发投影只释放一次。
func TestPositionRelease_ConcurrentSameFill(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	user := marginTestUser
	required := openFilledPosition(t, m, user, "pos-conc")

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := releasePositionMargin(m, 500, user, testQty, testQty); err != nil {
				t.Logf("concurrent release attempt: %v", err)
			}
		}()
	}
	wg.Wait()

	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), big.NewInt(0))
	rows := releaseLedgerRows(t, m, user)
	if len(rows) != 1 || rows[0].Amount.Cmp(required) != 0 {
		t.Fatalf("concurrent duplicate must release exactly once: %+v", rows)
	}
}

// TestPositionRelease_OverCloseClamped —— 平仓数量超过持仓时不得超额释放。
func TestPositionRelease_OverCloseClamped(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	user := marginTestUser
	required := openFilledPosition(t, m, user, "pos-over")

	over := new(big.Int).Mul(testQty, big.NewInt(3))
	if err := releasePositionMargin(m, 600, user, testQty, over); err != nil {
		t.Fatalf("release: %v", err)
	}
	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), big.NewInt(0))
	if rows := releaseLedgerRows(t, m, user); len(rows) != 1 || rows[0].Amount.Cmp(required) != 0 {
		t.Fatalf("over-close must clamp to held %s, got %+v", required, rows)
	}
}

// TestPositionRelease_RollbackOnTxFailure —— 事务失败时 Position/Margin/Ledger 全部回滚。
func TestPositionRelease_RollbackOnTxFailure(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := marginTestUser
	required := openFilledPosition(t, m, user, "pos-rollback")

	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := m.OnPositionChange(ctx, tx, 700, user, DefaultSymbol, testQty, testQty); err != nil {
		_ = tx.Rollback()
		t.Fatalf("release in tx: %v", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}

	assertBuckets(t, mustBalance(t, m, user), testFund, big.NewInt(0), required)
	if rows := releaseLedgerRows(t, m, user); len(rows) != 0 {
		t.Fatalf("rolled back release must not leave ledger rows: %+v", rows)
	}
}

// TestPositionRelease_UserIsolation —— 只释放该用户该仓位的保证金。
func TestPositionRelease_UserIsolation(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	other := "0xdddddddddddddddddddddddddddddddddddddddd"
	for _, q := range []string{
		`DELETE FROM margin_ledger WHERE user_addr=$1`,
		`DELETE FROM margin_reservations WHERE user_addr=$1`,
		`DELETE FROM position_margin WHERE user_addr=$1`,
		`DELETE FROM account_margin WHERE user_addr=$1`,
	} {
		if _, err := m.db.ExecContext(ctx, q, other); err != nil {
			t.Fatalf("clean other: %v", err)
		}
	}
	t.Cleanup(func() {
		for _, q := range []string{
			`DELETE FROM margin_ledger WHERE user_addr=$1`,
			`DELETE FROM margin_reservations WHERE user_addr=$1`,
			`DELETE FROM position_margin WHERE user_addr=$1`,
			`DELETE FROM account_margin WHERE user_addr=$1`,
		} {
			_, _ = m.db.ExecContext(context.Background(), q, other)
		}
	})

	mine := openFilledPosition(t, m, marginTestUser, "pos-iso-mine")
	theirs := openFilledPosition(t, m, other, "pos-iso-theirs")

	if err := releasePositionMargin(m, 800, marginTestUser, testQty, testQty); err != nil {
		t.Fatalf("release mine: %v", err)
	}
	assertBuckets(t, mustBalance(t, m, marginTestUser), testFund, big.NewInt(0), big.NewInt(0))
	assertBuckets(t, mustBalance(t, m, other), testFund, big.NewInt(0), theirs)
	_ = mine
}

// ---------- 统一精度 USDT 1e18 验收场景（B 阶段） ----------

var (
	// 50,300.00 USDT（1e8 价格口径）。
	scenarioPrice = big.NewInt(5_030_000_000_000)
	// 0.1 张 / 1 张（1e8 数量口径）。
	scenarioQty01 = big.NewInt(10_000_000)
	scenarioQty1  = big.NewInt(100_000_000)
)

// usdt18 构造以 1e18 为单位的账本金额。
func usdt18(whole int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(whole), big.NewInt(1_000_000_000_000_000_000))
}

// 场景 1：0.1 张 @ 50,300，10x → Notional 5,030 USDT、IM 503 USDT（1e18 记账 503e18）。
func TestPrecision_Scenario1_TenthContract(t *testing.T) {
	notional := new(big.Int).Mul(scenarioQty01, scenarioPrice)
	notional.Mul(notional, big.NewInt(USDTScale))
	if notional.Cmp(usdt18(5030)) != 0 {
		t.Fatalf("notional=%s want %s (5030 USDT @1e18)", notional, usdt18(5030))
	}
	got := RequiredMargin(scenarioPrice, scenarioQty01)
	if got.Cmp(usdt18(503)) != 0 {
		t.Fatalf("required=%s want %s (503 USDT @1e18)", got, usdt18(503))
	}
	// margin_per_qty 必须整除无截断：amount/orderQty == price*USDTScale/Leverage。
	perQty := new(big.Int).Div(got, scenarioQty01)
	wantPerQty := new(big.Int).Div(new(big.Int).Mul(scenarioPrice, big.NewInt(USDTScale)), big.NewInt(Leverage))
	if perQty.Cmp(wantPerQty) != 0 {
		t.Fatalf("margin_per_qty=%s want exact %s", perQty, wantPerQty)
	}
	if new(big.Int).Mul(perQty, scenarioQty01).Cmp(got) != 0 {
		t.Fatalf("margin_per_qty*orderQty must equal required exactly")
	}
}

// 场景 2：1 张 @ 50,300 → IM 5,030 USDT；仅 1000 USDT 余额的账户必须被拒绝。
func TestPrecision_Scenario2_OneContractRejectedWith1000USDT(t *testing.T) {
	if got := RequiredMargin(scenarioPrice, scenarioQty1); got.Cmp(usdt18(5030)) != 0 {
		t.Fatalf("required=%s want %s (5030 USDT @1e18)", got, usdt18(5030))
	}
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := marginTestUser
	if err := m.Deposit(ctx, user, usdt18(1000), idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	if acc := mustBalance(t, m, user); acc.Available.Cmp(usdt18(1000)) != 0 {
		t.Fatalf("available=%s want %s", acc.Available, usdt18(1000))
	}
	err := m.Reserve(ctx, user, "scenario2-1ct", RequiredMargin(scenarioPrice, scenarioQty1),
		scenarioQty1, idemReserve("scenario2-1ct"))
	if !errors.Is(err, ErrInsufficientMargin) {
		t.Fatalf("1 contract on 1000 USDT must be rejected with ErrInsufficientMargin, got %v", err)
	}
	assertBuckets(t, mustBalance(t, m, user), usdt18(1000), big.NewInt(0), big.NewInt(0))
}

// 场景 3：1 张仓位占用 5,030 USDT，部分平仓 30% → 释放 1,509 USDT，剩余 3,521 USDT。
func TestPrecision_Scenario3_PartialCloseRelease(t *testing.T) {
	m := newTestManager(t)
	defer m.Close()
	ctx := context.Background()
	user := marginTestUser
	orderID := "scenario3-1ct"

	if err := m.Deposit(ctx, user, usdt18(10000), idemDeposit(user)); err != nil {
		t.Fatalf("deposit: %v", err)
	}
	required := RequiredMargin(scenarioPrice, scenarioQty1)
	if err := m.Reserve(ctx, user, orderID, required, scenarioQty1, idemReserve(orderID)); err != nil {
		t.Fatalf("reserve: %v", err)
	}
	perQty := new(big.Int).Div(required, scenarioQty1)
	if err := m.ReleaseFill(ctx, orderID, "0", scenarioQty1, scenarioQty1, perQty,
		idemFill(orderID, "0")); err != nil {
		t.Fatalf("release fill: %v", err)
	}
	if acc := mustBalance(t, m, user); acc.PositionReserved.Cmp(usdt18(5030)) != 0 {
		t.Fatalf("positionReserved=%s want %s", acc.PositionReserved, usdt18(5030))
	}

	closed := new(big.Int).Div(new(big.Int).Mul(scenarioQty1, big.NewInt(30)), big.NewInt(100))
	if err := releasePositionMargin(m, 9001, user, scenarioQty1, closed); err != nil {
		t.Fatalf("release position margin: %v", err)
	}
	acc := mustBalance(t, m, user)
	if acc.PositionReserved.Cmp(usdt18(3521)) != 0 {
		t.Fatalf("remaining positionReserved=%s want %s", acc.PositionReserved, usdt18(3521))
	}
	wantAvailable := new(big.Int).Sub(usdt18(10000), usdt18(3521))
	if acc.Available.Cmp(wantAvailable) != 0 {
		t.Fatalf("available=%s want %s", acc.Available, wantAvailable)
	}
	rows := releaseLedgerRows(t, m, user)
	if len(rows) != 1 || rows[0].Amount.Cmp(usdt18(1509)) != 0 {
		t.Fatalf("expect 1 release row of %s, got %+v", usdt18(1509), rows)
	}
	// 完全平仓必须释放全部剩余，无残留。
	if err := releasePositionMargin(m, 9002, user, closed, closed); err != nil {
		t.Fatalf("release full: %v", err)
	}
	if acc := mustBalance(t, m, user); acc.PositionReserved.Sign() != 0 {
		t.Fatalf("full close must release all position margin, got %s", acc.PositionReserved)
	}
}
