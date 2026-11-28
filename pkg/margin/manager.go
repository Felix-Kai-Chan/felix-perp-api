// Package margin 提供链下保证金管理。
//
// 资金模型（三段桶）：
//
//	Balance          账户权益（充值/提现总额，成交不改变）
//	OrderReserved    未成交订单冻结的保证金（下单冻结，撤单释放）
//	PositionReserved 未平仓仓位占用的保证金（成交转入，平仓释放）
//	Available        = Balance - OrderReserved - PositionReserved
//
// 资金流转（成交形态）：
//
//	下单        Available          -> OrderReserved
//	部分成交    OrderReserved      -> PositionReserved   （按成交量比例）
//	剩余未成交  OrderReserved       保持不变
//	完全成交    剩余 OrderReserved  -> PositionReserved   （含 dust 兜底）
//	撤单        剩余 OrderReserved  -> Available          （已成交仓位不动）
//	平仓        PositionReserved   -> Available          （ReleasePosition，未来接入）
//
// 所有变更均在 PostgreSQL 事务内完成，行锁（FOR UPDATE）串行化同一账户/预约的
// 并发改动；每次桶间迁移都写入 margin_ledger 并携带幂等键，避免重复成交/重复撤单
// 造成重复转移。
package margin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// 账本 kind（资金桶之间的迁移类型）。
const (
	KindReserve         = "RESERVE"          // Available       -> OrderReserved
	KindFillToPosition  = "FILL_TO_POSITION" // OrderReserved   -> PositionReserved
	KindReleaseCancel   = "RELEASE_CANCEL"   // OrderReserved   -> Available
	KindReleasePosition = "RELEASE_POSITION" // PositionReserved-> Available
	KindDeposit         = "DEPOSIT"
)

// 幂等键模板。
const (
	IdemReserve       = "reserve:%s"
	IdemFill          = "fill:%s:%s" // orderID:fillID
	IdemReleaseCancel = "cancel:%s"
	IdemReleasePos    = "position-release:%s:%s" // user:refID
	IdemDeposit       = "deposit:%s"
)

// DefaultSymbol 当前唯一交易标的（与 orderbook/pkg/types 保持一致，不导入避免循环）。
const DefaultSymbol = "BTC-PERP"

// Leverage 与 orderbook/pkg/margin 保持一致。
const Leverage = 10

// USDTScale 把 qty(1e8)×price(1e8) 的 1e16 数量级归一为账本 USDT 1e18 口径：
// Notional18 = qty * price * USDTScale。账本内所有 USDT 金额（balance / reserved /
// position_reserved / ledger.amount / PnL）一律 1e18，与链上 quoteToken 精度一致。
const USDTScale int64 = 100

// 业务错误，由 Service 映射为 HTTP 码。
var (
	ErrInsufficientMargin  = errors.New("insufficient available margin")
	ErrAccountNotFound     = errors.New("account not found")
	ErrReservationNotFound = errors.New("reservation not found")
	ErrAlreadyReleased     = errors.New("reservation already released")
)

// Account 账户资金快照。
type Account struct {
	Balance          *big.Int
	OrderReserved    *big.Int
	PositionReserved *big.Int
	Available        *big.Int
	RealizedPnL      *big.Int
}

func zeroAccount() Account {
	z := func() *big.Int { return big.NewInt(0) }
	return Account{Balance: z(), OrderReserved: z(), PositionReserved: z(), Available: z(), RealizedPnL: z()}
}

// Manager 操作 account_margin / margin_reservations / position_margin / margin_ledger。
type Manager struct {
	db *sql.DB
}

// New 打开一个独立于 orderbook.Store 的 PG 连接（主 DSN 复用即可）。
func New(dsn string) (*Manager, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(10)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Manager{db: db}, nil
}

func (m *Manager) Close() error { return m.db.Close() }

