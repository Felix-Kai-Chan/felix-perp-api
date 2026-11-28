package marketdata

import (
	"sync"
	"time"
)

// cache 是只读行情用的内存缓存 + 请求合并（singleflight）。
//
// 语义约定（与任务要求一致）：
//   - 缓存只在 TTL 内有效，过期后必须重新拉取；
//   - 上游失败时不会返回过期缓存冒充最新行情，调用方拿到的是明确的错误/不可用状态；
//   - 并发请求同一 key 时只有第一个真正访问上游，其余等待同一结果。
type cache struct {
	mu      sync.Mutex
	entries map[string]cacheEntry
	flights map[string]*flight
	now     func() time.Time
}

type cacheEntry struct {
	value   any
	expires time.Time
}

type flight struct {
	done  chan struct{}
	value any
	err   error
}

func newCache() *cache {
	return &cache{
		entries: make(map[string]cacheEntry),
		flights: make(map[string]*flight),
		now:     time.Now,
	}
}

// peek 返回仍然有效的缓存值。
func (c *cache) peek(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || c.now().After(entry.expires) {
		return nil, false
	}
	return entry.value, true
}

// do 合并并发请求并缓存成功结果；失败结果不缓存（避免把一次故障固化一个 TTL）。
func (c *cache) do(key string, ttl time.Duration, fn func() (any, error)) (any, error) {
	if v, ok := c.peek(key); ok {
		return v, nil
	}

	c.mu.Lock()
	if f, ok := c.flights[key]; ok {
		c.mu.Unlock()
		<-f.done
		return f.value, f.err
	}
	f := &flight{done: make(chan struct{})}
	c.flights[key] = f
	c.mu.Unlock()

	value, err := fn()

	c.mu.Lock()
	if err == nil && ttl > 0 {
		c.entries[key] = cacheEntry{value: value, expires: c.now().Add(ttl)}
	}
	delete(c.flights, key)
	f.value, f.err = value, err
	close(f.done)
	c.mu.Unlock()

	return value, err
}

// stats 返回当前缓存条目数（供状态接口与测试使用）。
func (c *cache) stats() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
