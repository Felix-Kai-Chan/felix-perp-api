// Package depositsync 负责把链上 FelixDealer.Deposit 事件持久化到保证金账本。
//
// 设计要点（与 engine/pkg/indexer 的 DepositScanner 配合）：
//   - 入账复用 margin.Manager.Deposit（单事务：更新 account_margin + 写 margin_ledger）；
//   - 幂等由 margin_ledger.idem_key UNIQUE 保证，本包只负责扫描进度与事件审计；
//   - 进度表只推进到 latest-Confirmations，并记录该区块哈希用于重组检测。
package depositsync

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"felix-perp-engine/pkg/indexer"
)

// Store 持久化 Deposit 扫描进度与已处理事件（审计用）。
type Store struct {
	db *sql.DB
}

// New 用与 margin.Manager 相同的 DSN 打开连接。
func New(dsn string) (*Store, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("parse dsn: %w", err)
	}
	db := stdlib.OpenDB(*cfg)
	db.SetMaxOpenConns(4)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// EnsureSchema 创建进度表与事件审计表（幂等）。
func (s *Store) EnsureSchema(ctx context.Context) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS deposit_progress (
			id          INT PRIMARY KEY DEFAULT 1,
			last_block  BIGINT NOT NULL DEFAULT 0,
			block_hash  TEXT NOT NULL DEFAULT '',
			updated_at  TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`,
		// 事件审计：主键 (tx_hash, log_index) 保证同一日志只记录一次；
		// idem_key 与 margin_ledger.idem_key 同构，便于双向核对。
		`CREATE TABLE IF NOT EXISTS deposit_events (
			tx_hash      TEXT NOT NULL,
			log_index    BIGINT NOT NULL,
			user_addr    TEXT NOT NULL,
			amount       NUMERIC NOT NULL,
			block_number BIGINT NOT NULL,
			block_hash   TEXT NOT NULL,
			idem_key     TEXT NOT NULL UNIQUE,
			created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),
			PRIMARY KEY (tx_hash, log_index)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_deposit_events_user
			ON deposit_events (user_addr)`,
	}
	for _, q := range stmts {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("ensure deposit schema: %w", err)
		}
	}
	return nil
}

// GetDepositProgress 读取上次扫描的安全区块与哈希；无记录时 ok=false。
func (s *Store) GetDepositProgress(ctx context.Context) (uint64, string, bool, error) {
	var block int64
	var hash string
	err := s.db.QueryRowContext(ctx,
		`SELECT last_block, block_hash FROM deposit_progress WHERE id=1`).Scan(&block, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, err
	}
	if block < 0 {
		return 0, "", false, nil
	}
	return uint64(block), hash, true, nil
}

// SetDepositProgress 写入扫描进度。
func (s *Store) SetDepositProgress(ctx context.Context, block uint64, hash string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO deposit_progress (id, last_block, block_hash, updated_at)
		VALUES (1,$1,$2,NOW())
		ON CONFLICT (id) DO UPDATE
		SET last_block=EXCLUDED.last_block, block_hash=EXCLUDED.block_hash, updated_at=NOW()`,
		int64(block), hash)
	if err != nil {
		return fmt.Errorf("set deposit progress: %w", err)
	}
	return nil
}

// RecordDepositEvent 记录已处理事件。返回 true 表示本次新记录（首次消费）。
func (s *Store) RecordDepositEvent(ctx context.Context, ev indexer.DepositEvent, idemKey string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO deposit_events
			(tx_hash, log_index, user_addr, amount, block_number, block_hash, idem_key)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		ON CONFLICT DO NOTHING`,
		ev.TxHash.Hex(), int64(ev.LogIndex), ev.User.Hex(), ev.Amount.String(),
		int64(ev.BlockNumber), ev.BlockHash.Hex(), idemKey)
	if err != nil {
		return false, fmt.Errorf("record deposit event %s: %w", idemKey, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// DepositRecord 是充值事件的审计视图（金额为链上 USDT 1e18 整数）。
type DepositRecord struct {
	TxHash      string
	LogIndex    int64
	Amount      string
	BlockNumber int64
	BlockHash   string
	CreatedAt   time.Time
}

// ListByUser 返回某地址最近的链上充值事件，按区块号/日志序号倒序。
// 地址大小写不敏感（deposit_events.user_addr 存储为 EIP-55 校验和）。
func (s *Store) ListByUser(ctx context.Context, user string, limit int) ([]DepositRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT tx_hash, log_index, COALESCE(amount,0)::text, block_number, block_hash, created_at
		FROM deposit_events
		WHERE lower(user_addr) = lower($1)
		ORDER BY block_number DESC, log_index DESC
		LIMIT $2`, user, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DepositRecord, 0)
	for rows.Next() {
		var d DepositRecord
		if err := rows.Scan(&d.TxHash, &d.LogIndex, &d.Amount, &d.BlockNumber, &d.BlockHash, &d.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SumCreditedByUser 返回某用户已记录的链上 Deposit 累计额（审计口径，非权威余额）。
func (s *Store) SumCreditedByUser(ctx context.Context, user string) (*big.Int, error) {
	var sumStr sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(amount),0)::text FROM deposit_events WHERE user_addr=$1`, user).Scan(&sumStr)
	if err != nil {
		return nil, err
	}
	out, ok := new(big.Int).SetString(sumStr.String, 10)
	if !ok {
		return nil, fmt.Errorf("bad sum %q", sumStr.String)
	}
	return out, nil
}

var _ indexer.DepositProgress = (*Store)(nil)
