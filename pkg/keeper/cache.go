package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ethereum/go-ethereum/common"
)

const (
	cacheKeySummary   = "felix:keeper:summary"
	cacheKeyLiquidated = "felix:keeper:liquidated"
)

// RangeInfo 描述一次扫描的区块范围。
type RangeInfo struct {
	FromBlock uint64 `json:"from_block"`
	ToBlock   uint64 `json:"to_block"`
}

type memEntry struct {
	val []byte
	exp time.Time
}

// Cache 把后台刷新的结果缓存在 Redis（内存兜底），API 请求走缓存而不碰 RPC。
type Cache struct {
	src   *Source
	rdb   *redis.Client
	ttl   time.Duration

	startBlock uint64
	maxBlocks  uint64
	limit      int

	mu sync.RWMutex
	mem map[string]memEntry
}

func NewCache(src *Source, startBlock, maxBlocks, limit uint64, rdb *redis.Client, ttl time.Duration) *Cache {
	if maxBlocks == 0 {
		maxBlocks = DefaultMaxBlocks
	}
	return &Cache{
		src:        src,
		rdb:        rdb,
		ttl:        ttl,
		startBlock: startBlock,
		maxBlocks:  maxBlocks,
		limit:      int(limit),
		mem:        map[string]memEntry{},
	}
}

// GetSummary 返回上一次成功刷新的 summary，若无命中则 false。
func (c *Cache) GetSummary(ctx context.Context) ([]byte, bool) {
	return c.get(ctx, cacheKeySummary)
}

// GetLiquidated 读取缓存的完整清算列表，按请求 limit 切片后返回。
func (c *Cache) GetLiquidated(ctx context.Context, limit int) ([]byte, bool) {
	raw, ok := c.get(ctx, cacheKeyLiquidated)
	if !ok {
		return nil, false
	}
	var payload struct {
		Unit   string        `json:"unit"`
		Range  RangeInfo     `json:"range"`
		Events []KeeperEvent `json:"events"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false
	}
	if limit <= 0 {
		limit = 50
	}
	if len(payload.Events) > limit {
		payload.Events = payload.Events[:limit]
	}
	b, err := json.Marshal(map[string]any{
		"unit":   payload.Unit,
		"range":  map[string]uint64{"from_block": payload.Range.FromBlock, "to_block": payload.Range.ToBlock},
		"events": payload.Events,
	})
	if err != nil {
		return nil, false
	}
	return b, true
}

func (c *Cache) get(ctx context.Context, key string) ([]byte, bool) {
	if c.rdb != nil {
		b, err := c.rdb.Get(ctx, key).Bytes()
		if err == nil && len(b) > 0 {
			return b, true
		}
	}
	c.mu.RLock()
	e, ok := c.mem[key]
	c.mu.RUnlock()
	if ok && time.Now().Before(e.exp) {
		return e.val, true
	}
	return nil, false
}

func (c *Cache) set(ctx context.Context, key string, b []byte) {
	if c.rdb != nil {
		if err := c.rdb.Set(ctx, key, b, c.ttl).Err(); err == nil {
			return
		}
	}
	c.mu.Lock()
	c.mem[key] = memEntry{val: b, exp: time.Now().Add(c.ttl)}
	c.mu.Unlock()
}

// refreshOnce 扫一次 RPC，把结果写到 Redis / 内存缓存。
func (c *Cache) refreshOnce(ctx context.Context) error {
	head, err := c.src.LatestBlock(ctx)
	if err != nil {
		return fmt.Errorf("latest block: %w", err)
	}

	from := c.startBlock
	if from > head {
		from = head
	}
	to := head
	if head-from > c.maxBlocks {
		from = head - c.maxBlocks
	}

	// ---- summary ----
	profit, perr := c.src.ProfitSummary(ctx, from, to, common.Address{})
	funding, ferr := c.src.ProfitFundingSummary(ctx, from, to)
	if ferr != nil {
		funding = nil
	}
	if perr != nil && ferr != nil {
		return fmt.Errorf("summary err=%v funding err=%v", perr, ferr)
	}
	summaryMap := map[string]any{
		"unit": "USDT_1e18",
		"range": map[string]uint64{"from_block": from, "to_block": to},
		"profit": profit,
	}
	if funding != nil {
		summaryMap["funding_settled"] = funding
	}
	b, je := json.Marshal(summaryMap)
	if je != nil {
		return fmt.Errorf("marshal summary: %w", je)
	}
	c.set(ctx, cacheKeySummary, b)

	// ---- liquidated ----
	evs, lerr := c.src.ListLiquidated(ctx, from, to, c.limit, common.Address{}, common.Address{}, common.Address{})
	if lerr != nil {
		return fmt.Errorf("liquidated: %w", lerr)
	}
	liqMap := map[string]any{
		"unit": "USDT_1e18",
		"range": map[string]uint64{"from_block": from, "to_block": to},
		"events": evs,
	}
	b2, je2 := json.Marshal(liqMap)
	if je2 != nil {
		return fmt.Errorf("marshal liquidated: %w", je2)
	}
	c.set(ctx, cacheKeyLiquidated, b2)
	return nil
}

// RunRefresher 后台周期性刷新，先立即刷一次，之后每 interval 刷一次。
func (c *Cache) RunRefresher(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	_ = c.refreshOnce(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := c.refreshOnce(ctx); err != nil {
				log.Printf("[keeper-cache] refresh failed: %v", err)
			}
		}
	}
}
