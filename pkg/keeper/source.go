package keeper

import (
	"context"
	"os"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"felix-perp-engine/pkg/rpcx"

	"felix-perp-engine/pkg/contracts"
)

// DefaultMaxBlocks bounds a single scan window (from = head - maxBlocks when longer).
const DefaultMaxBlocks = 10000

// defaultChunk matches Alchemy free tier eth_getLogs max block range.
const defaultChunk = 10

// KeeperEvent is a normalized Liquidated event attributed to its keeper (tx sender,
// because the event itself carries no keeper field).
type KeeperEvent struct {
	TxHash       string `json:"tx_hash"`
	BlockNumber  uint64 `json:"block_number"`
	User         string `json:"user"`
	Base         string `json:"base"`
	Keeper       string `json:"keeper"`
	KeeperReward string `json:"keeper_reward"`
	Penalty      string `json:"penalty"`
	MarkPrice    string `json:"mark_price"`
	IsLong       bool   `json:"is_long"`
}

// ProfitSummary aggregates Liquidated keeperReward by keeper sender.
type ProfitSummary struct {
	Contract    string            `json:"contract"`
	Keeper      string            `json:"keeper"`
	TotalReward string            `json:"total_reward"`
	Count       int               `json:"count"`
	ByKeeper    map[string]string `json:"by_keeper"`
	LastBlock   uint64            `json:"last_block"`
	LatestTx    string            `json:"latest_tx"`
}

// FundingSummary aggregates FundingSettled payment by user (signed, can be negative).
type FundingSummary struct {
	Contract  string            `json:"contract"`
	ByUser    map[string]string `json:"by_user"`
	Count     int               `json:"count"`
	LastBlock uint64            `json:"last_block"`
	LatestTx  string            `json:"latest_tx"`
}

type cacheEntry struct {
	at  time.Time
	val any
}

// Source reads Liquidated / FundingSettled events from Sepolia (read-only).
type Source struct {
	client *rpcx.Failover
	dex    common.Address
	chunk  uint64
	conc   int
	ttl    time.Duration

	mu    sync.Mutex
	cache map[string]cacheEntry
}

func NewSource(rpcURL string, dexAddr common.Address, chunk uint64, concurrency int, ttl time.Duration) (*Source, error) {
	var urls []string
	if rpcURL != "" {
		urls = append(urls, rpcURL)
	}
	for _, u := range strings.Split(os.Getenv("RPC_URL_FALLBACK"), ",") {
		if t := strings.TrimSpace(u); t != "" {
			urls = append(urls, t)
		}
	}
	c, err := rpcx.New(context.Background(), urls)
	if err != nil {
		return nil, fmt.Errorf("dial rpc: %w", err)
	}
	if chunk == 0 {
		chunk = defaultChunk
	}
	if concurrency <= 0 {
		concurrency = 8
	}
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &Source{client: c, dex: dexAddr, chunk: chunk, conc: concurrency, ttl: ttl, cache: map[string]cacheEntry{}}, nil
}

func (s *Source) Close() error { s.client.Close(); return nil }

func (s *Source) LatestBlock(ctx context.Context) (uint64, error) {
	h, err := s.client.HeaderByNumber(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("header: %w", err)
	}
	return h.Number.Uint64(), nil
}

func (s *Source) getCache(key string) (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.cache[key]
	if !ok || time.Since(e.at) > s.ttl {
		return nil, false
	}
	return e.val, true
}

func (s *Source) setCache(key string, v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cache[key] = cacheEntry{at: time.Now(), val: v}
}


// isRateLimited reports whether err looks like an RPC 429 / throttling response.
func isRateLimited(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "429") || strings.Contains(msg, "too many requests") ||
		strings.Contains(msg, "compute units") || strings.Contains(msg, "rate limit")
}

// withRetry runs fn up to attempts times with linear backoff, retrying only on rate-limit errors.
func withRetry(attempts int, base time.Duration, fn func() error) error {
	var err error
	for i := 0; i < attempts; i++ {
		if err = fn(); err == nil {
			return nil
		}
		if !isRateLimited(err) {
			return err
		}
		time.Sleep(base * time.Duration(i+1))
	}
	return err
}

