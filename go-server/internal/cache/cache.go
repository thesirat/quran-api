// Package cache provides small, in-process caches for the read-only Quran
// corpus. Two flavours are exposed:
//
//   - Memo[K,V]: never-evicting concurrent map. Use for small, bounded
//     caches (verse meta, surahs, range queries, catalogs) — once filled,
//     the entries live for the process lifetime. Memory use is bounded by
//     the corpus size, not by traffic.
//   - LRU[K,V]: count-bounded LRU (hashicorp/golang-lru/v2). Use for
//     unbounded keyspaces (translations × verses, tafsirs × verses).
//
// Both flavours emit Prometheus hits/misses/entries via the metrics
// package's existing CounterVec / GaugeVec. They're constructed lazily
// from those vectors so the cache package has no metrics dependency.
package cache

import (
	"sync"

	lru "github.com/hashicorp/golang-lru/v2"
)

// Counter is the minimal Prometheus counter surface this package needs.
// prometheus.Counter satisfies it.
type Counter interface {
	Inc()
}

// Gauge is the minimal Prometheus gauge surface this package needs.
type Gauge interface {
	Set(float64)
}

// Memo is a never-evicting concurrent map. Lookups are RWMutex-cheap.
// Stores hits/misses on the supplied counters and entry count on the gauge.
type Memo[K comparable, V any] struct {
	mu      sync.RWMutex
	m       map[K]V
	hits    Counter
	misses  Counter
	entries Gauge
}

func NewMemo[K comparable, V any](capacityHint int, hits, misses Counter, entries Gauge) *Memo[K, V] {
	return &Memo[K, V]{
		m:       make(map[K]V, capacityHint),
		hits:    hits,
		misses:  misses,
		entries: entries,
	}
}

func (c *Memo[K, V]) Get(k K) (V, bool) {
	c.mu.RLock()
	v, ok := c.m[k]
	c.mu.RUnlock()
	if ok {
		if c.hits != nil {
			c.hits.Inc()
		}
		return v, true
	}
	if c.misses != nil {
		c.misses.Inc()
	}
	return v, false
}

func (c *Memo[K, V]) Set(k K, v V) {
	c.mu.Lock()
	c.m[k] = v
	sz := float64(len(c.m))
	c.mu.Unlock()
	if c.entries != nil {
		c.entries.Set(sz)
	}
}

// GetOrFetch returns the cached value for k or, on miss, calls fetch and
// stores its result. Errors from fetch are propagated and NOT cached, so a
// transient miss won't poison subsequent calls.
//
// Concurrent misses on the same key may run fetch multiple times. For the
// targets here (small idempotent SQL reads) this is a non-issue. Hot paths
// that need stricter dedup should layer singleflight outside.
func (c *Memo[K, V]) GetOrFetch(k K, fetch func() (V, error)) (V, error) {
	if v, ok := c.Get(k); ok {
		return v, nil
	}
	v, err := fetch()
	if err != nil {
		return v, err
	}
	c.Set(k, v)
	return v, nil
}

// Len returns the current entry count. Safe for concurrent use.
func (c *Memo[K, V]) Len() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return len(c.m)
}

// LRU is a count-bounded least-recently-used cache. Wraps hashicorp's LRU
// with the same Counter/Gauge instrumentation surface as Memo so callers
// can swap one for the other.
type LRU[K comparable, V any] struct {
	c       *lru.Cache[K, V]
	hits    Counter
	misses  Counter
	entries Gauge
}

// NewLRU constructs a count-bounded LRU. Sizing tip: estimate avg value
// size, divide your byte budget by it, round down. e.g. 80 MB / 200 B
// per translation → 400_000 entries.
func NewLRU[K comparable, V any](capacity int, hits, misses Counter, entries Gauge) (*LRU[K, V], error) {
	c, err := lru.New[K, V](capacity)
	if err != nil {
		return nil, err
	}
	return &LRU[K, V]{c: c, hits: hits, misses: misses, entries: entries}, nil
}

func (c *LRU[K, V]) Get(k K) (V, bool) {
	v, ok := c.c.Get(k)
	if ok {
		if c.hits != nil {
			c.hits.Inc()
		}
	} else if c.misses != nil {
		c.misses.Inc()
	}
	return v, ok
}

func (c *LRU[K, V]) Add(k K, v V) {
	c.c.Add(k, v)
	if c.entries != nil {
		c.entries.Set(float64(c.c.Len()))
	}
}

func (c *LRU[K, V]) GetOrFetch(k K, fetch func() (V, error)) (V, error) {
	if v, ok := c.Get(k); ok {
		return v, nil
	}
	v, err := fetch()
	if err != nil {
		return v, err
	}
	c.Add(k, v)
	return v, nil
}

func (c *LRU[K, V]) Len() int { return c.c.Len() }
