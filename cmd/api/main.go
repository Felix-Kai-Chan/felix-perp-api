package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"math/big"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/api"
	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/service"

	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/config"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"

	"github.com/ethereum/go-ethereum/common"
	"github.com/joho/godotenv"
)

func main() {
	configPath := flag.String("config", "../felix-perp-orderbook/config.yaml", "path to config.yaml")
	flag.Parse()

	_ = godotenv.Load()

	log.Println(" FelixPerp API gateway starting...")

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf(" load config: %v", err)
	}

	ob := book.NewOrderbook()
	m := matcher.NewMatcher(ob)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	st, err := store.New(ctx, cfg, ob)
	if err != nil {
		log.Fatalf(" init store: %v", err)
	}
	defer st.Close()

	m.SetStore(st)

	if err := st.RebuildBook(ctx); err != nil {
		log.Fatalf(" rebuild book: %v", err)
	}

	go st.Run(ctx)

	// ---- EIP-712 验签器（ChainID/合约地址来自配置） ----
	if cfg.Dex.ChainID <= 0 {
		log.Fatalf("invalid config: dex.chain_id must be set (>0)")
	}
	if !common.IsHexAddress(cfg.Dex.ContractAddress) {
		log.Fatalf("invalid config: dex.contract_address must be a valid hex address")
	}
	chainID := big.NewInt(cfg.Dex.ChainID)
	dexAddr := common.HexToAddress(cfg.Dex.ContractAddress)
	verifier := auth.NewVerifier(chainID, dexAddr)

	// ---- 保证金管理器（复用同一 PG DSN） ----
	marginMgr, err := margin.New(cfg.Postgres.DSN)
	if err != nil {
		log.Fatalf(" init margin manager: %v", err)
	}
	defer marginMgr.Close()
	if err := marginMgr.EnsureSchema(ctx); err != nil {
		log.Fatalf(" margin schema: %v", err)
	}

	// ---- Service 层统一编排 ----
	svc := service.NewService(verifier, marginMgr, ob, m, st, chainID, dexAddr)

	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = cfg.ListenAddr
	}
	if addr == "" {
		addr = ":8080"
	}

	apiSrv := api.New(svc)
	apiSrv.SetStore(ob, marginMgr, st)
	mux := http.NewServeMux()
	apiSrv.RegisterMux(mux)

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf(" HTTP API listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf(" http server: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case <-ctx.Done():
	case <-sigCh:
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	_ = srv.Shutdown(shutdownCtx)

	log.Println(" API gateway stopped")
}
