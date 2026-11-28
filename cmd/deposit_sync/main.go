// Command deposit_sync 把 FelixDealer.Deposit 事件同步到 PostgreSQL 保证金账本。
//
// 用法：
//
//	# 历史补录（扫描到 latest-confirmations 后退出）
//	DEPOSIT_START_BLOCK=<部署区块> go run ./cmd/deposit_sync -once
//
//	# 常驻增量同步
//	go run ./cmd/deposit_sync
//
// 仅读取链上事件并调用现有幂等入账接口（margin.Manager.Deposit），
// 不发送任何链上交易，也不会直接 UPDATE account_margin。
package main

import (
	"context"
	"flag"
	"log"
	"math/big"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/depositsync"
	"github.com/chantrumps/felix-perp-api/pkg/margin"

	"felix-perp-engine/pkg/contracts"
	"felix-perp-engine/pkg/indexer"

	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/config"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/joho/godotenv"
)

// marginSink 把扫描到的 Deposit 事件写入保证金账本（幂等键由扫描器给出）。
type marginSink struct {
	mgr *margin.Manager
}

func (s *marginSink) CreditDeposit(ctx context.Context, user string, amount *big.Int, idemKey string) error {
	return s.mgr.Deposit(ctx, user, amount, idemKey)
}

func envInt64(key string, def int64) int64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func envUint64(key string, def uint64) uint64 {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func main() {
	configPath := flag.String("config", "../felix-perp-orderbook/config.yaml", "path to config.yaml (Postgres DSN)")
	once := flag.Bool("once", false, "scan once and exit (historical backfill)")
	interval := flag.Duration("interval", 30*time.Second, "polling interval when running continuously")
	startBlock := flag.Int64("start-block", envInt64("DEPOSIT_START_BLOCK", 0), "first block to scan (DEX deploy block for backfill)")
	confirmations := flag.Uint64("confirmations", envUint64("DEPOSIT_CONFIRMATIONS", 12), "confirmations required before crediting")
	logChunk := flag.Uint64("log-chunk", envUint64("DEPOSIT_LOG_CHUNK", 0), "eth_getLogs block span (0 = default 5000; free RPC tiers often need 10)")
	chunkPause := flag.Duration("chunk-pause", 0, "throttle pause between eth_getLogs chunks (e.g. 80ms)")
	flag.Parse()

	_ = godotenv.Load()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	rpcURL := os.Getenv("RPC_URL")
	dexAddr := os.Getenv("DEX_ADDR")
	if rpcURL == "" || !common.IsHexAddress(dexAddr) {
		log.Fatalf("RPC_URL and DEX_ADDR must be set (no fallback; refuse to guess)")
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	store, err := depositsync.New(cfg.Postgres.DSN)
	if err != nil {
		log.Fatalf("deposit store: %v", err)
	}
	defer store.Close()
	if err := store.EnsureSchema(ctx); err != nil {
		log.Fatalf("ensure deposit schema: %v", err)
	}

	mgr, err := margin.New(cfg.Postgres.DSN)
	if err != nil {
		log.Fatalf("margin manager: %v", err)
	}
	defer mgr.Close()

	eth, err := ethclient.DialContext(ctx, rpcURL)
	if err != nil {
		log.Fatalf("dial rpc: %v", err)
	}
	defer eth.Close()

	dex := common.HexToAddress(dexAddr)
	dexBinding, err := contracts.NewFelixPerpDEX(dex, eth)
	if err != nil {
		log.Fatalf("dex binding: %v", err)
	}

	reader := &indexer.EthChainReader{Eth: eth, DEXAddr: dex, DEX: dexBinding, DepositLogChunk: *logChunk, DepositChunkPause: *chunkPause}
	scanner := indexer.NewDepositScanner(reader, &marginSink{mgr: mgr}, store, indexer.DepositScannerConfig{
		Confirmations: *confirmations,
		StartBlock:    uint64(*startBlock),
	})

	log.Printf("[deposit-sync] dex=%s start_block=%d confirmations=%d once=%v",
		dex.Hex(), *startBlock, *confirmations, *once)

	for {
		n, err := scanner.ScanOnce(ctx)
		if err != nil {
			// 重组或账务错误必须 fail-closed：记录后退出，交人工对账。
			log.Fatalf("[deposit-sync] scan failed (fail-closed): %v", err)
		}
		block, hash, ok, err := store.GetDepositProgress(ctx)
		if err != nil {
			log.Fatalf("[deposit-sync] read progress: %v", err)
		}
		log.Printf("[deposit-sync] credited=%d cursor=%d ok=%v hash=%s", n, block, ok, hash)

		if *once {
			return
		}
		select {
		case <-ctx.Done():
			log.Printf("[deposit-sync] stopped")
			return
		case <-time.After(*interval):
		}
	}
}
