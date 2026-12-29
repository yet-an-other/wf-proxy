package cache

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCacheFreshHitAndExpiry(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := New[string](Config{
		MaxEntries: 10,
		FreshTTL:   7 * 24 * time.Hour,
		StaleTTL:   30 * 24 * time.Hour,
		Now:        func() time.Time { return now },
	})

	var calls int
	fetch := func(ctx context.Context) (string, error) {
		calls++
		return fmt.Sprintf("v%d", calls), nil
	}

	// First call misses and fetches remotely.
	res, err := c.GetOrFetch(context.Background(), "k1", fetch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Value != "v1" || res.Source != SourceRemote || res.StaleErr != nil {
		t.Fatalf("got %+v, want v1 remote", res)
	}
	if c.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", c.Len())
	}

	// At exactly FreshTTL (7d), still a fresh cache hit.
	now = now.Add(7 * 24 * time.Hour)
	res, err = c.GetOrFetch(context.Background(), "k1", fetch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Value != "v1" || res.Source != SourceCache || calls != 1 {
		t.Fatalf("got %+v (calls=%d), want v1 cache with 1 call", res, calls)
	}

	// Past FreshTTL (7d + 1s), triggers remote refresh.
	now = now.Add(time.Second)
	res, err = c.GetOrFetch(context.Background(), "k1", fetch)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Value != "v2" || res.Source != SourceRemote || calls != 2 {
		t.Fatalf("got %+v (calls=%d), want v2 remote with 2 calls", res, calls)
	}
}

func TestCacheStaleIfErrorAndGraceExpiry(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := New[string](Config{
		MaxEntries: 10,
		FreshTTL:   7 * 24 * time.Hour,
		StaleTTL:   30 * 24 * time.Hour,
		Now:        func() time.Time { return now },
	})

	// Seed entry at t=0.
	_, err := c.GetOrFetch(context.Background(), "k1", func(context.Context) (string, error) {
		return "Vienna, Austria", nil
	})
	if err != nil {
		t.Fatalf("seed error: %v", err)
	}

	// Advance to 10 days (past 7d fresh, inside 30d stale grace) and fail upstream.
	now = now.Add(10 * 24 * time.Hour)
	upErr := errors.New("upstream 503")
	res, err := c.GetOrFetch(context.Background(), "k1", func(context.Context) (string, error) {
		return "", upErr
	})
	if err != nil {
		t.Fatalf("expected stale fallback, got err: %v", err)
	}
	if res.Value != "Vienna, Austria" || res.Source != SourceStale {
		t.Fatalf("got %+v, want stale Vienna, Austria", res)
	}
	if res.CacheAge != 10*24*time.Hour {
		t.Errorf("CacheAge = %v, want %v", res.CacheAge, 10*24*time.Hour)
	}
	if !errors.Is(res.StaleErr, upErr) {
		t.Errorf("StaleErr = %v, want %v", res.StaleErr, upErr)
	}

	// At exactly 30d, still usable stale.
	now = now.Add(20 * 24 * time.Hour)
	res, err = c.GetOrFetch(context.Background(), "k1", func(context.Context) (string, error) {
		return "", upErr
	})
	if err != nil || res.Source != SourceStale || res.CacheAge != 30*24*time.Hour {
		t.Fatalf("at 30d got res=%+v err=%v, want stale", res, err)
	}

	// Past 30d (30d + 1s), stale grace expired -> returns upstream error and evicts expired entry.
	now = now.Add(time.Second)
	_, err = c.GetOrFetch(context.Background(), "k1", func(context.Context) (string, error) {
		return "", upErr
	})
	if !errors.Is(err, upErr) {
		t.Fatalf("past 30d err = %v, want %v", err, upErr)
	}
	if c.Len() != 0 {
		t.Errorf("Len() = %d after stale expiry, want 0", c.Len())
	}
}

func TestCacheSingleflightCoalescingUnderCallerCancellation(t *testing.T) {
	drainCtx, drainCancel := context.WithCancel(context.Background())
	defer drainCancel()

	c := New[string](Config{
		MaxEntries:      10,
		FreshTTL:        time.Hour,
		StaleTTL:        2 * time.Hour,
		UpstreamTimeout: 5 * time.Second,
		DrainCtx:        drainCtx,
	})

	started := make(chan struct{})
	release := make(chan struct{})
	var fetchCalls atomic.Int32

	fetch := func(ctx context.Context) (string, error) {
		if fetchCalls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return "coalesced-value", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	// Caller 1 starts the fetch, then cancels its request context.
	ctx1, cancel1 := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(2)

	var err1 error
	go func() {
		defer wg.Done()
		_, err1 = c.GetOrFetch(ctx1, "shared-key", fetch)
	}()

	<-started

	// Caller 2 joins the same singleflight call.
	var res2 Result[string]
	var err2 error
	go func() {
		defer wg.Done()
		res2, err2 = c.GetOrFetch(context.Background(), "shared-key", fetch)
	}()

	// Give caller 2 a moment to subscribe to singleflight, then cancel caller 1.
	time.Sleep(15 * time.Millisecond)
	cancel1()

	// Release upstream fetch; caller 2 must still succeed because fetchCtx is detached from ctx1.
	close(release)
	wg.Wait()

	if !errors.Is(err1, context.Canceled) {
		t.Errorf("caller 1 err = %v, want context.Canceled", err1)
	}
	if err2 != nil {
		t.Fatalf("caller 2 unexpected error: %v", err2)
	}
	if res2.Value != "coalesced-value" || res2.Source != SourceRemote {
		t.Errorf("caller 2 got %+v, want coalesced-value remote", res2)
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Errorf("fetchCalls = %d, want 1", got)
	}
}

func TestCacheLRUEvictionAt50kCap(t *testing.T) {
	const cap50k = 50_000
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	c := New[int](Config{
		MaxEntries: cap50k,
		FreshTTL:   7 * 24 * time.Hour,
		StaleTTL:   30 * 24 * time.Hour,
		Now:        func() time.Time { return now },
	})

	for i := range cap50k {
		key := fmt.Sprintf("k-%d", i)
		_, err := c.GetOrFetch(context.Background(), key, func(context.Context) (int, error) {
			return i, nil
		})
		if err != nil {
			t.Fatalf("insert %d failed: %v", i, err)
		}
	}
	if c.Len() != cap50k {
		t.Fatalf("Len() = %d, want %d", c.Len(), cap50k)
	}

	// Touch k-0 so k-1 becomes the least-recently-used key.
	res, err := c.GetOrFetch(context.Background(), "k-0", func(context.Context) (int, error) {
		t.Fatal("unexpected fetch for k-0")
		return -1, nil
	})
	if err != nil || res.Source != SourceCache || res.Value != 0 {
		t.Fatalf("touch k-0 got %+v err=%v", res, err)
	}

	// Insert one more entry -> k-1 must be evicted, k-0 retained, Len stays 50,000.
	_, err = c.GetOrFetch(context.Background(), "k-new", func(context.Context) (int, error) {
		return 99999, nil
	})
	if err != nil {
		t.Fatalf("insert k-new failed: %v", err)
	}
	if c.Len() != cap50k {
		t.Fatalf("Len() after eviction = %d, want %d", c.Len(), cap50k)
	}

	var k1Fetched bool
	res, err = c.GetOrFetch(context.Background(), "k-1", func(context.Context) (int, error) {
		k1Fetched = true
		return 1001, nil
	})
	if err != nil || !k1Fetched || res.Source != SourceRemote {
		t.Fatalf("expected k-1 to be evicted and refetched, got fetched=%v res=%+v err=%v", k1Fetched, res, err)
	}
}

func TestCachePerEntryFreshTTLCap(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	c := New[string](Config{
		MaxEntries: 10,
		FreshTTL:   15 * time.Minute,
		StaleTTL:   60 * time.Minute,
		Now:        func() time.Time { return now },
	})

	var calls int
	// Entry capped at 5m (< 15m default).
	res, err := c.GetOrFetchTTL(context.Background(), "short", func(context.Context) (string, time.Duration, error) {
		calls++
		return fmt.Sprintf("v%d", calls), 5 * time.Minute, nil
	})
	if err != nil || res.Source != SourceRemote || res.Value != "v1" {
		t.Fatalf("initial fetch got %+v err=%v", res, err)
	}

	// At 5m, still fresh.
	now = now.Add(5 * time.Minute)
	res, err = c.GetOrFetchTTL(context.Background(), "short", func(context.Context) (string, time.Duration, error) {
		calls++
		return "unexpected", 5 * time.Minute, nil
	})
	if err != nil || res.Source != SourceCache || res.Value != "v1" || calls != 1 {
		t.Fatalf("at 5m got %+v calls=%d err=%v, want cache", res, calls, err)
	}

	// At 5m+1s, fresh TTL expired -> failing upstream falls back to stale within 60m StaleTTL.
	now = now.Add(time.Second)
	upErr := errors.New("upstream 503")
	res, err = c.GetOrFetchTTL(context.Background(), "short", func(context.Context) (string, time.Duration, error) {
		calls++
		return "", 0, upErr
	})
	if err != nil || res.Source != SourceStale || res.Value != "v1" || !errors.Is(res.StaleErr, upErr) {
		t.Fatalf("at 5m+1s got %+v err=%v, want stale v1", res, err)
	}

	// Entry with ttlCap > FreshTTL (30m) is still capped at FreshTTL (15m).
	res, err = c.GetOrFetchTTL(context.Background(), "long", func(context.Context) (string, time.Duration, error) {
		return "long1", 30 * time.Minute, nil
	})
	if err != nil || res.Source != SourceRemote {
		t.Fatalf("long fetch got %+v err=%v", res, err)
	}
	now = now.Add(15*time.Minute + time.Second)
	res, err = c.GetOrFetchTTL(context.Background(), "long", func(context.Context) (string, time.Duration, error) {
		return "long2", 30 * time.Minute, nil
	})
	if err != nil || res.Source != SourceRemote || res.Value != "long2" {
		t.Fatalf("past 15m got %+v err=%v, want remote long2", res, err)
	}
}
