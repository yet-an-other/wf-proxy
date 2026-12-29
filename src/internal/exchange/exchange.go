package exchange

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hashicorp/golang-lru/v2/simplelru"
	"golang.org/x/sync/singleflight"

	"github.com/yet-an-other/wf-proxy/internal/cache"
)

const (
	ProviderTwelveData        = "TwelveData"
	ProviderFrankfurter       = "Frankfurter"
	DefaultTwelveDataBaseURL  = "https://api.twelvedata.com"
	DefaultFrankfurterBaseURL = "https://api.frankfurter.dev"
	FreshTTL                  = 60 * time.Minute
	StaleTTL                  = 24 * time.Hour
	NegativeTTL               = 60 * time.Minute
	FrankfurterRetryCooldown  = 5 * time.Minute
	TwelveDataRateLimit       = 8
	TwelveDataRateWindow      = time.Minute
	BreakerTransientCooldown  = 60 * time.Second
	MaxEntries                = 1_000
	UpstreamTimeout           = 5 * time.Second
	maxBodyBytes              = 2 << 20
)

// Exchange holds a resolved currency exchange rate and provider name.
type Exchange struct {
	Rate     float64
	Provider string
}

// Result describes a currency exchange resolution outcome.
type Result struct {
	Exchange    Exchange
	Source      string // "cache", "remote", "stale", "error"
	CacheAge    time.Duration
	ErrorCode   int
	ErrorReason string
}

// UpstreamMetrics records outbound exchange provider call counts and latency.
type UpstreamMetrics interface {
	RecordUpstreamCall(ctx context.Context, provider, outcome string, duration time.Duration)
}

// Config configures a currency exchange Resolver.
type Config struct {
	TwelveDataAPIKey   string
	TwelveDataEnabled  bool
	TwelveDataBaseURL  string
	FrankfurterBaseURL string
	Client             *http.Client
	DrainCtx           context.Context
	Now                func() time.Time
	Metrics            UpstreamMetrics
	MaxEntries         int
	FreshTTL           time.Duration
	StaleTTL           time.Duration
	NegativeTTL        time.Duration
	UpstreamTimeout    time.Duration
}

type cacheEntry struct {
	rate      float64
	fetchedAt time.Time
	negative  bool
	errCode   int
	errReason string
}

type sfOutcome struct {
	base      string
	target    string
	rate      float64
	fromCache bool
}

type ffOutcome struct {
	rates     map[string]float64
	fromCache bool
}

type upstreamError struct {
	code        int
	reason      string
	negative    bool
	tripBreaker bool
	dailyLimit  bool
}

func (e *upstreamError) Error() string { return e.reason }

var errTwelveDataSkipped = errors.New("twelvedata skipped")

type twelveDataResponse struct {
	Status  string  `json:"status"`
	Code    int     `json:"code"`
	Message string  `json:"message"`
	Rate    float64 `json:"rate"`
}

type frankfurterRate struct {
	Date  string  `json:"date"`
	Base  string  `json:"base"`
	Quote string  `json:"quote"`
	Rate  float64 `json:"rate"`
}

// Resolver resolves currency pairs via TwelveData with a local 8 req/min guard,
// circuit breaker, direct/inverse + negative caching, and Frankfurter v2 bulk USD fallback.
type Resolver struct {
	apiKey          string
	enabled         bool
	baseURL         string
	ffBaseURL       string
	client          *http.Client
	drainCtx        context.Context
	now             func() time.Time
	metrics         UpstreamMetrics
	freshTTL        time.Duration
	staleTTL        time.Duration
	negativeTTL     time.Duration
	upstreamTimeout time.Duration

	mu               sync.Mutex
	lru              *simplelru.LRU[string, cacheEntry]
	positiveCount    int64
	negativeCount    int64
	tdCallTimes      []time.Time
	breakerOpenUntil time.Time

	ffRates         map[string]float64
	ffFetchedAt     time.Time
	ffRetryAfter    time.Time
	ffLastErrCode   int
	ffLastErrReason string

	sf   singleflight.Group
	ffSF singleflight.Group
}

