package depositsync

import (
	"context"
	"database/sql"
	"math/big"
	"os"
	"testing"

	"felix-perp-engine/pkg/indexer"
	"github.com/chantrumps/felix-perp-api/pkg/margin"

	"github.com/ethereum/go-ethereum/common"
)

const depositTestDB = "felix_perp_test"

// depositTestUser 是本包测试专用账户，与其它包的测试地址隔离。
// 仅数字地址：checksum 与字面量一致，避免大小写导致“写入与查询地址不同”。
const depositTestUser = "0x2222222222222222222222222222222222222222"

func testDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("FELIX_TEST_DSN")
	}
	if dsn == "" {
		t.Skip("no TEST_DATABASE_URL / FELIX_TEST_DSN set; skipping DB-backed deposit sync test")
	}
	return dsn
}

func newTestStore(t *testing.T) (*Store, *sql.DB) {
	t.Helper()
	dsn := testDSN(t)
	s, err := New(dsn)
	if err != nil {
		t.Fatalf("new store: %v", err)
	}
	ctx := context.Background()
	if err := s.EnsureSchema(ctx); err != nil {
		s.Close()
		t.Fatalf("ensure schema: %v", err)
	}
	var name string
	if err := s.db.QueryRowContext(ctx, `SELECT current_database()`).Scan(&name); err != nil {
		s.Close()
		t.Fatalf("current_database: %v", err)
	}
	if name != depositTestDB {
		s.Close()
		t.Fatalf("refusing to run: connected database %q is not %q", name, depositTestDB)
	}
	for _, q := range []string{
		`DELETE FROM margin_ledger WHERE user_addr=$1`,
		`DELETE FROM margin_reservations WHERE user_addr=$1`,
		`DELETE FROM position_margin WHERE user_addr=$1`,
		`DELETE FROM account_margin WHERE user_addr=$1`,
		`DELETE FROM deposit_events WHERE user_addr=$1`,
	} {
		if _, err := s.db.ExecContext(ctx, q, depositTestUser); err != nil {
			s.Close()
			t.Fatalf("clean test data: %v", err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM margin_ledger WHERE idem_key LIKE 'chain-deposit:%'`); err != nil {
		s.Close()
		t.Fatalf("clean chain deposit ledger keys: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM deposit_events`); err != nil {
		s.Close()
		t.Fatalf("clean deposit events: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM deposit_progress`); err != nil {
		s.Close()
		t.Fatalf("reset progress: %v", err)
	}
	return s, s.db
}

type fakeChain struct {
	head   uint64
	events []indexer.DepositEvent
}

func (f *fakeChain) HeadBlockNumber(context.Context) (uint64, error) { return f.head, nil }

func (f *fakeChain) BlockHashAt(_ context.Context, block uint64) (common.Hash, error) {
	return common.BigToHash(new(big.Int).SetUint64(block)), nil
}

func (f *fakeChain) FilterDeposits(_ context.Context, from, to uint64) ([]indexer.DepositEvent, error) {
	out := make([]indexer.DepositEvent, 0, len(f.events))
	for _, ev := range f.events {
		if ev.BlockNumber >= from && ev.BlockNumber <= to {
			out = append(out, ev)
		}
	}
	return out, nil
}

type managerSink struct{ mgr *margin.Manager }

func (s *managerSink) CreditDeposit(ctx context.Context, user string, amount *big.Int, idemKey string) error {
	return s.mgr.Deposit(ctx, user, amount, idemKey)
}

func usdt18(n int64) *big.Int {
	return new(big.Int).Mul(big.NewInt(n), big.NewInt(1_000_000_000_000_000_000))
}

func testDepositEvent(block uint64) indexer.DepositEvent {
	var txHash common.Hash
	txHash[31] = 0x42
	return indexer.DepositEvent{
		User:        common.HexToAddress(depositTestUser),
		Amount:      usdt18(1000),
		BlockNumber: block,
		BlockHash:   common.BigToHash(new(big.Int).SetUint64(block)),
		TxHash:      txHash,
		LogIndex:    7,
	}
}

func TestDepositSync_EndToEndCreditsOnceAndResumes(t *testing.T) {
	store, db := newTestStore(t)
	defer store.Close()

	dsn := testDSN(t)
	mgr, err := margin.New(dsn)
	if err != nil {
		t.Fatalf("margin manager: %v", err)
	}
	defer mgr.Close()

	ctx := context.Background()
	ev := testDepositEvent(100)
	chain := &fakeChain{head: 120, events: []indexer.DepositEvent{ev}}
	cfg := indexer.DepositScannerConfig{Confirmations: 12, StartBlock: 0}

	scanner := indexer.NewDepositScanner(chain, &managerSink{mgr: mgr}, store, cfg)
	n, err := scanner.ScanOnce(ctx)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if n != 1 {
		t.Fatalf("credited=%d want 1", n)
	}

	acc, err := mgr.Balance(ctx, depositTestUser)
	if err != nil {
		t.Fatalf("balance: %v", err)
	}
	if acc.Balance.Cmp(usdt18(1000)) != 0 {
		t.Fatalf("balance=%s want 1000e18 (chain amount must not be rescaled)", acc.Balance)
	}

	// 幂等键可追溯：margin_ledger 中必须存在 chain-deposit:<tx>:<log>。
	var idem string
	if err := db.QueryRowContext(ctx, `
		SELECT idem_key FROM margin_ledger
		WHERE user_addr=$1 AND kind=$2 ORDER BY id DESC LIMIT 1`,
		depositTestUser, margin.KindDeposit).Scan(&idem); err != nil {
		t.Fatalf("ledger idem key: %v", err)
	}
	if idem != ev.IdemKey() {
		t.Fatalf("ledger idem=%q want %q", idem, ev.IdemKey())
	}

	// 同一事件重复消费（重启/重扫）不得重复入账。
	for i := 0; i < 2; i++ {
		restarted := indexer.NewDepositScanner(chain, &managerSink{mgr: mgr}, store, cfg)
		if _, err := restarted.ScanOnce(ctx); err != nil {
			t.Fatalf("rescan %d: %v", i, err)
		}
	}
	acc, err = mgr.Balance(ctx, depositTestUser)
	if err != nil {
		t.Fatalf("balance after rescan: %v", err)
	}
	if acc.Balance.Cmp(usdt18(1000)) != 0 {
		t.Fatalf("duplicate consumption double credited: %s", acc.Balance)
	}

	// 审计口径与账本一致。
	sum, err := store.SumCreditedByUser(ctx, depositTestUser)
	if err != nil {
		t.Fatalf("sum credited: %v", err)
	}
	if sum.Cmp(usdt18(1000)) != 0 {
		t.Fatalf("audit sum=%s want 1000e18", sum)
	}
	var rows int
	if err := db.QueryRowContext(ctx,
		`SELECT count(*) FROM deposit_events WHERE user_addr=$1`, depositTestUser).Scan(&rows); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if rows != 1 {
		t.Fatalf("deposit_events rows=%d want 1", rows)
	}
}

func TestDepositSync_ProgressRoundTrip(t *testing.T) {
	store, _ := newTestStore(t)
	defer store.Close()
	ctx := context.Background()

	if _, _, ok, err := store.GetDepositProgress(ctx); err != nil || ok {
		t.Fatalf("fresh progress ok=%v err=%v want ok=false", ok, err)
	}
	hash := common.BigToHash(big.NewInt(12345)).Hex()
	if err := store.SetDepositProgress(ctx, 12345, hash); err != nil {
		t.Fatalf("set progress: %v", err)
	}
	block, got, ok, err := store.GetDepositProgress(ctx)
	if err != nil || !ok || block != 12345 || got != hash {
		t.Fatalf("progress block=%d hash=%q ok=%v err=%v", block, got, ok, err)
	}
}

func TestDepositSync_RecordEventIdempotent(t *testing.T) {
	store, _ := newTestStore(t)
	defer store.Close()
	ctx := context.Background()

	ev := testDepositEvent(50)
	first, err := store.RecordDepositEvent(ctx, ev, ev.IdemKey())
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if !first {
		t.Fatal("first record must report new")
	}
	second, err := store.RecordDepositEvent(ctx, ev, ev.IdemKey())
	if err != nil {
		t.Fatalf("record again: %v", err)
	}
	if second {
		t.Fatal("duplicate record must not report new")
	}
}