// scanLiquidatedChunked walks [from,to] in chunks of s.chunk concurrently,
// invoking fn for every parsed event. Event ordering is not guaranteed.
func (s *Source) scanLiquidatedChunked(ctx context.Context, from, to uint64,
	fn func(ev *contracts.FelixPerpDEXLiquidated, raw types.Log) error) error {
	if from > to {
		return nil
	}
	// build chunk boundaries
	type rng struct{ start, end uint64 }
	var ranges []rng
	for cur := from; cur <= to; {
		end := cur + s.chunk - 1
		if end > to {
			end = to
		}
		ranges = append(ranges, rng{cur, end})
		cur = end + 1
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	sem := make(chan struct{}, s.conc)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var firstErr error

	for _, r := range ranges {
		r := r
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()

			mu.Lock()
			if firstErr != nil {
				mu.Unlock()
				return
			}
			mu.Unlock()

			dex, err := contracts.NewFelixPerpDEX(s.dex, s.client)
			if err != nil {
				mu.Lock()
				firstErr = fmt.Errorf("bind dex: %w", err)
				mu.Unlock()
				cancel()
				return
			}
			end := r.end
			var it *contracts.FelixPerpDEXLiquidatedIterator
			err = withRetry(4, 300*time.Millisecond, func() error {
				var ferr error
				it, ferr = dex.FilterLiquidated(&bind.FilterOpts{Start: r.start, End: &end, Context: ctx}, nil, nil)
				return ferr
			})
			if err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("filter liquidated [%d,%d]: %w", r.start, end, err)
				}
				mu.Unlock()
				cancel()
				return
			}
			for it.Next() {
				ev := it.Event
				if ferr := fn(ev, ev.Raw); ferr != nil {
					it.Close()
					mu.Lock()
					firstErr = ferr
					mu.Unlock()
					cancel()
					return
				}
			}
			if ierr := it.Error(); ierr != nil {
				it.Close()
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("iterate liquidated [%d,%d]: %w", r.start, end, ierr)
				}
				mu.Unlock()
				cancel()
				return
			}
			it.Close()
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// ProfitSummary aggregates Liquidated keeperReward by keeper sender over [from,to].
func (s *Source) ProfitSummary(ctx context.Context, fromBlock, toBlock uint64, senderFilter common.Address) (*ProfitSummary, error) {
	key := fmt.Sprintf("profit:%d:%d:%s", fromBlock, toBlock, senderFilter.Hex())
	if v, ok := s.getCache(key); ok {
		return v.(*ProfitSummary), nil
	}

	var mu sync.Mutex
	total := big.NewInt(0)
	byKeeper := map[string]*big.Int{}
	count := 0
	var lastBlock uint64
	var latestTx string

	err := s.scanLiquidatedChunked(ctx, fromBlock, toBlock, func(ev *contracts.FelixPerpDEXLiquidated, raw types.Log) error {
		mu.Lock()
		if raw.BlockNumber > lastBlock {
			lastBlock = raw.BlockNumber
			latestTx = raw.TxHash.Hex()
		}
		mu.Unlock()

		keeper := common.HexToAddress(txSender(ctx, s.client, raw.TxHash))
		if keeper == (common.Address{}) {
			return nil
		}
		if senderFilter != (common.Address{}) && keeper != senderFilter {
			return nil
		}
		kr := ev.KeeperReward
		if kr == nil {
			return nil
		}
		mu.Lock()
		total.Add(total, kr)
		acc, ok := byKeeper[keeper.Hex()]
		if !ok {
			acc = big.NewInt(0)
			byKeeper[keeper.Hex()] = acc
		}
		acc.Add(acc, kr)
		count++
		mu.Unlock()
		return nil
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		return nil, err
	}

	out := &ProfitSummary{
		Contract:    s.dex.Hex(),
		Keeper:      senderFilterHex(senderFilter),
		TotalReward: total.String(),
		Count:       count,
		ByKeeper:    map[string]string{},
		LastBlock:   lastBlock,
		LatestTx:    latestTx,
	}
	for k, v := range byKeeper {
		out.ByKeeper[k] = v.String()
	}
	s.setCache(key, out)
	return out, nil
}

// ListLiquidated returns Liquidated events within [from,to], newest first.
func (s *Source) ListLiquidated(ctx context.Context, fromBlock, toBlock uint64, limit int, senderFilter, userFilter, baseFilter common.Address) ([]KeeperEvent, error) {
	key := fmt.Sprintf("list:%d:%d:%d:%s:%s:%s", fromBlock, toBlock, limit, senderFilter.Hex(), userFilter.Hex(), baseFilter.Hex())
	if v, ok := s.getCache(key); ok {
		return v.([]KeeperEvent), nil
	}

	var out []KeeperEvent
	seen := map[string]bool{}

	cur := fromBlock
	for cur <= toBlock {
		end := cur + s.chunk - 1
		if end > toBlock {
			end = toBlock
		}
		dex, err := contracts.NewFelixPerpDEX(s.dex, s.client)
		if err != nil {
			return nil, fmt.Errorf("bind dex: %w", err)
		}
		var users, bases []common.Address
		if userFilter != (common.Address{}) {
			users = []common.Address{userFilter}
		}
		if baseFilter != (common.Address{}) {
			bases = []common.Address{baseFilter}
		}
		var it *contracts.FelixPerpDEXLiquidatedIterator
		ierr := withRetry(5, 400*time.Millisecond, func() error {
			var ferr error
			it, ferr = dex.FilterLiquidated(&bind.FilterOpts{Start: cur, End: &end, Context: ctx}, users, bases)
			return ferr
		})
		if ierr != nil {
			return nil, fmt.Errorf("filter liquidated [%d,%d]: %w", cur, end, ierr)
		}
		for it.Next() {
			ev := it.Event
			raw := ev.Raw
			k := strings.Join([]string{raw.TxHash.Hex(), fmt.Sprintf("%d", raw.Index)}, "-")
			if seen[k] {
				continue
			}
			seen[k] = true
			keeper := txSender(ctx, s.client, raw.TxHash)
			if senderFilter != (common.Address{}) && !strings.EqualFold(keeper, senderFilter.Hex()) {
				continue
			}
			out = append(out, KeeperEvent{
				TxHash:       raw.TxHash.Hex(),
				BlockNumber:  raw.BlockNumber,
				User:         ev.User.Hex(),
				Base:         ev.Base.Hex(),
				Keeper:       keeper,
				KeeperReward: bigToStr(ev.KeeperReward),
				Penalty:      bigToStr(ev.Penalty),
				MarkPrice:    bigToStr(ev.MarkPrice),
				IsLong:       ev.IsLong,
			})
		}
		if ierr := it.Error(); ierr != nil {
			it.Close()
			return nil, fmt.Errorf("iterate liquidated [%d,%d]: %w", cur, end, ierr)
		}
		it.Close()
		cur = end + 1
	}

	sort.Slice(out, func(i, j int) bool { return out[i].BlockNumber > out[j].BlockNumber })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	s.setCache(key, out)
	return out, nil
}

// ProfitFundingSummary aggregates FundingSettled payment by user (signed).
func (s *Source) ProfitFundingSummary(ctx context.Context, fromBlock, toBlock uint64) (*FundingSummary, error) {
	key := fmt.Sprintf("funding:%d:%d", fromBlock, toBlock)
	if v, ok := s.getCache(key); ok {
		return v.(*FundingSummary), nil
	}

	totalByUser := map[string]*big.Int{}
	count := 0
	var lastBlock uint64
	var latestTx string

	cur := fromBlock
	for cur <= toBlock {
		end := cur + s.chunk - 1
		if end > toBlock {
			end = toBlock
		}
		dex, err := contracts.NewFelixPerpDEX(s.dex, s.client)
		if err != nil {
			return nil, fmt.Errorf("bind dex: %w", err)
		}
		var it *contracts.FelixPerpDEXFundingSettledIterator
		ierr := withRetry(5, 400*time.Millisecond, func() error {
			var ferr error
			it, ferr = dex.FilterFundingSettled(&bind.FilterOpts{Start: cur, End: &end, Context: ctx}, nil, nil)
			return ferr
		})
		if ierr != nil {
			return nil, fmt.Errorf("filter funding settled [%d,%d]: %w", cur, end, ierr)
		}
		for it.Next() {
			ev := it.Event
			raw := ev.Raw
			if raw.BlockNumber > lastBlock {
				lastBlock = raw.BlockNumber
				latestTx = raw.TxHash.Hex()
			}
			pay := ev.Payment
			if pay == nil {
				continue
			}
			user := ev.User.Hex()
			acc, ok := totalByUser[user]
			if !ok {
				acc = big.NewInt(0)
				totalByUser[user] = acc
			}
			acc.Add(acc, pay)
			count++
		}
		if ierr := it.Error(); ierr != nil {
			it.Close()
			return nil, fmt.Errorf("iterate funding settled [%d,%d]: %w", cur, end, ierr)
		}
		it.Close()
		cur = end + 1
	}

	out := &FundingSummary{
		Contract:  s.dex.Hex(),
		ByUser:    map[string]string{},
		Count:     count,
		LastBlock: lastBlock,
		LatestTx:  latestTx,
	}
	for k, v := range totalByUser {
		out.ByUser[k] = v.String()
	}
	s.setCache(key, out)
	return out, nil
}

func txSender(ctx context.Context, client *rpcx.Failover, hash common.Hash) string {
	tx, _, err := client.TransactionByHash(ctx, hash)
	if err != nil || tx == nil {
		return ""
	}
	signer := types.LatestSignerForChainID(tx.ChainId())
	from, serr := types.Sender(signer, tx)
	if serr != nil {
		return ""
	}
	return from.Hex()
}

func bigToStr(v *big.Int) string {
	if v == nil {
		return "0"
	}
	return v.String()
}

func senderFilterHex(a common.Address) string {
	if a == (common.Address{}) {
		return ""
	}
	return a.Hex()
}

// ScanRange clamps a requested scan width to maxBlocks and returns (from,to).
func ScanRange(ctx context.Context, client *rpcx.Failover, startBlock, maxBlocks uint64) (uint64, uint64, error) {
	if startBlock == 0 {
		return 0, 0, errors.New("KEEPER_START_BLOCK is required")
	}
	if maxBlocks == 0 {
		maxBlocks = DefaultMaxBlocks
	}
	head, err := client.BlockNumber(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("block number: %w", err)
	}
	if startBlock >= head {
		return head, head, nil
	}
	toBlock := head
	if head-startBlock > maxBlocks {
		toBlock = startBlock + maxBlocks
	}
	return startBlock, toBlock, nil
}