// New constructs a currency exchange Resolver.
func New(cfg Config) *Resolver {
	baseURL := strings.TrimRight(cfg.TwelveDataBaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultTwelveDataBaseURL
	}
	ffBaseURL := strings.TrimRight(cfg.FrankfurterBaseURL, "/")
	if ffBaseURL == "" {
		ffBaseURL = DefaultFrankfurterBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	drainCtx := cfg.DrainCtx
	if drainCtx == nil {
		drainCtx = context.Background()
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	maxEntries := cfg.MaxEntries
	if maxEntries <= 0 {
		maxEntries = MaxEntries
	}
	freshTTL := cfg.FreshTTL
	if freshTTL <= 0 {
		freshTTL = FreshTTL
	}
	staleTTL := cfg.StaleTTL
	if staleTTL <= 0 {
		staleTTL = StaleTTL
	}
	negativeTTL := cfg.NegativeTTL
	if negativeTTL <= 0 {
		negativeTTL = NegativeTTL
	}
	timeout := cfg.UpstreamTimeout
	if timeout <= 0 {
		timeout = UpstreamTimeout
	}

	r := &Resolver{
		apiKey:          cfg.TwelveDataAPIKey,
		enabled:         cfg.TwelveDataEnabled && cfg.TwelveDataAPIKey != "" && cfg.TwelveDataAPIKey != "none",
		baseURL:         baseURL,
		ffBaseURL:       ffBaseURL,
		client:          client,
		drainCtx:        drainCtx,
		now:             now,
		metrics:         cfg.Metrics,
		freshTTL:        freshTTL,
		staleTTL:        staleTTL,
		negativeTTL:     negativeTTL,
		upstreamTimeout: timeout,
	}

	lru, err := simplelru.NewLRU[string, cacheEntry](maxEntries, func(_ string, ent cacheEntry) {
		if ent.negative {
			r.negativeCount--
		} else {
			r.positiveCount--
		}
	})
	if err != nil {
		panic(fmt.Sprintf("exchange.New: %v", err))
	}
	r.lru = lru
	return r
}

// PositiveLen returns the current number of positive entries in the shared LRU.
func (r *Resolver) PositiveLen() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.positiveCount
}

// NegativeLen returns the current number of negative entries in the shared LRU.
func (r *Resolver) NegativeLen() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.negativeCount
}

// CircuitBreakerOpen reports 1 if the TwelveData circuit breaker is currently open, else 0.
func (r *Resolver) CircuitBreakerOpen() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now().Before(r.breakerOpenUntil) {
		return 1
	}
	return 0
}

// Resolve looks up or fetches the exchange rate for base -> target.
func (r *Resolver) Resolve(ctx context.Context, base, target string) Result {
	bc := strings.ToUpper(strings.TrimSpace(base))
	tc := strings.ToUpper(strings.TrimSpace(target))
	directKey := bc + "/" + tc
	inverseKey := tc + "/" + bc

	// 1. Fresh TwelveData cache (direct/inverse positive or negative) when enabled.
	if r.enabled {
		if res, ok := r.lookupFresh(directKey, inverseKey); ok {
			return res
		}
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		return Result{
			Source:      "error",
			ErrorCode:   http.StatusInternalServerError,
			ErrorReason: "request canceled",
		}
	}

	// 2. Live TwelveData via singleflight if enabled, breaker closed, and under 8 req/min.
	var tdErr error
	if r.enabled {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			tdErr = ctx.Err()
		} else if r.canTryTwelveData(r.now()) {
			res, done, err := r.resolveTwelveData(ctx, bc, tc, directKey, inverseKey)
			if done {
				return res
			}
			tdErr = err
		}
	}

	// 3. Frankfurter v2 bulk USD table fallback (fresh or stale up to 24h).
	if res, ok, ffErr := r.resolveFrankfurter(ctx, bc, tc); ok {
		return res
	} else {
		// 4. Stale TwelveData entry up to 24h as last resort.
		fallbackErr := tdErr
		if fallbackErr == nil {
			fallbackErr = ffErr
		}
		return r.errorOrStale(directKey, inverseKey, fallbackErr)
	}
}

