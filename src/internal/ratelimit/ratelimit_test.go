package ratelimit

import (
	"fmt"
	"testing"
	"time"
)

type fakeClock struct {
	now time.Time
}

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func TestBurstThrottle5s(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)}
	lim := New(Config{Now: clk.Now})

	if d := lim.Allow("dev-1"); !d.Allowed {
		t.Fatalf("first request denied: %+v", d)
	}

	// Immediate retry at +0s: RetryAfter = 5.
	d := lim.Allow("dev-1")
	if d.Allowed || d.Reason != ReasonThrottle5s || d.RetryAfter != 5 {
		t.Fatalf("immediate retry = %+v, want denied throttle_5s RetryAfter=5", d)
	}

	// At +1.2s: remaining 3.8s -> ceil 4.
	clk.Advance(1200 * time.Millisecond)
	d = lim.Allow("dev-1")
	if d.Allowed || d.Reason != ReasonThrottle5s || d.RetryAfter != 4 {
		t.Fatalf("at +1.2s = %+v, want denied throttle_5s RetryAfter=4", d)
	}

	// At +4.999s (3.799s later): remaining 1ms -> ceil 1 (min 1).
	clk.Advance(3799 * time.Millisecond)
	d = lim.Allow("dev-1")
	if d.Allowed || d.Reason != ReasonThrottle5s || d.RetryAfter != 1 {
		t.Fatalf("at +4.999s = %+v, want denied throttle_5s RetryAfter=1", d)
	}

	// At exactly +5.000s: allowed again.
	clk.Advance(time.Millisecond)
	if d := lim.Allow("dev-1"); !d.Allowed {
		t.Fatalf("at +5s denied: %+v", d)
	}
}

func TestDailyQuotaAndDailyBeforeBurstOrdering(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	lim := New(Config{Now: clk.Now})

	// Exhaust 300 requests spaced 5s apart (total elapsed = 299 * 5s = 1495s).
	for i := range DailyLimit {
		if i > 0 {
			clk.Advance(BurstWindow)
		}
		if d := lim.Allow("dev-daily"); !d.Allowed {
			t.Fatalf("request %d/%d denied: %+v", i+1, DailyLimit, d)
		}
	}

	// Immediate retry within 5s of 300th request MUST report daily_quota with ~24h Retry-After,
	// not throttle_5s with Retry-After <= 5.
	clk.Advance(time.Second) // elapsed = 1496s, remaining = 86400 - 1496 = 84904s
	d := lim.Allow("dev-daily")
	if d.Allowed || d.Reason != ReasonDailyQuota || d.RetryAfter != 84904 {
		t.Fatalf("301st immediate retry = %+v, want denied daily_quota RetryAfter=84904", d)
	}

	// Another immediate retry 1s later still keeps the true remaining 24h Retry-After.
	clk.Advance(time.Second) // elapsed = 1497s, remaining = 84903s
	d = lim.Allow("dev-daily")
	if d.Allowed || d.Reason != ReasonDailyQuota || d.RetryAfter != 84903 {
		t.Fatalf("302nd immediate retry = %+v, want denied daily_quota RetryAfter=84903", d)
	}

	// Advance to 500ms before 24h reset: still denied with min-1 ceiling = 1.
	clk.Advance(84902*time.Second + 500*time.Millisecond)
	d = lim.Allow("dev-daily")
	if d.Allowed || d.Reason != ReasonDailyQuota || d.RetryAfter != 1 {
		t.Fatalf("500ms before reset = %+v, want denied daily_quota RetryAfter=1", d)
	}

	// Advance past 24h window: daily quota resets and request is allowed.
	clk.Advance(500 * time.Millisecond)
	if d := lim.Allow("dev-daily"); !d.Allowed {
		t.Fatalf("at 24h reset denied: %+v", d)
	}
}

