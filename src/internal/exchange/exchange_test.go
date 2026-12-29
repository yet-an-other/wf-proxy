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

	ffSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ffSrv.Close()

	metrics := &fakeMetrics{}
	res := New(Config{
		TwelveDataAPIKey:   "td-key",
		TwelveDataEnabled:  true,
		TwelveDataBaseURL:  srv.URL,
		FrankfurterBaseURL: ffSrv.URL,
		Client:             srv.Client(),
		Now:                func() time.Time { return now },
		Metrics:            metrics,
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

	ffSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer ffSrv.Close()

	res := New(Config{
		TwelveDataAPIKey:   "td-key",
		TwelveDataEnabled:  true,
		TwelveDataBaseURL:  srv.URL,
		FrankfurterBaseURL: ffSrv.URL,
		Client:             srv.Client(),
		Now:                func() time.Time { return now },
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

	// HTTP 500 -> NOT negative cached (opens breaker for 60s, then hits upstream again).
	_ = res.Resolve(context.Background(), "USD", "DDD")
	now = now.Add(61 * time.Second)
	_ = res.Resolve(context.Background(), "USD", "DDD")
	now = now.Add(61 * time.Second)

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

func TestEightPerMinuteGuardRoutesOverflowToFrankfurter(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var tdCalls, ffCalls atomic.Int32

	tdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tdCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rate":1.1}`))
	}))
	defer tdSrv.Close()

	ffSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ffCalls.Add(1)
		if r.URL.Path != "/v2/rates" || r.URL.Query().Get("base") != "usd" {
			t.Errorf("unexpected Frankfurter request: %s", r.URL.String())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"date":"2026-06-01","base":"USD","quote":"EUR","rate":0.9},{"date":"2026-06-01","base":"USD","quote":"GBP","rate":0.8}]`))
	}))
	defer ffSrv.Close()

	res := New(Config{
		TwelveDataAPIKey:   "td-key",
		TwelveDataEnabled:  true,
		TwelveDataBaseURL:  tdSrv.URL,
		FrankfurterBaseURL: ffSrv.URL,
		Client:             tdSrv.Client(),
		Now:                func() time.Time { return now },
	})

	// First 8 distinct pairs hit TwelveData.
	for i := 1; i <= 8; i++ {
		r := res.Resolve(context.Background(), "USD", fmt.Sprintf("C%02d", i))
		if r.Source != "remote" || r.Exchange.Provider != ProviderTwelveData {
			t.Fatalf("call %d = %+v, want remote TwelveData", i, r)
		}
	}
	if tdCalls.Load() != 8 || ffCalls.Load() != 0 {
		t.Fatalf("calls after 8 = (td=%d, ff=%d), want (8, 0)", tdCalls.Load(), ffCalls.Load())
	}

	// 9th pair within 60s routes straight to Frankfurter without calling TwelveData or tripping breaker.
	r9 := res.Resolve(context.Background(), "USD", "EUR")
	if r9.Source != "remote" || r9.Exchange.Provider != ProviderFrankfurter || math.Abs(r9.Exchange.Rate-0.9) > 1e-9 {
		t.Fatalf("r9 = %+v, want remote Frankfurter 0.9", r9)
	}
	if tdCalls.Load() != 8 || ffCalls.Load() != 1 {
		t.Fatalf("calls after overflow = (td=%d, ff=%d), want (8, 1)", tdCalls.Load(), ffCalls.Load())
	}
	if res.CircuitBreakerOpen() != 0 {
		t.Errorf("CircuitBreakerOpen = %d, want 0 on local 8/min overflow", res.CircuitBreakerOpen())
	}

	// Advance 61s -> sliding window clears, TwelveData is called again.
	now = now.Add(61 * time.Second)
	r10 := res.Resolve(context.Background(), "USD", "JPY")
	if r10.Source != "remote" || r10.Exchange.Provider != ProviderTwelveData {
		t.Fatalf("r10 = %+v, want remote TwelveData after 61s", r10)
	}
	if tdCalls.Load() != 9 {
		t.Errorf("tdCalls = %d, want 9", tdCalls.Load())
	}
}

func TestCircuitBreakerBehavior(t *testing.T) {
	now := time.Date(2026, 6, 1, 14, 30, 0, 0, time.UTC)
	var tdCalls atomic.Int32
	var tdMode atomic.Value
	tdMode.Store("400")

	tdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		tdCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch tdMode.Load().(string) {
		case "400":
			_, _ = w.Write([]byte(`{"code":400,"status":"error","message":"invalid symbol"}`))
		case "404":
			w.WriteHeader(http.StatusNotFound)
		case "503":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "429_min":
			_, _ = w.Write([]byte(`{"code":429,"status":"error","message":"You have run out of API credits for the current minute."}`))
		case "429_day":
			_, _ = w.Write([]byte(`{"code":429,"status":"error","message":"You have run out of API credits for the day (800/day)."}`))
		case "ok":
			_, _ = w.Write([]byte(`{"rate":0.95}`))
		}
	}))
	defer tdSrv.Close()

	ffSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"date":"2026-06-01","base":"USD","quote":"EUR","rate":0.92},{"date":"2026-06-01","base":"USD","quote":"GBP","rate":0.80}]`))
	}))
	defer ffSrv.Close()

	res := New(Config{
		TwelveDataAPIKey:   "td-key",
		TwelveDataEnabled:  true,
		TwelveDataBaseURL:  tdSrv.URL,
		FrankfurterBaseURL: ffSrv.URL,
		Client:             tdSrv.Client(),
		Now:                func() time.Time { return now },
	})

	// 400 and 404 must NOT open the circuit breaker.
	_ = res.Resolve(context.Background(), "USD", "BAD")
	tdMode.Store("404")
	_ = res.Resolve(context.Background(), "USD", "NOPE")
	if res.CircuitBreakerOpen() != 0 {
		t.Fatalf("CircuitBreakerOpen = %d after 400/404, want 0", res.CircuitBreakerOpen())
	}

	// 503 opens breaker for 60s and falls back to Frankfurter.
	tdMode.Store("503")
	r503 := res.Resolve(context.Background(), "USD", "EUR")
	if r503.Source != "remote" || r503.Exchange.Provider != ProviderFrankfurter {
		t.Fatalf("r503 = %+v, want Frankfurter fallback", r503)
	}
	if res.CircuitBreakerOpen() != 1 {
		t.Fatalf("CircuitBreakerOpen = %d after 503, want 1", res.CircuitBreakerOpen())
	}
	callsBefore := tdCalls.Load()

	// At +59s breaker is still open (no TwelveData call).
	now = now.Add(59 * time.Second)
	if res.CircuitBreakerOpen() != 1 {
		t.Fatalf("CircuitBreakerOpen at +59s = 0, want 1")
	}
	_ = res.Resolve(context.Background(), "USD", "GBP")
	if tdCalls.Load() != callsBefore {
		t.Errorf("TwelveData called while breaker open: %d vs %d", tdCalls.Load(), callsBefore)
	}

	// At +60s breaker closes; per-minute 429 re-opens it for 60s.
	now = now.Add(1 * time.Second)
	if res.CircuitBreakerOpen() != 0 {
		t.Fatalf("CircuitBreakerOpen at +60s = 1, want 0")
	}
	tdMode.Store("429_min")
	rMin := res.Resolve(context.Background(), "USD", "GBP")
	if rMin.Source != "cache" || rMin.Exchange.Provider != ProviderFrankfurter {
		t.Fatalf("rMin = %+v, want cached Frankfurter fallback", rMin)
	}
	if res.CircuitBreakerOpen() != 1 {
		t.Fatalf("CircuitBreakerOpen after per-minute 429 = 0, want 1")
	}

	// Advance 60s -> breaker closes. Trigger daily 429 -> opens until next 00:00 UTC.
	now = now.Add(60 * time.Second) // 14:32:00 UTC
	tdMode.Store("429_day")
	_ = res.Resolve(context.Background(), "USD", "GBP")
	if res.CircuitBreakerOpen() != 1 {
		t.Fatalf("CircuitBreakerOpen after daily 429 = 0, want 1")
	}

	// At 23:59:59 UTC same day -> still open.
	now = time.Date(2026, 6, 1, 23, 59, 59, 0, time.UTC)
	if res.CircuitBreakerOpen() != 1 {
		t.Fatalf("CircuitBreakerOpen at 23:59:59 UTC = 0, want 1")
	}

	// At 00:00:00 UTC next day -> closed, TwelveData works again.
	now = time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC)
	if res.CircuitBreakerOpen() != 0 {
		t.Fatalf("CircuitBreakerOpen at 00:00:00 UTC = 1, want 0")
	}
	tdMode.Store("ok")
	rOK := res.Resolve(context.Background(), "USD", "CHF")
	if rOK.Source != "remote" || rOK.Exchange.Provider != ProviderTwelveData || math.Abs(rOK.Exchange.Rate-0.95) > 1e-9 {
		t.Fatalf("rOK = %+v, want remote TwelveData 0.95 after UTC midnight reset", rOK)
	}
}