func (r *Resolver) resolveTwelveData(ctx context.Context, bc, tc, directKey, inverseKey string) (Result, bool, error) {
	sfKey := canonicalKey(bc, tc)
	ch := r.sf.DoChan(sfKey, func() (any, error) {
		if res, ok := r.lookupFresh(directKey, inverseKey); ok {
			if res.Source == "error" {
				return nil, &upstreamError{
					code:     res.ErrorCode,
					reason:   res.ErrorReason,
					negative: true,
				}
			}
			return sfOutcome{
				base:      bc,
				target:    tc,
				rate:      res.Exchange.Rate,
				fromCache: true,
			}, nil
		}

		if !r.tryAcquireTwelveData(r.now()) {
			return nil, errTwelveDataSkipped
		}

		fetchCtx, cancel := context.WithTimeout(r.drainCtx, r.upstreamTimeout)
		defer cancel()

		rate, err := r.fetchTwelveData(fetchCtx, bc, tc)
		if err != nil {
			var ue *upstreamError
			if errors.As(err, &ue) {
				if ue.negative {
					r.putEntry(directKey, cacheEntry{
						fetchedAt: r.now(),
						negative:  true,
						errCode:   ue.code,
						errReason: ue.reason,
					})
				}
				if ue.tripBreaker {
					r.openBreaker(r.now(), ue.dailyLimit)
				}
			}
			return nil, err
		}

		r.putEntry(directKey, cacheEntry{
			rate:      rate,
			fetchedAt: r.now(),
		})
		return sfOutcome{
			base:   bc,
			target: tc,
			rate:   rate,
		}, nil
	})

	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return Result{
				Source:      "error",
				ErrorCode:   http.StatusInternalServerError,
				ErrorReason: "request canceled",
			}, true, nil
		}
		return Result{}, false, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			if errors.Is(res.Err, errTwelveDataSkipped) {
				return Result{}, false, nil
			}
			var ue *upstreamError
			if errors.As(res.Err, &ue) && ue.negative {
				return Result{
					Source:      "error",
					ErrorCode:   ue.code,
					ErrorReason: ue.reason,
				}, true, nil
			}
			return Result{}, false, res.Err
		}

		out := res.Val.(sfOutcome)
		rate := out.rate
		if out.base != bc || out.target != tc {
			rate = 1.0 / out.rate
		}
		src := cache.SourceRemote
		if out.fromCache {
			src = cache.SourceCache
		}
		return Result{
			Exchange: Exchange{
				Rate:     rate,
				Provider: ProviderTwelveData,
			},
			Source: src,
		}, true, nil
	}
}

func (r *Resolver) resolveFrankfurter(ctx context.Context, bc, tc string) (Result, bool, error) {
	if res, ok, err := r.lookupFrankfurterLocal(bc, tc); ok || err != nil {
		return res, ok, err
	}

	if errors.Is(ctx.Err(), context.Canceled) {
		return Result{
			Source:      "error",
			ErrorCode:   http.StatusInternalServerError,
			ErrorReason: "request canceled",
		}, true, nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if res, ok := r.lookupFrankfurterStale(bc, tc, ctx.Err()); ok {
			return res, true, nil
		}
		return Result{}, false, ctx.Err()
	}

	ch := r.ffSF.DoChan("usd", func() (any, error) {
		r.mu.Lock()
		now := r.now()
		if len(r.ffRates) > 0 && now.Sub(r.ffFetchedAt) <= r.freshTTL {
			rates := r.ffRates
			r.mu.Unlock()
			return ffOutcome{rates: rates, fromCache: true}, nil
		}
		if now.Before(r.ffRetryAfter) {
			code, reason := r.ffLastErrCode, r.ffLastErrReason
			r.mu.Unlock()
			return nil, &upstreamError{code: code, reason: reason}
		}
		r.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(r.drainCtx, r.upstreamTimeout)
		defer cancel()

		rates, err := r.fetchFrankfurter(fetchCtx)
		if err != nil {
			code, reason := classifyError(err)
			r.mu.Lock()
			now := r.now()
			r.ffRetryAfter = now.Add(FrankfurterRetryCooldown)
			r.ffLastErrCode = code
			r.ffLastErrReason = reason
			if len(r.ffRates) > 0 && now.Sub(r.ffFetchedAt) > r.staleTTL {
				r.ffRates = nil
			}
			r.mu.Unlock()
			return nil, err
		}

		r.mu.Lock()
		r.ffRates = rates
		r.ffFetchedAt = r.now()
		r.ffRetryAfter = time.Time{}
		r.ffLastErrCode = 0
		r.ffLastErrReason = ""
		r.mu.Unlock()
		return ffOutcome{rates: rates, fromCache: false}, nil
	})

	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.Canceled) {
			return Result{
				Source:      "error",
				ErrorCode:   http.StatusInternalServerError,
				ErrorReason: "request canceled",
			}, true, nil
		}
		if res, ok := r.lookupFrankfurterStale(bc, tc, ctx.Err()); ok {
			return res, true, nil
		}
		return Result{}, false, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			if staleRes, ok := r.lookupFrankfurterStale(bc, tc, res.Err); ok {
				return staleRes, true, nil
			}
			return Result{}, false, res.Err
		}

		out := res.Val.(ffOutcome)
		rate, ok := crossRate(out.rates, bc, tc)
		if !ok {
			return Result{}, false, &upstreamError{code: http.StatusBadRequest, reason: "currency not supported"}
		}
		src := cache.SourceRemote
		if out.fromCache {
			src = cache.SourceCache
		}
		return Result{
			Exchange: Exchange{
				Rate:     rate,
				Provider: ProviderFrankfurter,
			},
			Source: src,
		}, true, nil
	}
}

