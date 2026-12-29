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
	ProviderTwelveData       = "TwelveData"
	DefaultTwelveDataBaseURL = "https://api.twelvedata.com"
	FreshTTL                 = 60 * time.Minute
	StaleTTL                 = 24 * time.Hour
	NegativeTTL              = 60 * time.Minute
	MaxEntries               = 1_000
	UpstreamTimeout          = 5 * time.Second
	maxBodyBytes             = 2 << 20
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
	TwelveDataAPIKey  string
	TwelveDataEnabled bool
	TwelveDataBaseURL string
	Client            *http.Client
	DrainCtx          context.Context
	Now               func() time.Time
	Metrics           UpstreamMetrics
	MaxEntries        int
	FreshTTL          time.Duration
	StaleTTL          time.Duration
	NegativeTTL       time.Duration
	UpstreamTimeout   time.Duration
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

type upstreamError struct {
	code     int
	reason   string
	negative bool
}

func (e *upstreamError) Error() string { return e.reason }

type twelveDataResponse struct {
	Status  string  `json:"status"`
	Code    int     `json:"code"`
	Message string  `json:"message"`
	Rate    float64 `json:"rate"`
}

// Resolver resolves currency pairs via TwelveData with direct/inverse caching,
// negative caching, and detached singleflight coalescing.
type Resolver struct {
	apiKey          string
	enabled         bool
	baseURL         string
	client          *http.Client
	drainCtx        context.Context
	now             func() time.Time
	metrics         UpstreamMetrics
	freshTTL        time.Duration
	staleTTL        time.Duration
	negativeTTL     time.Duration
	upstreamTimeout time.Duration

	mu            sync.Mutex
	lru           *simplelru.LRU[string, cacheEntry]
	positiveCount int64
	negativeCount int64
	sf            singleflight.Group
}

// New constructs a currency exchange Resolver.
func New(cfg Config) *Resolver {
	baseURL := strings.TrimRight(cfg.TwelveDataBaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultTwelveDataBaseURL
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

// Resolve looks up or fetches the exchange rate for base -> target.
func (r *Resolver) Resolve(ctx context.Context, base, target string) Result {
	bc := strings.ToUpper(strings.TrimSpace(base))
	tc := strings.ToUpper(strings.TrimSpace(target))
	directKey := bc + "/" + tc
	inverseKey := tc + "/" + bc

	if res, ok := r.lookupFresh(directKey, inverseKey); ok {
		return res
	}
	if !r.enabled {
		return Result{
			Source:      "error",
			ErrorCode:   http.StatusInternalServerError,
			ErrorReason: "exchange provider disabled",
		}
	}
	if err := ctx.Err(); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return r.errorOrStale(directKey, inverseKey, err)
		}
		return Result{
			Source:      "error",
			ErrorCode:   http.StatusInternalServerError,
			ErrorReason: "request canceled",
		}
	}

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

		fetchCtx, cancel := context.WithTimeout(r.drainCtx, r.upstreamTimeout)
		defer cancel()

		rate, err := r.fetchTwelveData(fetchCtx, bc, tc)
		if err != nil {
			var ue *upstreamError
			if errors.As(err, &ue) && ue.negative {
				r.putEntry(directKey, cacheEntry{
					fetchedAt: r.now(),
					negative:  true,
					errCode:   ue.code,
					errReason: ue.reason,
				})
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
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return r.errorOrStale(directKey, inverseKey, ctx.Err())
		}
		return Result{
			Source:      "error",
			ErrorCode:   http.StatusInternalServerError,
			ErrorReason: "request canceled",
		}
	case res := <-ch:
		if res.Err != nil {
			var ue *upstreamError
			if errors.As(res.Err, &ue) && ue.negative {
				return Result{
					Source:      "error",
					ErrorCode:   ue.code,
					ErrorReason: ue.reason,
				}
			}
			return r.errorOrStale(directKey, inverseKey, res.Err)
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
		}
	}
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
		return r.failTransport(ctx, err, time.Since(start))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		r.recordUpstream(ctx, statusOutcome(resp.StatusCode), time.Since(start))
		return 0, &upstreamError{
			code:     resp.StatusCode,
			reason:   fmt.Sprintf("upstream %d", resp.StatusCode),
			negative: isNegativeCode(resp.StatusCode),
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	dur := time.Since(start)
	if err != nil {
		return r.failTransport(ctx, err, dur)
	}

	var payload twelveDataResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		r.recordUpstream(ctx, "server_error", dur)
		return 0, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream response"}
	}

	if strings.EqualFold(payload.Status, "error") {
		code := payload.Code
		if code == 0 {
			code = http.StatusBadGateway
		}
		r.recordUpstream(ctx, statusOutcome(code), dur)
		return 0, &upstreamError{
			code:     code,
			reason:   fmt.Sprintf("upstream %d", code),
			negative: isNegativeCode(code),
		}
	}

	if payload.Rate <= 0 || math.IsNaN(payload.Rate) || math.IsInf(payload.Rate, 0) {
		r.recordUpstream(ctx, "client_error", dur)
		return 0, &upstreamError{
			code:     http.StatusBadRequest,
			reason:   "invalid exchange rate",
			negative: true,
		}
	}

	r.recordUpstream(ctx, "ok", dur)
	return payload.Rate, nil
}

func (r *Resolver) failTransport(ctx context.Context, err error, dur time.Duration) (float64, error) {
	outcome := "network_error"
	reason := "upstream network error"
	if isTimeout(err) {
		outcome = "timeout"
		reason = "upstream timeout"
	}
	r.recordUpstream(ctx, outcome, dur)
	return 0, &upstreamError{code: http.StatusInternalServerError, reason: reason}
}

func (r *Resolver) recordUpstream(ctx context.Context, outcome string, dur time.Duration) {
	if r.metrics != nil {
		r.metrics.RecordUpstreamCall(ctx, ProviderTwelveData, outcome, dur)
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

func canonicalKey(bc, tc string) string {
	if bc <= tc {
		return bc + "/" + tc
	}
	return tc + "/" + bc
}

func isNegativeCode(code int) bool {
	return code == http.StatusBadRequest || code == http.StatusNotFound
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
