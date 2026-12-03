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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/api"
	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/depositsync"
	"github.com/chantrumps/felix-perp-api/pkg/keeper"
	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/marketdata"
	"github.com/chantrumps/felix-perp-api/pkg/marketdata/stocks"
	"github.com/chantrumps/felix-perp-api/pkg/service"

	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/config"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/joho/godotenv"
	"github.com/redis/go-redis/v9"

	"felix-perp-engine/pkg/contracts"
	"felix-perp-engine/pkg/price"
)

// formalGateway 组装正式 Service 的写入与只读入口，满足 api.OrderGateway，
// 供 cmd/api 生产切换使用。OrderEntry 负责 PlaceOrder/CancelOrder，
// OrderQueryService 负责全部读路径；两者共享同一数据库与 Store。
type formalGateway struct {
	*service.OrderEntry
	*service.OrderQueryService
}

var _ api.OrderGateway = (*formalGateway)(nil)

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

	// ---- Outbox → Kafka 真实投递（可选，单实例） ----
	// 只有 broker 确认后才更新 published_at；未启用时事件保持未发布，不会被误标记。
	if cfg.Kafka.Enabled {
		kpub, kerr := store.NewKafkaPublisher(store.KafkaPublisherConfig{
			Brokers:         cfg.Kafka.Brokers,
			Topic:           cfg.Kafka.Topic,
			ClientID:        cfg.Kafka.ClientID,
			DeliveryTimeout: time.Duration(cfg.Kafka.DeliveryTimeout) * time.Millisecond,
		})
		if kerr != nil {
			log.Fatalf(" init kafka publisher: %v", kerr)
		}
		st.SetPublisher(kpub)
		defer kpub.Close()
		log.Printf("[outbox] kafka delivery enabled: brokers=%v topic=%s", cfg.Kafka.Brokers, cfg.Kafka.Topic)
	} else {
		log.Printf("[outbox] kafka delivery disabled: outbox events stay unpublished until a publisher is configured")
	}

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

	// ---- Service 层统一编排：正式 Service 接管写路径 ----
	repo := service.NewPGOrderRepository(st.DB())
	querySvc := service.NewOrderQueryService(st.DB())
	entry := service.NewProductionOrderEntry(verifier, repo, querySvc, marginMgr, m, st, ob)

	// A. 启动恢复：必须在 API 接受交易请求前完成；失败则阻止服务启动。
	recoverer := service.NewRecoveryCoordinator(
		st.DB(), repo, st,
		service.NewCancelPort(st, ob, repo, marginMgr),
		marginMgr, st,
	)
	report, err := recoverer.Recover(ctx)
	if err != nil {
		log.Fatalf(" startup recovery: %v", err)
	}
	log.Printf(" startup recovery done: claimed=%d finalized=%d rolled_back=%d uncertain=%d fill_recovered=%d cancel_release_pending=%d cancel_release_done=%d",
		report.ClaimedOrders, report.FinalizedOrders, report.RolledBackClaims, report.UncertainClaims,
		report.RecoveredFills, report.CancelReleasePending, report.CancelReleaseDone)

	// 正式写路径与只读路径统一为新 Service，不再绑定旧 *service.Service。
	gw := &formalGateway{OrderEntry: entry, OrderQueryService: querySvc}

	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = cfg.ListenAddr
	}
	if addr == "" {
		addr = ":8082"
	}

	apiSrv := api.New(gw)
	apiSrv.SetStore(ob, marginMgr, st)

	// BTC-PERP 下单签名所需的链上身份：直接取自 config.yaml 的 dex 段，
	// 供前端 GET /api/trade/config 自动读取，避免构建期环境变量与后端不一致。
	tradeTaker := strings.TrimSpace(os.Getenv("FELIX_TAKER_ADDR"))
	if tradeTaker == "" {
		tradeTaker = cfg.Dex.ContractAddress
	}
	tradeFeeRate := strings.TrimSpace(os.Getenv("FELIX_FEE_RATE"))
	if tradeFeeRate == "" {
		tradeFeeRate = "0"
	}
	apiSrv.SetTradeConfig(&api.TradeConfig{
		ChainID:           cfg.Dex.ChainID,
		VerifyingContract: cfg.Dex.ContractAddress,
		BaseToken:         cfg.Dex.BaseToken,
		QuoteToken:        cfg.Dex.QuoteToken,
		Taker:             tradeTaker,
		FeeRate:           tradeFeeRate,
	})

	// ---- 只读接口鉴权：钱包签名登录 -> 短期 token ----
	authSecret := []byte(strings.TrimSpace(os.Getenv("AUTH_TOKEN_SECRET")))
	if len(authSecret) == 0 {
		authSecret = auth.RandomSecret()
		log.Printf("[auth] AUTH_TOKEN_SECRET not set; using ephemeral secret (tokens invalid after restart)")
	}
	authTTL := time.Duration(envInt("AUTH_TOKEN_TTL_SECONDS", 3600)) * time.Second
	requireReadAuth := parseBoolEnv("READ_AUTH_REQUIRED") || strings.EqualFold(strings.TrimSpace(os.Getenv("APP_ENV")), "production")
	apiSrv.SetSession(auth.NewSession(authSecret, authTTL, cfg.Dex.ChainID), requireReadAuth)
	log.Printf("[auth] read-auth required=%v ttl=%s", requireReadAuth, authTTL)

	// 链上充值记录（只读审计视图）：与 deposit_sync 共用同一 PG DSN。
	// 打不开也不阻断 API 启动，仅 /api/deposits 返回 503。
	if depStore, derr := depositsync.New(cfg.Postgres.DSN); derr != nil {
		log.Printf(" deposit store unavailable for /api/deposits: %v", derr)
	} else {
		defer depStore.Close()
		if e := depStore.EnsureSchema(ctx); e != nil {
			log.Printf(" deposit schema ensure (api read path): %v", e)
		}
		apiSrv.SetDeposits(depStore)
	}

	// Bot 配置管理（阶段 A）
	botStore := service.NewBotConfigStore(st.DB())
	if err := botStore.EnsureSchema(ctx); err != nil {
		log.Fatalf(" bot config schema: %v", err)
	}
	if err := botStore.SeedDefaults(ctx); err != nil {
		log.Fatalf(" bot config seed: %v", err)
	}
	apiSrv.SetBotStore(botStore)
	log.Printf("[api] bot config store ready")

	// ---- 只读行情（Stage 3）：Crypto 走本地 Python 行情服务，Stocks 走 Alpaca ----
	// 与交易链路完全隔离：不读写 MarkPriceOracle、不参与保证金/强平/资金费计算。
	marketSvc := marketdata.New(marketdata.Config{
		CryptoBaseURL:   os.Getenv("MARKET_DATA_BASE_URL"),
		UpstreamTimeout: time.Duration(envInt("MARKET_DATA_TIMEOUT_SECONDS", 5)) * time.Second,
	})
	if stockCfg := stocks.ConfigFromEnv(); stockCfg.Provider == "alpaca" && stockCfg.KeyID != "" && stockCfg.Secret != "" {
		provider := stocks.New(stockCfg)
		marketSvc.SetStocksProvider(provider)
		_, coverage, note := provider.Capabilities()
		log.Printf("[market] stock provider=alpaca coverage=%s (%s)", coverage, note)
	} else {
		// Alpaca 未配置：使用无密钥 Yahoo Finance 回退，保证美股个股报价与 K 线可用；
		// 指数仍需 Nasdaq 授权，保持不可用。
		marketSvc.SetStocksProvider(stocks.NewYahoo())
		log.Printf("[market] stock provider=yahoo (fallback, no API key); set ALPACA_KEY_ID / ALPACA_SECRET to use Alpaca")
	}
	apiSrv.SetMarketData(marketSvc)
	log.Printf("[market] crypto market data source: %s", marketBaseURLForLog())

	// ---- 标记价格预言机只读绑定（供 /api/margin 与 /api/price 使用） ----
	// MARK_ORACLE_ADDR 来自环境变量；未配置时相关接口返回 503。
	if markOracleAddr := os.Getenv("MARK_ORACLE_ADDR"); markOracleAddr != "" && common.IsHexAddress(markOracleAddr) {
		rpcURL := os.Getenv("RPC_URL")
		if rpcURL == "" {
			rpcURL = "http://localhost:8545"
		}
		moEth, derr := ethclient.Dial(rpcURL)
		if derr != nil {
			log.Printf("[api] mark oracle dial rpc failed: %v", derr)
		} else {
			defer moEth.Close()
			mo, cerr := contracts.NewMarkPriceOracle(common.HexToAddress(markOracleAddr), moEth)
			if cerr != nil {
				log.Printf("[api] mark oracle bind failed: %v", cerr)
			} else {
				apiSrv.SetOracle(price.NewOracleAdapter(mo))
				log.Printf("[api] mark price oracle bound: %s", markOracleAddr)
			}
		}
	} else {
		log.Printf("[api] MARK_ORACLE_ADDR not set; /api/margin and /api/price will return 503")
	}

	// ---- Keeper 盈利只读接口（opt-in，KEEPER_PROFIT_ENABLE=1） ----
	// 后台刷新 -> Redis，请求路径只读缓存、不碰 RPC，避免限流导致 503。
	if os.Getenv("KEEPER_PROFIT_ENABLE") == "1" {
		krpc := os.Getenv("KEEPER_RPC_URL")
		if krpc == "" {
			krpc = os.Getenv("RPC_URL")
		}
		if krpc == "" {
			krpc = "http://localhost:8545"
		}
		chunk := uint64(0)
		if v := os.Getenv("KEEPER_LOG_CHUNK"); v != "" {
			if n, e := strconv.ParseUint(v, 10, 64); e == nil && n > 0 {
				chunk = n
			}
		}
		if chunk == 0 {
			chunk = 10
		}
		startBlock := uint64(0)
		if v := os.Getenv("KEEPER_START_BLOCK"); v != "" {
			if n, e := strconv.ParseUint(v, 10, 64); e == nil {
				startBlock = n
			}
		}
		maxBlocks := uint64(0)
		if v := os.Getenv("KEEPER_MAX_BLOCKS"); v != "" {
			if n, e := strconv.ParseUint(v, 10, 64); e == nil {
				maxBlocks = n
			}
		}
		ks, kerr := keeper.NewSource(krpc, dexAddr, chunk, 4, 30*time.Second)
		if kerr != nil {
			log.Printf("[api] keeper source unavailable: %v", kerr)
		} else {
			defer ks.Close()
			apiSrv.SetKeeperSource(ks)
			redisAddr := os.Getenv("REDIS_ADDR")
			if redisAddr == "" {
				redisAddr = "localhost:6379"
			}
			rdb := redis.NewClient(&redis.Options{Addr: redisAddr})
			cacheTTL := 5 * time.Minute
			kc := keeper.NewCache(ks, startBlock, maxBlocks, 200, rdb, cacheTTL)
			apiSrv.SetKeeperCache(kc)
			go kc.RunRefresher(ctx, 30*time.Second)
			log.Printf("[api] keeper cache refresher started (redis=%s, ttl=%s, start_block=%d, max_blocks=%d, chunk=%d)",
				redisAddr, cacheTTL, startBlock, maxBlocks, chunk)
		}
	}

	mux := http.NewServeMux()
	apiSrv.RegisterMux(mux)

	srv := &http.Server{
		Addr:              addr,
		Handler:           api.ReadOnlyCORSMiddleware(corsOriginsFromEnv())(mux),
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

// envInt 读取整数环境变量，缺省或非法时返回 fallback。
func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return fallback
	}
	return n
}

// parseBoolEnv 解析布尔环境变量（1/true/yes/on 视为真）。
func parseBoolEnv(key string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// corsOriginsFromEnv 解析只读行情接口允许的来源列表（逗号分隔，不使用通配符）。
// 默认只允许本地 Vite 开发服务器；生产环境应通过同源反向代理访问，或显式配置来源。
func corsOriginsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGINS"))
	if raw == "" {
		return []string{"http://127.0.0.1:5174", "http://localhost:5174"}
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func marketBaseURLForLog() string {
	if v := strings.TrimSpace(os.Getenv("MARKET_DATA_BASE_URL")); v != "" {
		return v
	}
	return marketdata.DefaultCryptoBaseURL
}