// lookupFrankfurterLocal serves a fresh Frankfurter table or honors the 5m retry cooldown.
// Returns (result, true, nil) when answered, (zero, false, err) when skipped without calling upstream,
// or (zero, false, nil) when a live Frankfurter refresh should be attempted.
func (r *Resolver) lookupFrankfurterLocal(bc, tc string) (Result, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	if len(r.ffRates) > 0 && now.Sub(r.ffFetchedAt) <= r.freshTTL {
		if rate, ok := crossRate(r.ffRates, bc, tc); ok {
			return Result{
				Exchange: Exchange{
					Rate:     rate,
					Provider: ProviderFrankfurter,
				},
				Source: cache.SourceCache,
			}, true, nil
		}
		return Result{}, false, &upstreamError{code: http.StatusBadRequest, reason: "currency not supported"}
	}

	if now.Before(r.ffRetryAfter) {
		if len(r.ffRates) > 0 {
			age := now.Sub(r.ffFetchedAt)
			if age <= r.staleTTL {
				if age < 0 {
					age = 0
				}
				if rate, ok := crossRate(r.ffRates, bc, tc); ok {
					return Result{
						Exchange: Exchange{
							Rate:     rate,
							Provider: ProviderFrankfurter,
						},
						Source:      cache.SourceStale,
						CacheAge:    age,
						ErrorCode:   r.ffLastErrCode,
						ErrorReason: r.ffLastErrReason,
					}, true, nil
				}
				return Result{}, false, &upstreamError{code: http.StatusBadRequest, reason: "currency not supported"}
			}
			r.ffRates = nil
		}
		return Result{}, false, &upstreamError{code: r.ffLastErrCode, reason: r.ffLastErrReason}
	}

	return Result{}, false, nil
}

func (r *Resolver) lookupFrankfurterStale(bc, tc string, err error) (Result, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.ffRates) == 0 {
		return Result{}, false
	}
	age := r.now().Sub(r.ffFetchedAt)
	if age > r.staleTTL {
		r.ffRates = nil
		return Result{}, false
	}
	if age < 0 {
		age = 0
	}
	rate, ok := crossRate(r.ffRates, bc, tc)
	if !ok {
		return Result{}, false
	}
	code, reason := classifyError(err)
	return Result{
		Exchange: Exchange{
			Rate:     rate,
			Provider: ProviderFrankfurter,
		},
		Source:      cache.SourceStale,
		CacheAge:    age,
		ErrorCode:   code,
		ErrorReason: reason,
	}, true
}

func (r *Resolver) canTryTwelveData(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled || now.Before(r.breakerOpenUntil) {
		return false
	}
	r.pruneRateWindowLocked(now)
	return len(r.tdCallTimes) < TwelveDataRateLimit
}

func (r *Resolver) tryAcquireTwelveData(now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.enabled || now.Before(r.breakerOpenUntil) {
		return false
	}
	r.pruneRateWindowLocked(now)
	if len(r.tdCallTimes) >= TwelveDataRateLimit {
		return false
	}
	r.tdCallTimes = append(r.tdCallTimes, now)
	return true
}

func (r *Resolver) pruneRateWindowLocked(now time.Time) {
	cutoff := now.Add(-TwelveDataRateWindow)
	n := 0
	for _, ts := range r.tdCallTimes {
		if ts.After(cutoff) {
			r.tdCallTimes[n] = ts
			n++
		}
	}
	r.tdCallTimes = r.tdCallTimes[:n]
}

func (r *Resolver) openBreaker(now time.Time, dailyLimit bool) {
	until := now.Add(BreakerTransientCooldown)
	if dailyLimit {
		until = nextUTCMidnight(now)
	}
	r.mu.Lock()
	if until.After(r.breakerOpenUntil) {
		r.breakerOpenUntil = until
	}
	r.mu.Unlock()
}

