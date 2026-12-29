package ratelimit

import (
	"container/list"
	"crypto/sha256"
	"math"
	"sync"
	"time"
)

const (
	// DefaultMaxKeys is the maximum number of hashed Device IDs tracked per replica.
	DefaultMaxKeys = 100_000
	// DailyLimit is the maximum allowed requests per Device ID per 24h fixed window.
	DailyLimit = 300
	// DailyWindow is the duration of the fixed daily quota window from the first request.
	DailyWindow = 24 * time.Hour
	// BurstWindow is the minimum interval between allowed requests for the same Device ID.
	BurstWindow = 5 * time.Second
)

// Reason identifies why a request was rejected by the rate limiter.
type Reason string

const (
	ReasonThrottle5s Reason = "throttle_5s"
	ReasonDailyQuota Reason = "daily_quota"
)

// Decision is the result of a rate-limit check.
type Decision struct {
	Allowed    bool
	Reason     Reason
	RetryAfter int
}

// Config configures a Limiter. Zero values pick spec defaults.
type Config struct {
	MaxKeys int
	Now     func() time.Time
}

type bucket struct {
	key         [32]byte
	windowStart time.Time
	count       int
	lastAllowed time.Time
}

// Limiter enforces per-Device ID burst (1 req / 5s) and daily (300 req / 24h) limits.
type Limiter struct {
	mu      sync.Mutex
	maxKeys int
	now     func() time.Time
	entries map[[32]byte]*list.Element
	order   *list.List
}

// New constructs a bounded per-Device ID rate limiter.
func New(cfg Config) *Limiter {
	maxKeys := cfg.MaxKeys
	if maxKeys <= 0 {
		maxKeys = DefaultMaxKeys
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &Limiter{
		maxKeys: maxKeys,
		now:     now,
		entries: make(map[[32]byte]*list.Element),
		order:   list.New(),
	}
}

// Allow evaluates the daily quota before the 5s burst window so retries after
// daily exhaustion keep the true remaining 24h Retry-After.
func (l *Limiter) Allow(deviceID string) Decision {
	key := sha256.Sum256([]byte(deviceID))

	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()

	if elem, ok := l.entries[key]; ok {
		b := elem.Value.(*bucket)

		dailyExpired := now.Sub(b.windowStart) >= DailyWindow
		if !dailyExpired && b.count >= DailyLimit {
			remaining := b.windowStart.Add(DailyWindow).Sub(now)
			return Decision{
				Allowed:    false,
				Reason:     ReasonDailyQuota,
				RetryAfter: ceilSecondsMin1(remaining),
			}
		}

		if now.Sub(b.lastAllowed) < BurstWindow {
			remaining := b.lastAllowed.Add(BurstWindow).Sub(now)
			return Decision{
				Allowed:    false,
				Reason:     ReasonThrottle5s,
				RetryAfter: ceilSecondsMin1(remaining),
			}
		}

		if dailyExpired {
			b.windowStart = now
			b.count = 1
			l.order.MoveToFront(elem)
		} else {
			b.count++
		}
		b.lastAllowed = now
		return Decision{Allowed: true}
	}

	if len(l.entries) >= l.maxKeys {
		l.evictForInsert(now)
	}

	b := &bucket{
		key:         key,
		windowStart: now,
		count:       1,
		lastAllowed: now,
	}
	l.entries[key] = l.order.PushFront(b)
	return Decision{Allowed: true}
}

// Len returns the number of currently tracked Device ID buckets.
func (l *Limiter) Len() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int64(len(l.entries))
}

func (l *Limiter) evictForInsert(now time.Time) {
	// Purge expired entries from the oldest end first.
	for back := l.order.Back(); back != nil; {
		prev := back.Prev()
		b := back.Value.(*bucket)
		if now.Sub(b.windowStart) >= DailyWindow && now.Sub(b.lastAllowed) >= BurstWindow {
			delete(l.entries, b.key)
			l.order.Remove(back)
			back = prev
			continue
		}
		break
	}
	for len(l.entries) >= l.maxKeys {
		back := l.order.Back()
		if back == nil {
			break
		}
		b := back.Value.(*bucket)
		delete(l.entries, b.key)
		l.order.Remove(back)
	}
}

func ceilSecondsMin1(d time.Duration) int {
	sec := int(math.Ceil(d.Seconds()))
	if sec < 1 {
		return 1
	}
	return sec
}
