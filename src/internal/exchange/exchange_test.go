package exchange

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type recordedCall struct {
	provider string
	outcome  string
}

type fakeMetrics struct {
	mu    sync.Mutex
	calls []recordedCall
}

func (m *fakeMetrics) RecordUpstreamCall(_ context.Context, provider, outcome string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, recordedCall{provider: provider, outcome: outcome})
}

func TestDirectInverseCacheAndStaleFallback(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	var failStatus atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if code := failStatus.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		if r.URL.Query().Get("symbol") != "USD/EUR" || r.URL.Query().Get("apikey") != "td-key" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"symbol":"USD/EUR","rate":0.8,"timestamp":1717243200}`))
	}))
	defer srv.Close()

	metrics := &fakeMetrics{}
	res := New(Config{
		TwelveDataAPIKey:  "td-key",
		TwelveDataEnabled: true,
		TwelveDataBaseURL: srv.URL,
		Client:            srv.Client(),
		Now:               func() time.Time { return now },
		Metrics:           metrics,
	})

	// 1. Fresh remote lookup USD/EUR.
	r1 := res.Resolve(context.Background(), "usd", "eur")
	if r1.Source != "remote" || r1.Exchange.Provider != ProviderTwelveData || math.Abs(r1.Exchange.Rate-0.8) > 1e-9 {
		t.Fatalf("r1 = %+v, want remote 0.8", r1)
	}
	if res.PositiveLen() != 1 || res.NegativeLen() != 0 {
		t.Errorf("counts = (%d, %d), want (1, 0)", res.PositiveLen(), res.NegativeLen())
	}

	// 2. Direct cache hit within 60m.
	now = now.Add(30 * time.Minute)
	r2 := res.Resolve(context.Background(), "USD", "EUR")
	if r2.Source != "cache" || math.Abs(r2.Exchange.Rate-0.8) > 1e-9 {
		t.Fatalf("r2 = %+v, want cache 0.8", r2)
	}

	// 3. Inverse cache hit EUR/USD -> 1 / 0.8 = 1.25 without upstream call.
	r3 := res.Resolve(context.Background(), "EUR", "USD")
	if r3.Source != "cache" || math.Abs(r3.Exchange.Rate-1.25) > 1e-9 {
		t.Fatalf("r3 = %+v, want inverse cache 1.25", r3)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}

	// 4. Advance past 60m fresh TTL (2h total) and fail upstream 503 -> stale inverse hit.
	now = now.Add(90 * time.Minute) // total age 2h
	failStatus.Store(http.StatusServiceUnavailable)
	r4 := res.Resolve(context.Background(), "EUR", "USD")
	if r4.Source != "stale" || r4.ErrorCode != http.StatusServiceUnavailable || math.Abs(r4.Exchange.Rate-1.25) > 1e-9 {
		t.Fatalf("r4 = %+v, want stale 1.25 with 503", r4)
	}
	if r4.CacheAge != 2*time.Hour {
		t.Errorf("r4.CacheAge = %v, want 2h", r4.CacheAge)
	}

	// 5. Advance past 24h stale TTL (25h total) -> error and evicted.
	now = now.Add(23 * time.Hour)
	r5 := res.Resolve(context.Background(), "USD", "EUR")
	if r5.Source != "error" || r5.ErrorCode != http.StatusServiceUnavailable {
		t.Fatalf("r5 = %+v, want error 503", r5)
	}
	if res.PositiveLen() != 0 {
		t.Errorf("PositiveLen = %d, want 0 after stale expiry", res.PositiveLen())
	}
}

func TestNegativeCachingOn400_404_AndZeroRate(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("symbol") {
		case "USD/AAA":
			// TwelveData JSON error payload inside HTTP 200 with code 400.
			_, _ = w.Write([]byte(`{"code":400,"message":"symbol not found","status":"error"}`))
		case "USD/BBB":
			w.WriteHeader(http.StatusNotFound)
		case "USD/CCC":
			_, _ = w.Write([]byte(`{"symbol":"USD/CCC","rate":0}`))
		case "USD/DDD":
			// 500 must NOT be negative cached.
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_, _ = w.Write([]byte(`{"symbol":"USD/EUR","rate":0.9}`))
		}
	}))
	defer srv.Close()

	res := New(Config{
		TwelveDataAPIKey:  "td-key",
		TwelveDataEnabled: true,
		TwelveDataBaseURL: srv.URL,
		Client:            srv.Client(),
		Now:               func() time.Time { return now },
	})

	// JSON 400 error -> negative cached for 1h.
	r1 := res.Resolve(context.Background(), "USD", "AAA")
	if r1.Source != "error" || r1.ErrorCode != http.StatusBadRequest {
		t.Fatalf("USD/AAA = %+v, want error 400", r1)
	}
	// Repeat call within 1h hits negative cache (no upstream call).
	r1b := res.Resolve(context.Background(), "USD", "AAA")
	if r1b.Source != "error" || r1b.ErrorCode != http.StatusBadRequest {
		t.Fatalf("USD/AAA repeat = %+v, want cached error 400", r1b)
	}
	if calls.Load() != 1 {
		t.Errorf("calls after cached 400 = %d, want 1", calls.Load())
	}

	// HTTP 404 -> negative cached.
	r2 := res.Resolve(context.Background(), "USD", "BBB")
	if r2.Source != "error" || r2.ErrorCode != http.StatusNotFound {
		t.Fatalf("USD/BBB = %+v, want error 404", r2)
	}
	_ = res.Resolve(context.Background(), "USD", "BBB")

	// Zero rate -> negative cached.
	r3 := res.Resolve(context.Background(), "USD", "CCC")
	if r3.Source != "error" || r3.ErrorCode != http.StatusBadRequest {
		t.Fatalf("USD/CCC = %+v, want error 400", r3)
	}
	_ = res.Resolve(context.Background(), "USD", "CCC")

	// HTTP 500 -> NOT negative cached (hits upstream again).
	_ = res.Resolve(context.Background(), "USD", "DDD")
	_ = res.Resolve(context.Background(), "USD", "DDD")

	// Positive entry alongside negative entries.
	_ = res.Resolve(context.Background(), "USD", "EUR")

	// Total upstream calls: AAA(1) + BBB(1) + CCC(1) + DDD(2) + EUR(1) = 6.
	if calls.Load() != 6 {
		t.Errorf("total upstream calls = %d, want 6", calls.Load())
	}
	if res.PositiveLen() != 1 || res.NegativeLen() != 3 {
		t.Errorf("counts = (pos=%d, neg=%d), want (1, 3)", res.PositiveLen(), res.NegativeLen())
	}

	// Advance past 1h negative TTL -> negative entry expires and re-fetches.
	now = now.Add(61 * time.Minute)
	_ = res.Resolve(context.Background(), "USD", "AAA")
	if calls.Load() != 7 {
		t.Errorf("calls after 1h negative expiry = %d, want 7", calls.Load())
	}
}

func TestSharedLRUCapTracksPositiveAndNegativeSeparately(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		sym := r.URL.Query().Get("symbol")
		if sym[0] == 'X' {
			_, _ = w.Write([]byte(`{"code":400,"status":"error"}`))
			return
		}
		_, _ = w.Write([]byte(`{"rate":1.5}`))
	}))
	defer srv.Close()

	res := New(Config{
		TwelveDataAPIKey:  "td-key",
		TwelveDataEnabled: true,
		TwelveDataBaseURL: srv.URL,
		Client:            srv.Client(),
		Now:               func() time.Time { return now },
		MaxEntries:        3,
	})

	// Insert 2 positive + 1 negative -> cap reached (pos=2, neg=1).
	_ = res.Resolve(context.Background(), "A01", "USD")
	_ = res.Resolve(context.Background(), "A02", "USD")
	_ = res.Resolve(context.Background(), "X01", "USD")
	if res.PositiveLen() != 2 || res.NegativeLen() != 1 {
		t.Fatalf("counts = (%d, %d), want (2, 1)", res.PositiveLen(), res.NegativeLen())
	}

	// Insert another negative -> evicts oldest (A01 positive) -> (pos=1, neg=2).
	_ = res.Resolve(context.Background(), "X02", "USD")
	if res.PositiveLen() != 1 || res.NegativeLen() != 2 {
		t.Fatalf("counts after eviction = (%d, %d), want (1, 2)", res.PositiveLen(), res.NegativeLen())
	}

	// Insert 3 positives -> evicts all previous -> (pos=3, neg=0).
	for i := 3; i <= 5; i++ {
		_ = res.Resolve(context.Background(), fmt.Sprintf("A0%d", i), "USD")
	}
	if res.PositiveLen() != 3 || res.NegativeLen() != 0 {
		t.Fatalf("counts after 3 positives = (%d, %d), want (3, 0)", res.PositiveLen(), res.NegativeLen())
	}
}

func TestSingleflightCoalescesCanonicalPair(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("symbol") == "USD/EUR" {
			_, _ = w.Write([]byte(`{"rate":0.8}`))
			return
		}
		_, _ = w.Write([]byte(`{"rate":1.25}`))
	}))
	defer srv.Close()

	res := New(Config{
		TwelveDataAPIKey:  "td-key",
		TwelveDataEnabled: true,
		TwelveDataBaseURL: srv.URL,
		Client:            srv.Client(),
	})

	var wg sync.WaitGroup
	var rDirect, rInverse Result

	wg.Add(1)
	go func() {
		defer wg.Done()
		rDirect = res.Resolve(context.Background(), "USD", "EUR")
	}()

	<-started

	wg.Add(1)
	go func() {
		defer wg.Done()
		rInverse = res.Resolve(context.Background(), "EUR", "USD")
	}()

	// Let second goroutine join the canonical singleflight group.
	time.Sleep(20 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 coalesced upstream call", calls.Load())
	}
	if rDirect.Source != "remote" || math.Abs(rDirect.Exchange.Rate-0.8) > 1e-9 {
		t.Errorf("rDirect = %+v, want remote 0.8", rDirect)
	}
	if rInverse.Source != "remote" || math.Abs(rInverse.Exchange.Rate-1.25) > 1e-9 {
		t.Errorf("rInverse = %+v, want remote 1.25", rInverse)
	}
}