func (r *Resolver) fetchTwelveData(ctx context.Context, bc, tc string) (float64, error) {
	symbol := bc + "/" + tc
	endpoint := fmt.Sprintf("%s/exchange_rate?symbol=%s&apikey=%s",
		r.baseURL, url.QueryEscape(symbol), url.QueryEscape(r.apiKey))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream request"}
	}

	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, r.failTransport(ctx, ProviderTwelveData, err, time.Since(start))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		r.recordUpstream(ctx, ProviderTwelveData, statusOutcome(resp.StatusCode), time.Since(start))
		return 0, &upstreamError{
			code:        resp.StatusCode,
			reason:      fmt.Sprintf("upstream %d", resp.StatusCode),
			negative:    isNegativeCode(resp.StatusCode),
			tripBreaker: shouldTripBreaker(resp.StatusCode),
			dailyLimit:  resp.StatusCode == http.StatusTooManyRequests && isDailyRateLimit(string(errBody)),
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	dur := time.Since(start)
	if err != nil {
		return 0, r.failTransport(ctx, ProviderTwelveData, err, dur)
	}

	var payload twelveDataResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		r.recordUpstream(ctx, ProviderTwelveData, "server_error", dur)
		return 0, &upstreamError{
			code:        http.StatusInternalServerError,
			reason:      "invalid upstream response",
			tripBreaker: true,
		}
	}

	if strings.EqualFold(payload.Status, "error") {
		code := payload.Code
		if code == 0 {
			code = http.StatusBadGateway
		}
		r.recordUpstream(ctx, ProviderTwelveData, statusOutcome(code), dur)
		return 0, &upstreamError{
			code:        code,
			reason:      fmt.Sprintf("upstream %d", code),
			negative:    isNegativeCode(code),
			tripBreaker: shouldTripBreaker(code),
			dailyLimit:  code == http.StatusTooManyRequests && (isDailyRateLimit(payload.Message) || isDailyRateLimit(string(body))),
		}
	}

	if payload.Rate <= 0 || math.IsNaN(payload.Rate) || math.IsInf(payload.Rate, 0) {
		r.recordUpstream(ctx, ProviderTwelveData, "client_error", dur)
		return 0, &upstreamError{
			code:     http.StatusBadRequest,
			reason:   "invalid exchange rate",
			negative: true,
		}
	}

	r.recordUpstream(ctx, ProviderTwelveData, "ok", dur)
	return payload.Rate, nil
}

func (r *Resolver) fetchFrankfurter(ctx context.Context) (map[string]float64, error) {
	endpoint := r.ffBaseURL + "/v2/rates?base=usd"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream request"}
	}

	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, r.failTransport(ctx, ProviderFrankfurter, err, time.Since(start))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		r.recordUpstream(ctx, ProviderFrankfurter, statusOutcome(resp.StatusCode), time.Since(start))
		return nil, &upstreamError{
			code:   resp.StatusCode,
			reason: fmt.Sprintf("upstream %d", resp.StatusCode),
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	dur := time.Since(start)
	if err != nil {
		return nil, r.failTransport(ctx, ProviderFrankfurter, err, dur)
	}

	var items []frankfurterRate
	if err := json.Unmarshal(body, &items); err != nil {
		r.recordUpstream(ctx, ProviderFrankfurter, "server_error", dur)
		return nil, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream response"}
	}

	rates := make(map[string]float64, len(items)+1)
	rates["USD"] = 1.0
	for _, item := range items {
		quote := strings.ToUpper(strings.TrimSpace(item.Quote))
		if quote == "" || item.Rate <= 0 || math.IsNaN(item.Rate) || math.IsInf(item.Rate, 0) {
			continue
		}
		rates[quote] = item.Rate
	}
	if len(rates) <= 1 {
		r.recordUpstream(ctx, ProviderFrankfurter, "server_error", dur)
		return nil, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream response"}
	}

	r.recordUpstream(ctx, ProviderFrankfurter, "ok", dur)
	return rates, nil
}