func TestFrankfurterCrossRatesStaleGraceAndRetryCooldown(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var ffCalls atomic.Int32
	var ffFail atomic.Bool

	ffSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ffCalls.Add(1)
		if ffFail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"date":"2026-06-01","base":"USD","quote":"EUR","rate":0.8},
			{"date":"2026-06-01","base":"USD","quote":"GBP","rate":0.6}
		]`))
	}))
	defer ffSrv.Close()

	metrics := &fakeMetrics{}
	// TwelveData disabled -> routes straight to Frankfurter v2.
	res := New(Config{
		TwelveDataAPIKey:   "none",
		TwelveDataEnabled:  false,
		FrankfurterBaseURL: ffSrv.URL,
		Client:             ffSrv.Client(),
		Now:                func() time.Time { return now },
		Metrics:            metrics,
	})

	// 1. Fresh remote fetch: USD/EUR = 0.8.
	r1 := res.Resolve(context.Background(), "USD", "EUR")
	if r1.Source != "remote" || r1.Exchange.Provider != ProviderFrankfurter || math.Abs(r1.Exchange.Rate-0.8) > 1e-9 {
		t.Fatalf("r1 = %+v, want remote Frankfurter 0.8", r1)
	}

	// 2. Cached cross-rates within 60m: EUR/USD = 1.25, EUR/GBP = 0.6/0.8 = 0.75.
	now = now.Add(30 * time.Minute)
	r2 := res.Resolve(context.Background(), "EUR", "USD")
	if r2.Source != "cache" || r2.Exchange.Provider != ProviderFrankfurter || math.Abs(r2.Exchange.Rate-1.25) > 1e-9 {
		t.Fatalf("r2 = %+v, want cache Frankfurter 1.25", r2)
	}
	r3 := res.Resolve(context.Background(), "EUR", "GBP")
	if r3.Source != "cache" || r3.Exchange.Provider != ProviderFrankfurter || math.Abs(r3.Exchange.Rate-0.75) > 1e-9 {
		t.Fatalf("r3 = %+v, want cache Frankfurter 0.75", r3)
	}
	if ffCalls.Load() != 1 {
		t.Fatalf("ffCalls = %d, want 1", ffCalls.Load())
	}

	// 3. Past 60m fresh TTL + Frankfurter fails 502 -> stale Frankfurter + 5m retry cooldown.
	now = now.Add(40 * time.Minute) // total age 70m
	ffFail.Store(true)
	r4 := res.Resolve(context.Background(), "EUR", "GBP")
	if r4.Source != "stale" || r4.Exchange.Provider != ProviderFrankfurter || r4.ErrorCode != http.StatusBadGateway || r4.CacheAge != 70*time.Minute {
		t.Fatalf("r4 = %+v, want stale Frankfurter 502 age 70m", r4)
	}
	if ffCalls.Load() != 2 {
		t.Fatalf("ffCalls = %d, want 2", ffCalls.Load())
	}

	// 4. Within 5m retry cooldown -> serves stale without calling Frankfurter again.
	now = now.Add(4 * time.Minute)
	r5 := res.Resolve(context.Background(), "USD", "EUR")
	if r5.Source != "stale" || r5.Exchange.Provider != ProviderFrankfurter || r5.ErrorCode != http.StatusBadGateway {
		t.Fatalf("r5 = %+v, want stale Frankfurter during cooldown", r5)
	}
	if ffCalls.Load() != 2 {
		t.Fatalf("ffCalls during 5m cooldown = %d, want 2", ffCalls.Load())
	}

	// 5. After 5m cooldown expires -> retries Frankfurter (still failing -> stale again).
	now = now.Add(2 * time.Minute)
	r6 := res.Resolve(context.Background(), "USD", "EUR")
	if r6.Source != "stale" || r6.Exchange.Provider != ProviderFrankfurter {
		t.Fatalf("r6 = %+v, want stale Frankfurter after retry", r6)
	}
	if ffCalls.Load() != 3 {
		t.Fatalf("ffCalls after 5m cooldown = %d, want 3", ffCalls.Load())
	}

	// 6. Past 24h stale TTL -> error.
	now = now.Add(23 * time.Hour)
	r7 := res.Resolve(context.Background(), "USD", "EUR")
	if r7.Source != "error" || r7.ErrorCode != http.StatusBadGateway {
		t.Fatalf("r7 = %+v, want error 502 after 24h expiry", r7)
	}

	// Verify Frankfurter metrics recorded.
	metrics.mu.Lock()
	defer metrics.mu.Unlock()
	var okCount, errCount int
	for _, c := range metrics.calls {
		if c.provider == ProviderFrankfurter && c.outcome == "ok" {
			okCount++
		}
		if c.provider == ProviderFrankfurter && c.outcome == "server_error" {
			errCount++
		}
	}
	if okCount != 1 || errCount != 3 {
		t.Errorf("Frankfurter metrics = (ok=%d, server_error=%d), want (1, 3)", okCount, errCount)
	}
}

func TestStaleTwelveDataLastResortWhenFrankfurterUnsupported(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var tdFail atomic.Bool

	tdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if tdFail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"rate":3.67}`))
	}))
	defer tdSrv.Close()

	// Frankfurter succeeds but does NOT include AED.
	ffSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"date":"2026-06-01","base":"USD","quote":"EUR","rate":0.9}]`))
	}))
	defer ffSrv.Close()

	res := New(Config{
		TwelveDataAPIKey:   "td-key",
		TwelveDataEnabled:  true,
		TwelveDataBaseURL:  tdSrv.URL,
		FrankfurterBaseURL: ffSrv.URL,
		Client:             tdSrv.Client(),
		Now:                func() time.Time { return now },
	})

	// Seed TwelveData with USD/AED.
	r1 := res.Resolve(context.Background(), "USD", "AED")
	if r1.Source != "remote" || r1.Exchange.Provider != ProviderTwelveData {
		t.Fatalf("r1 = %+v, want remote TwelveData", r1)
	}

	// Expire fresh TTL (2h), fail TwelveData -> Frankfurter lacks AED -> falls back to stale TwelveData.
	now = now.Add(2 * time.Hour)
	tdFail.Store(true)
	r2 := res.Resolve(context.Background(), "USD", "AED")
	if r2.Source != "stale" || r2.Exchange.Provider != ProviderTwelveData || math.Abs(r2.Exchange.Rate-3.67) > 1e-9 {
		t.Fatalf("r2 = %+v, want stale TwelveData 3.67", r2)
	}
	if r2.CacheAge != 2*time.Hour || r2.ErrorCode != http.StatusServiceUnavailable {
		t.Errorf("r2 stale metadata = (age=%v, code=%d), want (2h, 503)", r2.CacheAge, r2.ErrorCode)
	}
}
