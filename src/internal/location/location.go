package location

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
	"strconv"
	"strings"
	"time"

	"github.com/yet-an-other/wf-proxy/internal/cache"
)

const (
	ProviderName    = "Geoapify"
	DefaultBaseURL  = "https://api.geoapify.com"
	FreshTTL        = 7 * 24 * time.Hour
	StaleTTL        = 30 * 24 * time.Hour
	MaxEntries      = 50_000
	UpstreamTimeout = 5 * time.Second
	maxBodyBytes    = 2 << 20
)

// Location holds the resolved Location Display Name and structured components.
type Location struct {
	DisplayName  *string
	LocalityName string
	CountryName  string
	CountryCode  string
}

// Result describes a Location resolution outcome.
type Result struct {
	Location    Location
	Source      string // "cache", "remote", "stale", "error"
	CacheAge    time.Duration
	ErrorCode   int
	ErrorReason string
}

// UpstreamMetrics records outbound Geoapify call counts and latency.
type UpstreamMetrics interface {
	RecordUpstreamCall(ctx context.Context, provider, outcome string, duration time.Duration)
}

// Config configures a Geoapify location Resolver.
type Config struct {
	APIKey          string
	Enabled         bool
	BaseURL         string
	Client          *http.Client
	DrainCtx        context.Context
	Now             func() time.Time
	Metrics         UpstreamMetrics
	MaxEntries      int
	FreshTTL        time.Duration
	StaleTTL        time.Duration
	UpstreamTimeout time.Duration
}

// Resolver resolves coordinates to Locations via Geoapify with bounded LRU caching.
type Resolver struct {
	apiKey  string
	enabled bool
	baseURL string
	client  *http.Client
	metrics UpstreamMetrics
	cache   *cache.Cache[Location]
}

type upstreamError struct {
	code   int
	reason string
}

func (e *upstreamError) Error() string { return e.reason }

type geoapifyResponse struct {
	Features []struct {
		Properties geoapifyProperties `json:"properties"`
	} `json:"features"`
}

type geoapifyProperties struct {
	City         string `json:"city"`
	Town         string `json:"town"`
	Village      string `json:"village"`
	Hamlet       string `json:"hamlet"`
	Municipality string `json:"municipality"`
	Suburb       string `json:"suburb"`
	County       string `json:"county"`
	State        string `json:"state"`
	Country      string `json:"country"`
	CountryCode  string `json:"country_code"`
}

// New constructs a Geoapify Resolver.
func New(cfg Config) *Resolver {
	baseURL := strings.TrimRight(cfg.BaseURL, "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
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
	timeout := cfg.UpstreamTimeout
	if timeout <= 0 {
		timeout = UpstreamTimeout
	}

	return &Resolver{
		apiKey:  cfg.APIKey,
		enabled: cfg.Enabled && cfg.APIKey != "" && cfg.APIKey != "none",
		baseURL: baseURL,
		client:  client,
		metrics: cfg.Metrics,
		cache: cache.New[Location](cache.Config{
			MaxEntries:      maxEntries,
			FreshTTL:        freshTTL,
			StaleTTL:        staleTTL,
			UpstreamTimeout: timeout,
			DrainCtx:        cfg.DrainCtx,
			Now:             cfg.Now,
		}),
	}
}

// Len returns the current number of cached location entries.
func (r *Resolver) Len() int64 {
	return r.cache.Len()
}

// Resolve reverse-geocodes (lat, lon) using 0.001° rounding and bounded LRU + stale-if-error caching.
func (r *Resolver) Resolve(ctx context.Context, lat, lon float64) Result {
	if !r.enabled {
		return Result{
			Source:      "error",
			ErrorCode:   http.StatusInternalServerError,
			ErrorReason: "location provider disabled",
		}
	}

	latStr := formatCoord(lat)
	lonStr := formatCoord(lon)
	key := latStr + "," + lonStr

	res, err := r.cache.GetOrFetch(ctx, key, func(fetchCtx context.Context) (Location, error) {
		return r.fetch(fetchCtx, latStr, lonStr)
	})
	if err != nil {
		code, reason := classifyError(err)
		return Result{
			Source:      "error",
			ErrorCode:   code,
			ErrorReason: reason,
		}
	}
	if res.Source == cache.SourceStale {
		code, reason := classifyError(res.StaleErr)
		return Result{
			Location:    res.Value,
			Source:      cache.SourceStale,
			CacheAge:    res.CacheAge,
			ErrorCode:   code,
			ErrorReason: reason,
		}
	}
	return Result{
		Location: res.Value,
		Source:   res.Source,
	}
}

func (r *Resolver) fetch(ctx context.Context, latStr, lonStr string) (Location, error) {
	endpoint := fmt.Sprintf("%s/v1/geocode/reverse?lon=%s&lat=%s&apiKey=%s",
		r.baseURL, lonStr, latStr, url.QueryEscape(r.apiKey))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Location{}, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream request"}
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
		return Location{}, &upstreamError{
			code:   resp.StatusCode,
			reason: fmt.Sprintf("upstream %d", resp.StatusCode),
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	dur := time.Since(start)
	if err != nil {
		return r.failTransport(ctx, err, dur)
	}

	var payload geoapifyResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		r.recordUpstream(ctx, "server_error", dur)
		return Location{}, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream response"}
	}

	r.recordUpstream(ctx, "ok", dur)
	return parseGeoapify(payload), nil
}

func (r *Resolver) failTransport(ctx context.Context, err error, dur time.Duration) (Location, error) {
	outcome := "network_error"
	reason := "upstream network error"
	if isTimeout(err) {
		outcome = "timeout"
		reason = "upstream timeout"
	}
	r.recordUpstream(ctx, outcome, dur)
	return Location{}, &upstreamError{code: http.StatusInternalServerError, reason: reason}
}

func (r *Resolver) recordUpstream(ctx context.Context, outcome string, dur time.Duration) {
	if r.metrics != nil {
		r.metrics.RecordUpstreamCall(ctx, ProviderName, outcome, dur)
	}
}

func parseGeoapify(resp geoapifyResponse) Location {
	if len(resp.Features) == 0 {
		return Location{}
	}
	p := resp.Features[0].Properties
	locality := firstNonEmpty(
		p.City,
		p.Town,
		p.Village,
		p.Hamlet,
		p.Municipality,
		p.Suburb,
		p.County,
		p.State,
	)
	country := strings.TrimSpace(p.Country)
	countryCode := Alpha2ToAlpha3(p.CountryCode)

	var displayName *string
	switch {
	case locality != "" && country != "":
		s := locality + ", " + country
		displayName = &s
	case country != "":
		s := country
		displayName = &s
	case locality != "":
		s := locality
		displayName = &s
	}

	return Location{
		DisplayName:  displayName,
		LocalityName: locality,
		CountryName:  country,
		CountryCode:  countryCode,
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func formatCoord(v float64) string {
	r := math.Round(v*1000) / 1000
	if r == 0 {
		r = 0
	}
	return strconv.FormatFloat(r, 'f', 3, 64)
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