// EnsureSchema 创建保证金相关表（与 orderbook 表独立），并对旧库做增量 ALTER。
func (m *Manager) EnsureSchema(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS account_margin (
			user_addr         TEXT PRIMARY KEY,
			balance           NUMERIC NOT NULL DEFAULT 0,
			reserved          NUMERIC NOT NULL DEFAULT 0,
			position_reserved NUMERIC NOT NULL DEFAULT 0,
			updated_at        TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE account_margin ADD COLUMN IF NOT EXISTS position_reserved NUMERIC NOT NULL DEFAULT 0`,
		// 已实现盈亏由成交落库路径（orderbook store CreditRealizedPnlTx）维护；
		// 这里补列，确保只跑 margin 迁移的库/测试也能读到该列。
		`ALTER TABLE account_margin ADD COLUMN IF NOT EXISTS realized_pnl NUMERIC NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS margin_reservations (
			order_id                 TEXT PRIMARY KEY,
			user_addr                TEXT NOT NULL,
			symbol                   TEXT NOT NULL DEFAULT 'BTC-PERP',
			order_qty                NUMERIC NOT NULL,
			remaining_qty            NUMERIC NOT NULL,
			margin_per_qty           NUMERIC NOT NULL,
			reserved_amount          NUMERIC NOT NULL DEFAULT 0,
			position_reserved_amount NUMERIC NOT NULL DEFAULT 0,
			status                   TEXT NOT NULL DEFAULT 'OPEN',
			updated_at               TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE margin_reservations ADD COLUMN IF NOT EXISTS symbol TEXT NOT NULL DEFAULT 'BTC-PERP'`,
		`ALTER TABLE margin_reservations ADD COLUMN IF NOT EXISTS position_reserved_amount NUMERIC NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_margin_reservations_user
			ON margin_reservations (user_addr, status)`,
		// 仓位级保证金追踪：key 为 (user_addr, symbol)。
		`CREATE TABLE IF NOT EXISTS position_margin (
			user_addr       TEXT NOT NULL,
			symbol          TEXT NOT NULL,
			reserved_amount NUMERIC NOT NULL DEFAULT 0,
			updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (user_addr, symbol)
		)`,
		`CREATE TABLE IF NOT EXISTS margin_ledger (
			id                      BIGSERIAL PRIMARY KEY,
			user_addr               TEXT NOT NULL,
			order_id                TEXT,
			kind                    TEXT NOT NULL,
			amount                  NUMERIC NOT NULL,
			idem_key                TEXT UNIQUE NOT NULL,
			balance_after           NUMERIC NOT NULL,
			reserved_after          NUMERIC NOT NULL,
			position_reserved_after NUMERIC NOT NULL DEFAULT 0,
			created_at              TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		`ALTER TABLE margin_ledger ADD COLUMN IF NOT EXISTS position_reserved_after NUMERIC NOT NULL DEFAULT 0`,
		`CREATE INDEX IF NOT EXISTS idx_margin_ledger_idem
			ON margin_ledger (idem_key)`,
	}
	for _, s := range stmts {
		if _, err := m.db.ExecContext(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

// Balance 返回账户资金快照。
func (m *Manager) Balance(ctx context.Context, user string) (Account, error) {
	var b, r, pr, rp string
	row := m.db.QueryRowContext(ctx,
		`SELECT COALESCE(balance,'0'), COALESCE(reserved,'0'), COALESCE(position_reserved,'0'), COALESCE(realized_pnl,'0')
		 FROM account_margin WHERE user_addr=$1`, user)
	if err := row.Scan(&b, &r, &pr, &rp); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return zeroAccount(), nil
		}
		return Account{}, err
	}
	balance := parseBigOrZeroStr(b)
	orderRes := parseBigOrZeroStr(r)
	posRes := parseBigOrZeroStr(pr)
	realized := parseBigOrZeroStr(rp)
	available := new(big.Int).Sub(new(big.Int).Sub(balance, orderRes), posRes)
	return Account{Balance: balance, OrderReserved: orderRes, PositionReserved: posRes, Available: available, RealizedPnL: realized}, nil
}

// PositionReserved 返回某用户在某标的上的仓位占用保证金（仓位级追踪）。
func (m *Manager) PositionReserved(ctx context.Context, user, symbol string) (*big.Int, error) {
	if symbol == "" {
		symbol = DefaultSymbol
	}
	var s string
	err := m.db.QueryRowContext(ctx,
		`SELECT COALESCE(reserved_amount,'0') FROM position_margin WHERE user_addr=$1 AND symbol=$2`,
		user, symbol).Scan(&s)
	if errors.Is(err, sql.ErrNoRows) {
		return big.NewInt(0), nil
	}
	if err != nil {
		return nil, err
	}
	return parseBigOrZeroStr(s), nil
}

// Deposit 充值（测试/系统用），幂等。
func (m *Manager) Deposit(ctx context.Context, user string, amount *big.Int, idemKey string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.depositTx(ctx, tx, user, amount, idemKey); err != nil {
		return err
	}
	return tx.Commit()
}

// RequiredMargin 计算下单所需保证金：InitialMargin = qty * price * USDTScale / leverage，
// 输出账本口径 USDT 1e18，与 orderbook/pkg/margin.Compute 的 InitialMargin 完全一致。
func RequiredMargin(price, qty *big.Int) *big.Int {
	notional := new(big.Int).Mul(qty, price)
	notional.Mul(notional, big.NewInt(USDTScale))
	return new(big.Int).Div(notional, big.NewInt(Leverage))
}

// Reserve 为订单预冻结保证金：Available -> OrderReserved。
// 幂等：相同 idemKey 重复调用返回 nil。
func (m *Manager) Reserve(ctx context.Context, user, orderID string, amount, orderQty *big.Int, idemKey string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.reserveTx(ctx, tx, user, orderID, amount, orderQty, idemKey); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseFill 把一笔成交对应的保证金从 OrderReserved 转入 PositionReserved（部分/完全成交）。
//
// 语义（修正后）：成交不释放保证金回 Available，只做 OrderReserved -> PositionReserved 迁移。
// 幂等：相同 idemKey 重复调用不重复转移。
func (m *Manager) ReleaseFill(ctx context.Context, orderID, fillIndex string, fillQty, orderQty, marginPerQty *big.Int, idemKey string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.fillOrderTx(ctx, tx, orderID, idemKey, fillQty); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleaseCancel 撤单：只释放剩余未成交部分的 OrderReserved -> Available，已成交仓位保证金不动。
func (m *Manager) ReleaseCancel(ctx context.Context, orderID string, idemKey string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.releaseCancelTx(ctx, tx, orderID, idemKey); err != nil {
		return err
	}
	return tx.Commit()
}

// ReleasePosition 平仓释放接口（未来平仓业务接入点）：PositionReserved -> Available。
//
// 本次不实现完整平仓业务，但保留清晰的释放入口：refID 为可靠业务 ID（如平仓成交 ID），
// 与 amount 一起构成幂等键，避免重复释放。
func (m *Manager) ReleasePosition(ctx context.Context, user, symbol string, amount *big.Int, refID string) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := m.releasePositionTx(ctx, tx, user, symbol, amount, refID); err != nil {
		return err
	}
	return tx.Commit()
}

// LedgerEntry 返回指定用户的资金流水。
type LedgerEntry struct {
	ID                    int64
	UserAddr              string
	OrderID               string
	Kind                  string
	Amount                *big.Int
	IdemKey               string
	BalanceAfter          *big.Int
	OrderReservedAfter    *big.Int
	PositionReservedAfter *big.Int
	CreatedAt             time.Time
}

// Ledger 查流水（调试/对账）。
func (m *Manager) Ledger(ctx context.Context, user string, limit int) ([]LedgerEntry, error) {
	rows, err := m.db.QueryContext(ctx, `
		SELECT id, user_addr, COALESCE(order_id,''), kind, amount, idem_key,
		       balance_after, reserved_after, position_reserved_after, created_at
		FROM margin_ledger WHERE user_addr=$1 ORDER BY id DESC LIMIT $2`, user, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LedgerEntry
	for rows.Next() {
		var e LedgerEntry
		var amountStr, bal, res, posRes string
		if err := rows.Scan(&e.ID, &e.UserAddr, &e.OrderID, &e.Kind, &amountStr,
			&e.IdemKey, &bal, &res, &posRes, &e.CreatedAt); err != nil {
			return nil, err
		}
		e.Amount = parseBigOrZeroStr(amountStr)
		e.BalanceAfter = parseBigOrZeroStr(bal)
		e.OrderReservedAfter = parseBigOrZeroStr(res)
		e.PositionReservedAfter = parseBigOrZeroStr(posRes)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------- 以下在事务内执行 ----------

func (m *Manager) reserveTx(ctx context.Context, tx *sql.Tx, user, orderID string, amount, orderQty *big.Int, idemKey string) error {
	if amount.Sign() <= 0 {
		return errors.New("reserve amount must be positive")
	}
	if orderQty == nil || orderQty.Sign() <= 0 {
		return errors.New("reserve orderQty must be positive")
	}

	// 幂等：相同 idemKey 已存在则直接返回成功。
	exists, err := m.ledgerKeyExists(ctx, tx, idemKey)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO account_margin (user_addr, balance, reserved, position_reserved)
		VALUES ($1,'0','0','0')
		ON CONFLICT (user_addr) DO NOTHING`, user); err != nil {
		return err
	}

	balance, orderRes, posRes, err := m.lockAccount(ctx, tx, user)
	if err != nil {
		return err
	}
	available := new(big.Int).Sub(new(big.Int).Sub(balance, orderRes), posRes)

	if available.Cmp(amount) < 0 {
		return fmt.Errorf("%w: available=%s need=%s", ErrInsufficientMargin, available.String(), amount.String())
	}

	newOrderRes := new(big.Int).Add(orderRes, amount)
	if _, err := tx.ExecContext(ctx, `
		UPDATE account_margin SET reserved=$1, updated_at=NOW() WHERE user_addr=$2`,
		newOrderRes.String(), user); err != nil {
		return err
	}

	// 预约记录：order_qty/remaining_qty 是订单数量，margin_per_qty = amount/orderQty。
	// amount = orderQty*price*USDTScale/Leverage，因此对 orderQty 整除，无截断损失。
	// reserved_amount 为当前未成交部分的 OrderReserved；position_reserved_amount 为已转入仓位累计。
	marginPerQty := new(big.Int).Div(amount, orderQty)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO margin_reservations
			(order_id, user_addr, symbol, order_qty, remaining_qty, margin_per_qty,
			 reserved_amount, position_reserved_amount, status)
		VALUES ($1,$2,$3,$4,$5,$6,$7,'0','OPEN')
		ON CONFLICT (order_id) DO NOTHING`,
		orderID, user, DefaultSymbol, orderQty.String(), orderQty.String(),
		marginPerQty.String(), amount.String()); err != nil {
		return err
	}

	return m.appendLedgerTx(ctx, tx, user, orderID, KindReserve, amount, idemKey,
		balance, newOrderRes, posRes)
}

// fillOrderTx 把一笔成交对应的保证金从 OrderReserved 迁到 PositionReserved。
// 幂等键由调用方给出（fill:<orderID>:<fillID>）。
func (m *Manager) fillOrderTx(ctx context.Context, tx *sql.Tx, orderID, idemKey string, fillQty *big.Int) error {
	if fillQty == nil || fillQty.Sign() <= 0 {
		return nil
	}
	exists, err := m.ledgerKeyExists(ctx, tx, idemKey)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	var userAddr, symbol, remainingStr, marginPerQtyStr, reservedStr, posResAmtStr string
	if err := tx.QueryRowContext(ctx, `
		SELECT user_addr, symbol, remaining_qty, margin_per_qty,
		       reserved_amount, position_reserved_amount
		FROM margin_reservations WHERE order_id=$1 AND status='OPEN' FOR UPDATE`,
		orderID).Scan(&userAddr, &symbol, &remainingStr, &marginPerQtyStr,
		&reservedStr, &posResAmtStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrReservationNotFound
		}
		return err
	}
	remaining := parseBigOrZeroStr(remainingStr)
	marginPerQty := parseBigOrZeroStr(marginPerQtyStr)
	reservedAmt := parseBigOrZeroStr(reservedStr)
	posResAmt := parseBigOrZeroStr(posResAmtStr)

	// 成交数量不得超过预约剩余量（幂等保护，避免超量迁移）。
	q := new(big.Int).Set(fillQty)
	if q.Cmp(remaining) > 0 {
		q = new(big.Int).Set(remaining)
	}
	if q.Sign() <= 0 {
		return nil
	}

	// 迁移量 = margin_per_qty * 成交数量；不越过当前 OrderReserved。
	move := new(big.Int).Mul(marginPerQty, q)
	if move.Cmp(reservedAmt) > 0 {
		move = new(big.Int).Set(reservedAmt)
	}

	newRemaining := new(big.Int).Sub(remaining, q)
	newReservedAmt := new(big.Int).Sub(reservedAmt, move)
	status := "OPEN"
	if newRemaining.Sign() <= 0 {
		// 完全成交：把剩余 OrderReserved（含取整 dust）一并转入仓位，仓位保证金不受损失。
		move = new(big.Int).Add(move, newReservedAmt)
		newReservedAmt = big.NewInt(0)
		newRemaining = big.NewInt(0)
		status = "CLOSED"
	}
	newPosResAmt := new(big.Int).Add(posResAmt, move)

	if _, err := tx.ExecContext(ctx, `
		UPDATE margin_reservations
		SET remaining_qty=$1, reserved_amount=$2, position_reserved_amount=$3,
		    status=$4, updated_at=NOW()
		WHERE order_id=$5`,
		newRemaining.String(), newReservedAmt.String(), newPosResAmt.String(),
		status, orderID); err != nil {
		return err
	}

	// 账户桶：OrderReserved -> PositionReserved（Available 不变）。
	balance, orderRes, curPosRes, err := m.lockAccount(ctx, tx, userAddr)
	if err != nil {
		return err
	}
	newOrderRes := new(big.Int).Sub(orderRes, move)
	if newOrderRes.Sign() < 0 {
		newOrderRes = big.NewInt(0)
	}
	newPosRes := new(big.Int).Add(curPosRes, move)
	if _, err := tx.ExecContext(ctx, `
		UPDATE account_margin SET reserved=$1, position_reserved=$2, updated_at=NOW()
		WHERE user_addr=$3`,
		newOrderRes.String(), newPosRes.String(), userAddr); err != nil {
		return err
	}

	// 仓位级追踪：同一 (user, symbol) 累加。
	if err := m.bumpPositionMarginTx(ctx, tx, userAddr, symbol, move); err != nil {
		return err
	}

	return m.appendLedgerTx(ctx, tx, userAddr, orderID, KindFillToPosition, move, idemKey,
		balance, newOrderRes, newPosRes)
}

func (m *Manager) releaseCancelTx(ctx context.Context, tx *sql.Tx, orderID, idemKey string) error {
	exists, err := m.ledgerKeyExists(ctx, tx, idemKey)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	var userAddr, reservedStr string
	if err := tx.QueryRowContext(ctx, `
		SELECT user_addr, reserved_amount FROM margin_reservations
		WHERE order_id=$1 AND status='OPEN' FOR UPDATE`, orderID).Scan(&userAddr, &reservedStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAlreadyReleased
		}
		return err
	}
	release := parseBigOrZeroStr(reservedStr)

	// 关闭预约：只清 OrderReserved 部分，position_reserved_amount 保留（已成交仓位）。
	if _, err := tx.ExecContext(ctx, `
		UPDATE margin_reservations
		SET status='CLOSED', remaining_qty='0', reserved_amount='0', updated_at=NOW()
		WHERE order_id=$1`, orderID); err != nil {
		return err
	}

	balance, orderRes, posRes, err := m.lockAccount(ctx, tx, userAddr)
	if err != nil {
		return err
	}
	newOrderRes := new(big.Int).Sub(orderRes, release)
	if newOrderRes.Sign() < 0 {
		newOrderRes = big.NewInt(0)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE account_margin SET reserved=$1, updated_at=NOW() WHERE user_addr=$2`,
		newOrderRes.String(), userAddr); err != nil {
		return err
	}

	return m.appendLedgerTx(ctx, tx, userAddr, orderID, KindReleaseCancel, release, idemKey,
		balance, newOrderRes, posRes)
}

func (m *Manager) releasePositionTx(ctx context.Context, tx *sql.Tx, user, symbol string, amount *big.Int, refID string) error {
	if symbol == "" {
		symbol = DefaultSymbol
	}
	if amount == nil || amount.Sign() <= 0 {
		return nil
	}
	idemKey := fmt.Sprintf(IdemReleasePos, user, refID)
	exists, err := m.ledgerKeyExists(ctx, tx, idemKey)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	balance, orderRes, posRes, err := m.lockAccount(ctx, tx, user)
	if err != nil {
		if errors.Is(err, ErrAccountNotFound) {
			return ErrAccountNotFound
		}
		return err
	}
	newPosRes := new(big.Int).Sub(posRes, amount)
	if newPosRes.Sign() < 0 {
		newPosRes = big.NewInt(0)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE account_margin SET position_reserved=$1, updated_at=NOW() WHERE user_addr=$2`,
		newPosRes.String(), user); err != nil {
		return err
	}
	if err := m.bumpPositionMarginTx(ctx, tx, user, symbol, new(big.Int).Neg(amount)); err != nil {
		return err
	}

	return m.appendLedgerTx(ctx, tx, user, "", KindReleasePosition, amount, idemKey,
		balance, orderRes, newPosRes)
}

func (m *Manager) depositTx(ctx context.Context, tx *sql.Tx, user string, amount *big.Int, idemKey string) error {
	exists, err := m.ledgerKeyExists(ctx, tx, idemKey)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO account_margin (user_addr, balance, reserved, position_reserved)
		VALUES ($1,'0','0','0')
		ON CONFLICT (user_addr) DO NOTHING`, user); err != nil {
		return err
	}

	balance, orderRes, posRes, err := m.lockAccount(ctx, tx, user)
	if err != nil {
		return err
	}
	newBalance := new(big.Int).Add(balance, amount)
	if _, err := tx.ExecContext(ctx, `
		UPDATE account_margin SET balance=$1, updated_at=NOW() WHERE user_addr=$2`,
		newBalance.String(), user); err != nil {
		return err
	}
	return m.appendLedgerTx(ctx, tx, user, "", KindDeposit, amount, idemKey,
		newBalance, orderRes, posRes)
}

// ---------- 事务内小工具 ----------

func (m *Manager) ledgerKeyExists(ctx context.Context, tx *sql.Tx, idemKey string) (bool, error) {
	var exists bool
	err := tx.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM margin_ledger WHERE idem_key=$1)`, idemKey).Scan(&exists)
	return exists, err
}

// lockAccount 对账户行加行锁并返回三个桶。
func (m *Manager) lockAccount(ctx context.Context, tx *sql.Tx, user string) (balance, orderRes, posRes *big.Int, err error) {
	var balStr, resStr, posStr string
	err = tx.QueryRowContext(ctx, `
		SELECT balance, reserved, position_reserved FROM account_margin
		WHERE user_addr=$1 FOR UPDATE`, user).Scan(&balStr, &resStr, &posStr)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, nil, ErrAccountNotFound
		}
		return nil, nil, nil, err
	}
	return parseBigOrZeroStr(balStr), parseBigOrZeroStr(resStr), parseBigOrZeroStr(posStr), nil
}

// bumpPositionMarginTx 对 (user, symbol) 的仓位占用保证金做增量（可正可负），不得低于 0。
func (m *Manager) bumpPositionMarginTx(ctx context.Context, tx *sql.Tx, user, symbol string, delta *big.Int) error {
	if symbol == "" {
		symbol = DefaultSymbol
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO position_margin (user_addr, symbol, reserved_amount)
		VALUES ($1,$2,'0')
		ON CONFLICT (user_addr, symbol) DO NOTHING`, user, symbol); err != nil {
		return err
	}
	var curStr string
	if err := tx.QueryRowContext(ctx, `
		SELECT reserved_amount FROM position_margin
		WHERE user_addr=$1 AND symbol=$2 FOR UPDATE`, user, symbol).Scan(&curStr); err != nil {
		return err
	}
	cur := parseBigOrZeroStr(curStr)
	next := new(big.Int).Add(cur, delta)
	if next.Sign() < 0 {
		next = big.NewInt(0)
	}
	_, err := tx.ExecContext(ctx, `
		UPDATE position_margin SET reserved_amount=$1, updated_at=NOW()
		WHERE user_addr=$2 AND symbol=$3`, next.String(), user, symbol)
	return err
}

func (m *Manager) appendLedgerTx(ctx context.Context, tx *sql.Tx, user, orderID, kind string, amount *big.Int, idemKey string, balanceAfter, orderReservedAfter, positionReservedAfter *big.Int) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO margin_ledger
			(user_addr, order_id, kind, amount, idem_key, balance_after, reserved_after, position_reserved_after)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`,
		user, orderID, kind, amount.String(), idemKey,
		balanceAfter.String(), orderReservedAfter.String(), positionReservedAfter.String())
	return err
}

// ---------- 成交钩子（store.FillMarginHook） ----------

// OnFill 实现 store.FillMarginHook：在 FILL 落库的同一 PG 事务内，对 maker/taker
// 各自的预约做 OrderReserved -> PositionReserved 迁移。以 (orderID, fillID) 为幂等键，
// 重复消费同一 Fill 不会重复转移。
func (m *Manager) OnFill(ctx context.Context, tx *sql.Tx, fillID int64, makerOrderID, takerOrderID, qty string) error {
	fillQty := parseBigOrZeroStr(qty)
	if fillQty.Sign() <= 0 {
		return nil
	}
	fillIDStr := strconv.FormatInt(fillID, 10)
	for _, orderID := range []string{makerOrderID, takerOrderID} {
		if orderID == "" {
			continue
		}
		key := fmt.Sprintf(IdemFill, orderID, fillIDStr)
		if err := m.fillOrderTx(ctx, tx, orderID, key, fillQty); err != nil {
			// 预约缺失（如无保证金记录的合成/重放单）跳过，不阻断成交落库；
			// 其它错误向上冒泡，触发撮合层隔离。
			if errors.Is(err, ErrReservationNotFound) {
				continue
			}
			return err
		}
	}
	return nil
}

// OnPositionChange 在 Position 与 Fill applied 标记的同一事务内释放平仓保证金。
// closeQty 是本 Fill 实际减少的仓位数量（不是订单请求量）；按 current position_margin
// 与 oldQty 的比例计算，完全平仓时释放全部余额，避免多次整除残留。
func (m *Manager) OnPositionChange(ctx context.Context, tx *sql.Tx, fillID int64, user, symbol string, oldQty, closeQty *big.Int) error {
	if oldQty == nil || closeQty == nil || oldQty.Sign() <= 0 || closeQty.Sign() <= 0 {
		return nil
	}
	if closeQty.Cmp(oldQty) > 0 {
		closeQty = new(big.Int).Set(oldQty)
	}
	refID := "fill:" + strconv.FormatInt(fillID, 10)
	idemKey := fmt.Sprintf(IdemReleasePos, user, refID)
	exists, err := m.ledgerKeyExists(ctx, tx, idemKey)
	if err != nil || exists {
		return err
	}

	if symbol == "" {
		symbol = DefaultSymbol
	}
	var reservedStr string
	if err := tx.QueryRowContext(ctx, `
		SELECT reserved_amount FROM position_margin
		WHERE user_addr=$1 AND symbol=$2 FOR UPDATE`, user, symbol).Scan(&reservedStr); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	reserved := parseBigOrZeroStr(reservedStr)
	release := new(big.Int).Set(reserved)
	if closeQty.Cmp(oldQty) < 0 {
		release.Mul(reserved, closeQty)
		release.Div(release, oldQty)
	}
	if release.Sign() <= 0 {
		return nil
	}
	return m.releasePositionTx(ctx, tx, user, symbol, release, refID)
}

// Compile-time interface check: Manager implements store.FillMarginHook.
var _ interface {
	OnFill(context.Context, *sql.Tx, int64, string, string, string) error
} = (*Manager)(nil)

// ---------- 小工具 ----------

func parseBigOrZeroStr(s string) *big.Int {
	if s == "" {
		return big.NewInt(0)
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return big.NewInt(0)
	}
	return n
}