func TestDailyWindowResetsButRespectsRecentBurst(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	lim := New(Config{Now: clk.Now})

	// First request starts window at 00:00:00.
	if d := lim.Allow("dev-edge"); !d.Allowed {
		t.Fatalf("first request denied: %+v", d)
	}

	// Second request at 23:59:58 (2s before window expiry).
	clk.Advance(24*time.Hour - 2*time.Second)
	if d := lim.Allow("dev-edge"); !d.Allowed {
		t.Fatalf("second request denied: %+v", d)
	}

	// At 24:00:00, daily window expired, but 5s burst since 23:59:58 still has 3s left.
	clk.Advance(2 * time.Second)
	d := lim.Allow("dev-edge")
	if d.Allowed || d.Reason != ReasonThrottle5s || d.RetryAfter != 3 {
		t.Fatalf("at 24:00:00 = %+v, want denied throttle_5s RetryAfter=3", d)
	}

	// At 24:00:03, allowed and starts a fresh 24h window.
	clk.Advance(3 * time.Second)
	if d := lim.Allow("dev-edge"); !d.Allowed {
		t.Fatalf("at 24:00:03 denied: %+v", d)
	}
}

func TestKeyCaseSensitivityUntrimmedAndSharedPlaceholders(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	lim := New(Config{Now: clk.Now})

	// Case-sensitive and untrimmed keys get independent buckets.
	for _, did := range []string{"abc", "ABC", " abc", "abc ", "unknown", "null"} {
		if d := lim.Allow(did); !d.Allowed {
			t.Fatalf("first request for %q denied: %+v", did, d)
		}
	}
	if got := lim.Len(); got != 6 {
		t.Fatalf("Len() = %d, want 6", got)
	}

	// Shared buckets for literal "unknown" and "null" throttle on second immediate hit.
	for _, did := range []string{"unknown", "null", " abc"} {
		if d := lim.Allow(did); d.Allowed || d.Reason != ReasonThrottle5s {
			t.Fatalf("second request for %q = %+v, want throttle_5s", did, d)
		}
	}
}

func TestCapEvictsExpiredThenOldest(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	lim := New(Config{MaxKeys: 3, Now: clk.Now})

	lim.Allow("k1")
	clk.Advance(time.Second)
	lim.Allow("k2")
	clk.Advance(time.Second)
	lim.Allow("k3")
	if lim.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", lim.Len())
	}

	// At cap with no expired entries: inserting k4 evicts oldest (k1).
	clk.Advance(time.Second)
	lim.Allow("k4")
	if lim.Len() != 3 {
		t.Fatalf("Len() after eviction = %d, want 3", lim.Len())
	}
	// k1 was evicted, so it is allowed immediately despite <5s elapsed.
	if d := lim.Allow("k1"); !d.Allowed {
		t.Fatalf("evicted k1 should be allowed: %+v", d)
	}
	// Inserting k1 evicted k2; k3 and k4 remain tracked (wait: k3 is at +2s, now +3s -> 1s elapsed < 5s).
	if d := lim.Allow("k4"); d.Allowed {
		t.Fatalf("k4 should still be throttled, got %+v", d)
	}

	// Advance past 24h so all existing entries expire; inserting a new key purges expired entries.
	clk.Advance(25 * time.Hour)
	lim.Allow("fresh")
	if lim.Len() != 1 {
		t.Fatalf("Len() after expired sweep = %d, want 1", lim.Len())
	}

	// Older bucket retried near hour 24 must still be evicted before a younger live bucket.
	lim2 := New(Config{MaxKeys: 2, Now: clk.Now})
	lim2.Allow("old-retried")
	clk.Advance(23 * time.Hour)
	lim2.Allow("live-burst")
	clk.Advance(59 * time.Minute)
	lim2.Allow("old-retried") // retried at 23h59m
	clk.Advance(2 * time.Minute)
	lim2.Allow("live-burst") // active: 1h01m into window, 0s since lastAllowed
	clk.Advance(time.Second)
	lim2.Allow("incoming") // old-retried is expired (>24h and >5s); live-burst is active
	if d := lim2.Allow("live-burst"); d.Allowed || d.Reason != ReasonThrottle5s {
		t.Fatalf("live-burst was prematurely evicted: %+v", d)
	}
}

func TestDefaultMaxKeysCap100000(t *testing.T) {
	clk := &fakeClock{now: time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)}
	lim := New(Config{Now: clk.Now})

	for i := range DefaultMaxKeys + 5 {
		if d := lim.Allow(fmt.Sprintf("dev-%d", i)); !d.Allowed {
			t.Fatalf("dev-%d denied: %+v", i, d)
		}
	}
	if got := lim.Len(); got != DefaultMaxKeys {
		t.Fatalf("Len() = %d, want %d", got, DefaultMaxKeys)
	}
}
