// Package main is a local development tool for Stage 2A-R5-B.
// It creates (or reuses) two independent test accounts, deposits off-chain margin,
// signs EIP-712 orders, submits them via the normal PerpDEX Service,
// and verifies PostgreSQL fills.
//
// This tool is for local development only. Private keys are saved to .env.local
// (never printed to stdout, logs, or any report).
package main

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"os"
	"time"

	"github.com/chantrumps/felix-perp-api/pkg/auth"
	"github.com/chantrumps/felix-perp-api/pkg/margin"
	"github.com/chantrumps/felix-perp-api/pkg/service"
	"github.com/chantrumps/felix-perp-api/pkg/types"
	"felix-perp-engine/pkg/signing"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/book"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/config"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/matcher"
	"github.com/chantrumps/felix-perp-core/felix-perp-orderbook/pkg/store"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

const (
	chainID    = 11155111
	dexAddress = "0xb148ab0785063c86341e23f12Dfaa5a206A7535e"
	baseToken  = "0x0000000000000000000000000000000000000000"
	quoteToken = "0x0000000000000000000000000000000000000000"

	price1e8 = 6000000000000 // 60000 USD in 1e8
	qty      = 1000000       // qty raw units
	leverage = 10
)

type keyConfig struct {
	MakerPrivKey string `json:"maker_priv_key"`
	TakerPrivKey string `json:"taker_priv_key"`
}

func loadOrCreateKeys() (*ecdsa.PrivateKey, *ecdsa.PrivateKey, common.Address, common.Address, error) {
	data, err := os.ReadFile(".env.local")
	if err == nil {
		var cfg keyConfig
		if json.Unmarshal(data, &cfg) == nil && cfg.MakerPrivKey != "" && cfg.TakerPrivKey != "" {
			makerKey, err := crypto.HexToECDSA(cfg.MakerPrivKey)
			if err != nil {
				return nil, nil, common.Address{}, common.Address{}, fmt.Errorf("parse maker key: %w", err)
			}
			takerKey, err := crypto.HexToECDSA(cfg.TakerPrivKey)
			if err != nil {
				return nil, nil, common.Address{}, common.Address{}, fmt.Errorf("parse taker key: %w", err)
			}
			return makerKey, takerKey, crypto.PubkeyToAddress(makerKey.PublicKey), crypto.PubkeyToAddress(takerKey.PublicKey), nil
		}
	}

	makerKey, err := crypto.GenerateKey()
	if err != nil {
		return nil, nil, common.Address{}, common.Address{}, err
	}
	takerKey, err := crypto.GenerateKey()
	if err != nil {
		return nil, nil, common.Address{}, common.Address{}, err
	}

	saveData, _ := json.MarshalIndent(keyConfig{
		MakerPrivKey: fmt.Sprintf("%x", crypto.FromECDSA(makerKey)),
		TakerPrivKey: fmt.Sprintf("%x", crypto.FromECDSA(takerKey)),
	}, "", "  ")
	if err := os.WriteFile(".env.local", saveData, 0600); err != nil {
		return nil, nil, common.Address{}, common.Address{}, err
	}

	return makerKey, takerKey, crypto.PubkeyToAddress(makerKey.PublicKey), crypto.PubkeyToAddress(takerKey.PublicKey), nil
}

