package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"golang.org/x/sync/singleflight"
)

const (
	DefaultUpstreamTimeout = 5 * time.Second

	SourceCache  = "cache"
	SourceRemote = "remote"
	SourceStale  = "stale"
)

// Flights shares one detached fetch per key. A canceled caller stops waiting
// without interrupting the fetch for the remaining callers.
type Flights struct {
	group singleflight.Group
}

// Do returns nil if the caller stopped waiting.
func (f *Flights) Do(ctx context.Context, key string, fetch func() (any, error)) *singleflight.Result {
	// DoChan re-panics outside any request goroutine. Carry panics back to
	// each waiting resolver so its ordinary request recovery can run.
	type fetchPanic struct{ value any }
	ch := f.group.DoChan(key, func() (v any, err error) {
		defer func() {
			if p := recover(); p != nil {
				v = fetchPanic{p}
			}
		}()
		return fetch()
	})
	select {
	case <-ctx.Done():
		return nil
	case res := <-ch:
		if p, ok := res.Val.(fetchPanic); ok {
			panic(p.value)
		}
		return &res
	}
}

// Config configures a bounded LRU + detached singleflight cache.
type Config struct {
	MaxEntries      int
	FreshTTL        time.Duration
	StaleTTL        time.Duration
	UpstreamTimeout time.Duration
	DrainCtx        context.Context
	Now             func() time.Time
}

// Result holds a cache lookup or upstream fetch outcome.
type Result[V any] struct {
	Value    V
	Source   string
	CacheAge time.Duration
	StaleErr error
}

type entry[V any] struct {
	value     V
	fetchedAt time.Time
	freshTTL  time.Duration
}

type sfResult[V any] struct {
	value     V
	fromCache bool
}

// Cache is a thread-safe bounded LRU with fresh TTL, stale-if-error grace,
// and detached singleflight coalescing.
type Cache[V any] struct {
	freshTTL        time.Duration
	staleTTL        time.Duration
	upstreamTimeout time.Duration
	drainCtx        context.Context
	now             func() time.Time

	mu  sync.Mutex
	lru *simplelru.LRU[string, entry[V]]
	sf  Flights
}

// New constructs a Cache. MaxEntries must be positive.
func New[V any](cfg Config) *Cache[V] {
	lru, err := simplelru.NewLRU[string, entry[V]](cfg.MaxEntries, nil)
	if err != nil {
		panic(fmt.Sprintf("cache.New: %v", err))
	}
	timeout := cfg.UpstreamTimeout
	if timeout <= 0 {
		timeout = DefaultUpstreamTimeout
	}
	drainCtx := cfg.DrainCtx
	if drainCtx == nil {
		drainCtx = context.Background()
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Cache[V]{
		freshTTL:        cfg.FreshTTL,
		staleTTL:        cfg.StaleTTL,
		upstreamTimeout: timeout,
		drainCtx:        drainCtx,
		now:             now,
		lru:             lru,
	}
}

// Len returns the current number of entries stored in the LRU.
func (c *Cache[V]) Len() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return int64(c.lru.Len())
}

// GetOrFetch returns a fresh cached value, coalesces concurrent misses via a
// detached singleflight fetch bounded by UpstreamTimeout, and falls back to
// a stale entry within StaleTTL when the upstream fetch fails.
func (c *Cache[V]) GetOrFetch(ctx context.Context, key string, fetch func(context.Context) (V, error)) (Result[V], error) {
	return c.GetOrFetchTTL(ctx, key, func(fetchCtx context.Context) (V, time.Duration, error) {
		v, err := fetch(fetchCtx)
		return v, 0, err
	})
}

// GetOrFetchTTL behaves like GetOrFetch, allowing fetch to return a positive
// fresh TTL cap shorter than the cache's default FreshTTL.
func (c *Cache[V]) GetOrFetchTTL(ctx context.Context, key string, fetch func(context.Context) (V, time.Duration, error)) (Result[V], error) {
	if v, ok := c.getFresh(key); ok {
		return Result[V]{Value: v, Source: SourceCache}, nil
	}
	if err := ctx.Err(); err != nil {
		return Result[V]{}, err
	}

	r := c.sf.Do(ctx, key, func() (any, error) {
		if v, ok := c.getFresh(key); ok {
			return sfResult[V]{value: v, fromCache: true}, nil
		}

		// Detach from caller cancellation while honoring process drainCtx and per-upstream timeout.
		fetchCtx, cancel := context.WithTimeout(c.drainCtx, c.upstreamTimeout)
		defer cancel()

		v, ttlCap, err := fetch(fetchCtx)
		if err != nil {
			return nil, err
		}

		freshTTL := c.freshTTL
		if ttlCap > 0 && ttlCap < freshTTL {
			freshTTL = ttlCap
		}

		c.mu.Lock()
		defer c.mu.Unlock()
		c.lru.Add(key, entry[V]{value: v, fetchedAt: c.now(), freshTTL: freshTTL})
		return sfResult[V]{value: v}, nil
	})

	if r == nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			if v, age, ok := c.getStale(key); ok {
				return Result[V]{
					Value:    v,
					Source:   SourceStale,
					CacheAge: age,
					StaleErr: ctx.Err(),
				}, nil
			}
		}
		return Result[V]{}, ctx.Err()
	}
	if r.Err == nil {
		sr := r.Val.(sfResult[V])
		src := SourceRemote
		if sr.fromCache {
			src = SourceCache
		}
		return Result[V]{Value: sr.value, Source: src}, nil
	}

	if v, age, ok := c.getStale(key); ok {
		return Result[V]{
			Value:    v,
			Source:   SourceStale,
			CacheAge: age,
			StaleErr: r.Err,
		}, nil
	}
	return Result[V]{}, r.Err
}

func (c *Cache[V]) getFresh(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	ent, ok := c.lru.Get(key)
	if !ok {
		var zero V
		return zero, false
	}
	if c.now().Sub(ent.fetchedAt) <= ent.freshTTL {
		return ent.value, true
	}
	var zero V
	return zero, false
}

func (c *Cache[V]) getStale(key string) (V, time.Duration, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	ent, ok := c.lru.Get(key)
	if !ok {
		var zero V
		return zero, 0, false
	}
	age := c.now().Sub(ent.fetchedAt)
	if age <= c.staleTTL {
		if age < 0 {
			age = 0
		}
		return ent.value, age, true
	}
	c.lru.Remove(key)
	var zero V
	return zero, 0, false
}