func (r *Resolver) failTransport(ctx context.Context, provider string, err error, dur time.Duration) error {
	outcome := "network_error"
	reason := "upstream network error"
	if isTimeout(err) {
		outcome = "timeout"
		reason = "upstream timeout"
	}
	r.recordUpstream(ctx, provider, outcome, dur)
	return &upstreamError{
		code:        http.StatusInternalServerError,
		reason:      reason,
		tripBreaker: provider == ProviderTwelveData,
	}
}

func (r *Resolver) recordUpstream(ctx context.Context, provider, outcome string, dur time.Duration) {
	if r.metrics != nil {
		r.metrics.RecordUpstreamCall(ctx, provider, outcome, dur)
	}
}

func (r *Resolver) putEntry(key string, ent cacheEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if old, ok := r.lru.Peek(key); ok {
		if old.negative {
			r.negativeCount--
		} else {
			r.positiveCount--
		}
	}
	if ent.negative {
		r.negativeCount++
	} else {
		r.positiveCount++
	}
	r.lru.Add(key, ent)
}

func (r *Resolver) lookupFresh(directKey, inverseKey string) (Result, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	for _, item := range []struct {
		key     string
		inverse bool
	}{
		{key: directKey, inverse: false},
		{key: inverseKey, inverse: true},
	} {
		ent, ok := r.lru.Get(item.key)
		if !ok {
			continue
		}
		age := now.Sub(ent.fetchedAt)
		if ent.negative {
			if age <= r.negativeTTL {
				return Result{
					Source:      "error",
					ErrorCode:   ent.errCode,
					ErrorReason: ent.errReason,
				}, true
			}
			r.lru.Remove(item.key)
			continue
		}
		if age <= r.freshTTL {
			rate := ent.rate
			if item.inverse {
				rate = 1.0 / ent.rate
			}
			return Result{
				Exchange: Exchange{
					Rate:     rate,
					Provider: ProviderTwelveData,
				},
				Source: cache.SourceCache,
			}, true
		}
	}
	return Result{}, false
}

func (r *Resolver) errorOrStale(directKey, inverseKey string, err error) Result {
	code, reason := classifyError(err)
	if rate, age, ok := r.lookupStale(directKey, inverseKey); ok {
		return Result{
			Exchange: Exchange{
				Rate:     rate,
				Provider: ProviderTwelveData,
			},
			Source:      cache.SourceStale,
			CacheAge:    age,
			ErrorCode:   code,
			ErrorReason: reason,
		}
	}
	return Result{
		Source:      "error",
		ErrorCode:   code,
		ErrorReason: reason,
	}
}

func (r *Resolver) lookupStale(directKey, inverseKey string) (float64, time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	for _, item := range []struct {
		key     string
		inverse bool
	}{
		{key: directKey, inverse: false},
		{key: inverseKey, inverse: true},
	} {
		ent, ok := r.lru.Get(item.key)
		if !ok || ent.negative {
			continue
		}
		age := now.Sub(ent.fetchedAt)
		if age <= r.staleTTL {
			if age < 0 {
				age = 0
			}
			rate := ent.rate
			if item.inverse {
				rate = 1.0 / ent.rate
			}
			return rate, age, true
		}
		r.lru.Remove(item.key)
	}
	return 0, 0, false
}

func crossRate(rates map[string]float64, bc, tc string) (float64, bool) {
	b, okB := rates[bc]
	t, okT := rates[tc]
	if !okB || !okT || b <= 0 || t <= 0 {
		return 0, false
	}
	return t / b, true
}

func canonicalKey(bc, tc string) string {
	if bc <= tc {
		return bc + "/" + tc
	}
	return tc + "/" + bc
}

func isNegativeCode(code int) bool {
	return code == http.StatusBadRequest || code == http.StatusNotFound
}

func shouldTripBreaker(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

func isDailyRateLimit(text string) bool {
	lower := strings.ToLower(text)
	return strings.Contains(lower, "daily") || strings.Contains(lower, "day")
}

func nextUTCMidnight(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
}

func classifyError(err error) (int, string) {
	var ue *upstreamError
	if errors.As(err, &ue) {
		return ue.code, ue.reason
	}
	if isTimeout(err) {
		return http.StatusInternalServerError, "upstream timeout"
	}
	return http.StatusInternalServerError, "upstream error"
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func statusOutcome(code int) string {
	switch {
	case code == http.StatusUnauthorized || code == http.StatusForbidden:
		return "auth_error"
	case code == http.StatusTooManyRequests:
		return "rate_limited"
	case code >= 400 && code < 500:
		return "client_error"
	default:
		return "server_error"
	}
}