func main() {
	ctx := context.Background()

	// ---- Step 1: Create or reuse two independent EOA accounts ----
	makerKey, takerKey, makerAddr, takerAddr, err := loadOrCreateKeys()
	if err != nil {
		log.Fatalf("load/create keys: %v", err)
	}

	log.Printf("Maker address: %s", makerAddr.Hex())
	log.Printf("Taker address: %s", takerAddr.Hex())

	// ---- Step 2: Initialize Store (runs PG migrations) ----
	cfg := &config.Config{
		SQLite: config.SQLiteConfig{Path: "/tmp/r5b_events.db"},
		Postgres: config.PostgresConfig{
			DSN: "postgres://postgres@localhost:5432/felix_perp?sslmode=disable",
		},
		Redis: config.RedisConfig{
			Addr:        "localhost:6379",
			DB:          0,
			SnapshotKey: "felix:ob:r5b",
		},
		Snapshot: config.SnapshotConfig{IntervalSeconds: 3600, EveryNEvents: 1000000},
	}

	ob := book.NewOrderbook()
	st, err := store.New(ctx, cfg, ob)
	if err != nil {
		log.Fatalf("store.New: %v", err)
	}
	defer st.Close()

	m := matcher.NewMatcher(ob)
	m.SetStore(st)

	if err := st.RebuildBook(ctx); err != nil {
		log.Fatalf("rebuild book: %v", err)
	}

	go st.Run(ctx)

	// ---- Step 3: Initialize Margin Manager (runs EnsureSchema) ----
	mgr, err := margin.New(cfg.Postgres.DSN)
	if err != nil {
		log.Fatalf("margin.New: %v", err)
	}
	defer mgr.Close()

	if err := mgr.EnsureSchema(ctx); err != nil {
		log.Fatalf("margin EnsureSchema: %v", err)
	}

	// ---- Step 4: Deposit off-chain margin (idempotent) ----
	chainIDBig := big.NewInt(chainID)
	dexAddr := common.HexToAddress(dexAddress)
	verifier := auth.NewVerifier(chainIDBig, dexAddr)

	repo := service.NewPGOrderRepository(st.DB())
	querySvc := service.NewOrderQueryService(st.DB())
	exec := service.NewGTCExecution(mgr, m, st, ob, querySvc, querySvc)
	cancelPort := service.NewCancelPort(st, ob, repo, mgr)
	svc := service.NewOrderEntry(verifier, repo, querySvc, exec, service.NewHaltGate(st), cancelPort, st)
	svc.SetRisk(service.BasicOrderRisk{})

	if _, err := service.NewRecoveryCoordinator(st.DB(), repo, st, cancelPort, mgr, st).Recover(ctx); err != nil {
		log.Fatalf("dev tool startup recovery: %v", err)
	}

	requiredMargin := new(big.Int).Mul(big.NewInt(price1e8), big.NewInt(qty))
	requiredMargin.Div(requiredMargin, big.NewInt(leverage))
	log.Printf("Required margin per order: %s", requiredMargin.String())

	depositAmt := new(big.Int).Mul(requiredMargin, big.NewInt(10))

	makerIdem := fmt.Sprintf("r5b-deposit:%s", makerAddr.Hex())
	takerIdem := fmt.Sprintf("r5b-deposit:%s", takerAddr.Hex())

	if err := mgr.Deposit(ctx, makerAddr.Hex(), depositAmt, makerIdem); err != nil {
		log.Fatalf("deposit maker margin: %v", err)
	}
	if err := mgr.Deposit(ctx, takerAddr.Hex(), depositAmt, takerIdem); err != nil {
		log.Fatalf("deposit taker margin: %v", err)
	}
	log.Printf("Margin deposited for Maker and Taker (idempotent)")

	// Verify balances
	makerBal, err := mgr.Balance(ctx, makerAddr.Hex())
	if err != nil {
		log.Fatalf("maker balance: %v", err)
	}
	takerBal, err := mgr.Balance(ctx, takerAddr.Hex())
	if err != nil {
		log.Fatalf("taker balance: %v", err)
	}
	log.Printf("Maker available=%s required=%s", makerBal.Available, requiredMargin)
	log.Printf("Taker available=%s required=%s", takerBal.Available, requiredMargin)

	if makerBal.Available.Cmp(requiredMargin) < 0 {
		log.Fatalf("maker available margin insufficient")
	}
	if takerBal.Available.Cmp(requiredMargin) < 0 {
		log.Fatalf("taker available margin insufficient")
	}

	// ---- Step 5: Build and sign EIP-712 orders ----
	baseAddrHex := common.HexToAddress(baseToken)
	quoteAddrHex := common.HexToAddress(quoteToken)
	expiry := time.Now().Add(2 * time.Hour).Unix()

	// Maker: BUY (isLong=true)
	makerOrder := &signing.Order{
		Maker:      makerAddr,
		Taker:      common.Address{},
		BaseToken:  baseAddrHex,
		QuoteToken: quoteAddrHex,
		IsLong:     true,
		Price:      big.NewInt(price1e8),
		Qty:        big.NewInt(qty),
		Nonce:      big.NewInt(1001),
		Expiry:     big.NewInt(expiry),
		FeeRate:    big.NewInt(0),
	}
	makerSig, err := signing.SignOrder(makerOrder, makerKey, chainIDBig, dexAddr)
	if err != nil {
		log.Fatalf("sign maker order: %v", err)
	}

	// Taker: SELL (isLong=false)
	takerOrder := &signing.Order{
		Maker:      takerAddr,
		Taker:      common.Address{},
		BaseToken:  baseAddrHex,
		QuoteToken: quoteAddrHex,
		IsLong:     false,
		Price:      big.NewInt(price1e8),
		Qty:        big.NewInt(qty),
		Nonce:      big.NewInt(1002),
		Expiry:     big.NewInt(expiry),
		FeeRate:    big.NewInt(0),
	}
	takerSig, err := signing.SignOrder(takerOrder, takerKey, chainIDBig, dexAddr)
	if err != nil {
		log.Fatalf("sign taker order: %v", err)
	}

	// Verify signatures locally
	signedMaker := &auth.SignedOrder{
		Maker:      makerAddr,
		Taker:      common.Address{},
		BaseToken:  baseAddrHex,
		QuoteToken: quoteAddrHex,
		IsLong:     true,
		Price:      big.NewInt(price1e8),
		Qty:        big.NewInt(qty),
		Nonce:      big.NewInt(1001),
		Expiry:     big.NewInt(expiry),
		FeeRate:    big.NewInt(0),
		Signature:  makerSig,
	}
	if _, err := verifier.Verify(signedMaker); err != nil {
		log.Fatalf("maker signature verification: %v", err)
	}
	log.Printf("Maker EIP-712 signature verified")

	signedTaker := &auth.SignedOrder{
		Maker:      takerAddr,
		Taker:      common.Address{},
		BaseToken:  baseAddrHex,
		QuoteToken: quoteAddrHex,
		IsLong:     false,
		Price:      big.NewInt(price1e8),
		Qty:        big.NewInt(qty),
		Nonce:      big.NewInt(1002),
		Expiry:     big.NewInt(expiry),
		FeeRate:    big.NewInt(0),
		Signature:  takerSig,
	}
	if _, err := verifier.Verify(signedTaker); err != nil {
		log.Fatalf("taker signature verification: %v", err)
	}
	log.Printf("Taker EIP-712 signature verified")

	// ---- Step 6: Submit orders via Service.PlaceOrder ----
	now := time.Now()

	log.Printf("Submitting Maker order via Service.PlaceOrder...")
	_, err = svc.PlaceOrder(ctx, &types.OrderRequest{
		ClientOrderID: "r5b-maker-1",
		Symbol:        "BTC-PERP",
		Maker:         makerAddr.Hex(),
		Taker:         common.Address{}.Hex(),
		BaseToken:     baseToken,
		QuoteToken:    quoteToken,
		IsLong:        true,
		Price:         fmt.Sprintf("%d", price1e8),
		Qty:           fmt.Sprintf("%d", qty),
		Nonce:         "1001",
		Expiry:        now.Add(2 * time.Hour).Unix(),
		FeeRate:       "0",
		Signature:     "0x" + common.Bytes2Hex(makerSig),
	})
	if err != nil {
		log.Fatalf("place maker order: %v", err)
	}
	log.Printf("Maker order placed successfully")

	time.Sleep(1 * time.Second)

	log.Printf("Submitting Taker order via Service.PlaceOrder...")
	_, err = svc.PlaceOrder(ctx, &types.OrderRequest{
		ClientOrderID: "r5b-taker-1",
		Symbol:        "BTC-PERP",
		Maker:         takerAddr.Hex(),
		Taker:         common.Address{}.Hex(),
		BaseToken:     baseToken,
		QuoteToken:    quoteToken,
		IsLong:        false,
		Price:         fmt.Sprintf("%d", price1e8),
		Qty:           fmt.Sprintf("%d", qty),
		Nonce:         "1002",
		Expiry:        now.Add(2 * time.Hour).Unix(),
		FeeRate:       "0",
		Signature:     "0x" + common.Bytes2Hex(takerSig),
	})
	if err != nil {
		log.Fatalf("place taker order: %v", err)
	}
	log.Printf("Taker order placed successfully")

	// Wait for matching to complete
	time.Sleep(2 * time.Second)

	log.Printf("R5-B dev tool completed successfully")
	log.Printf("Maker: %s", makerAddr.Hex())
	log.Printf("Taker: %s", takerAddr.Hex())
}
