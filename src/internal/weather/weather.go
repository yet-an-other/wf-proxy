package weather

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
	"sync"
	"time"

	"github.com/ringsaturn/tzf/v2"
	"github.com/yet-an-other/wf-proxy/internal/cache"
)

const (
	ProviderOpenWeather           = "OpenWeather"
	ProviderAppleDarkSky          = "AppleDarkSky"
	DefaultOpenWeatherBaseURL     = "https://api.openweathermap.org"
	DefaultAppleWeatherKitBaseURL = "https://weatherkit.apple.com"
	FreshTTL                      = 15 * time.Minute
	StaleTTL                      = 60 * time.Minute
	MaxEntries                    = 20_000
	UpstreamTimeout               = 5 * time.Second
	maxBodyBytes                  = 2 << 20
)

var embeddedTZFinder = sync.OnceValues(func() (tzf.F, error) {
	return tzf.NewEmbeddedFinder()
})

// Weather holds normalized weather data across providers.
// Pointer fields distinguish explicit null in WatchUsageEvent from numeric zero.
type Weather struct {
	Provider          string
	Icon              *string
	PrecipProbability *float64
	Temperature       float64
	TemperatureHigh   *float64
	TemperatureLow    *float64
	WindSpeed         float64
	Humidity          float64
	Pressure          float64
}

// Result describes a Weather resolution outcome.
type Result struct {
	Weather     Weather
	Source      string // "cache", "remote", "stale", "error"
	CacheAge    time.Duration
	ErrorCode   int
	ErrorReason string
}

// UpstreamMetrics records outbound weather provider call counts and latency.
type UpstreamMetrics interface {
	RecordUpstreamCall(ctx context.Context, provider, outcome string, duration time.Duration)
}

// Config configures a weather Resolver.
type Config struct {
	OpenWeatherAPIKey      string
	OpenWeatherEnabled     bool
	OpenWeatherBaseURL     string
	AppleWeatherKitToken   string
	AppleWeatherKitEnabled bool
	AppleWeatherKitBaseURL string
	Client                 *http.Client
	DrainCtx               context.Context
	Now                    func() time.Time
	Metrics                UpstreamMetrics
	MaxEntries             int
	FreshTTL               time.Duration
	StaleTTL               time.Duration
	UpstreamTimeout        time.Duration
	TimezoneLookup         func(lon, lat float64) string
}

// Resolver resolves weather for coordinates using a shared spatial cache.
type Resolver struct {
	openWeatherAPIKey  string
	openWeatherEnabled bool
	openWeatherBaseURL string
	appleToken         string
	appleEnabled       bool
	appleBaseURL       string
	client             *http.Client
	now                func() time.Time
	metrics            UpstreamMetrics
	tzLookup           func(lon, lat float64) string
	cache              *cache.Cache[Weather]
}

type upstreamError struct {
	code   int
	reason string
}

func (e *upstreamError) Error() string { return e.reason }

type openWeatherResponse struct {
	Weather []struct {
		Icon string `json:"icon"`
	} `json:"weather"`
	Main struct {
		Temp     float64 `json:"temp"`
		Humidity float64 `json:"humidity"`
		Pressure float64 `json:"pressure"`
	} `json:"main"`
	Wind struct {
		Speed float64 `json:"speed"`
	} `json:"wind"`
}

// New constructs a weather Resolver with a shared 0.05° spatial cache.
func New(cfg Config) *Resolver {
	owBase := strings.TrimRight(cfg.OpenWeatherBaseURL, "/")
	if owBase == "" {
		owBase = DefaultOpenWeatherBaseURL
	}
	appleBase := strings.TrimRight(cfg.AppleWeatherKitBaseURL, "/")
	if appleBase == "" {
		appleBase = DefaultAppleWeatherKitBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = http.DefaultClient
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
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
	tzLookup := cfg.TimezoneLookup
	if tzLookup == nil {
		tzLookup = defaultTimezoneLookup
	}

	return &Resolver{
		openWeatherAPIKey:  cfg.OpenWeatherAPIKey,
		openWeatherEnabled: cfg.OpenWeatherEnabled && cfg.OpenWeatherAPIKey != "" && cfg.OpenWeatherAPIKey != "none",
		openWeatherBaseURL: owBase,
		appleToken:         cfg.AppleWeatherKitToken,
		appleEnabled:       cfg.AppleWeatherKitEnabled && cfg.AppleWeatherKitToken != "" && cfg.AppleWeatherKitToken != "none",
		appleBaseURL:       appleBase,
		client:             client,
		now:                nowFn,
		metrics:            cfg.Metrics,
		tzLookup:           tzLookup,
		cache: cache.New[Weather](cache.Config{
			MaxEntries:      maxEntries,
			FreshTTL:        freshTTL,
			StaleTTL:        staleTTL,
			UpstreamTimeout: timeout,
			DrainCtx:        cfg.DrainCtx,
			Now:             nowFn,
		}),
	}
}

// Len returns the current number of cached weather entries.
func (r *Resolver) Len() int64 {
	return r.cache.Len()
}

// Resolve fetches weather for (provider, lat, lon) using raw-coord IANA timezone
// and 0.05° rounded spatial caching.
func (r *Resolver) Resolve(ctx context.Context, provider string, lat, lon float64) Result {
	switch strings.ToLower(provider) {
	case "openweather":
		if !r.openWeatherEnabled {
			return Result{
				Source:      "error",
				ErrorCode:   http.StatusInternalServerError,
				ErrorReason: "weather provider disabled",
			}
		}
		return r.resolveOpenWeather(ctx, lat, lon)
	case "appledarksky", "darksky":
		if !r.appleEnabled {
			return Result{
				Source:      "error",
				ErrorCode:   http.StatusInternalServerError,
				ErrorReason: "weather provider disabled",
			}
		}
		return r.resolveAppleWeatherKit(ctx, lat, lon)
	default:
		return Result{
			Source:      "error",
			ErrorCode:   http.StatusBadRequest,
			ErrorReason: fmt.Sprintf("Unknown weather provider %q", provider),
		}
	}
}

func (r *Resolver) resolveOpenWeather(ctx context.Context, lat, lon float64) Result {
	tz, _ := r.lookupTimezone(lon, lat)
	latStr := formatCoord(lat)
	lonStr := formatCoord(lon)
	key := ProviderOpenWeather + "|" + latStr + "," + lonStr + "|" + tz

	res, err := r.cache.GetOrFetch(ctx, key, func(fetchCtx context.Context) (Weather, error) {
		return r.fetchOpenWeather(fetchCtx, latStr, lonStr)
	})
	return toWeatherResult(res, err)
}

func toWeatherResult(res cache.Result[Weather], err error) Result {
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
			Weather:     res.Value,
			Source:      cache.SourceStale,
			CacheAge:    res.CacheAge,
			ErrorCode:   code,
			ErrorReason: reason,
		}
	}
	return Result{
		Weather: res.Value,
		Source:  res.Source,
	}
}

func (r *Resolver) fetchOpenWeather(ctx context.Context, latStr, lonStr string) (Weather, error) {
	endpoint := fmt.Sprintf("%s/data/2.5/weather?lat=%s&lon=%s&units=metric&appid=%s",
		r.openWeatherBaseURL, latStr, lonStr, url.QueryEscape(r.openWeatherAPIKey))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Weather{}, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream request"}
	}

	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		return r.failTransport(ctx, ProviderOpenWeather, err, time.Since(start))
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		r.recordUpstream(ctx, ProviderOpenWeather, statusOutcome(resp.StatusCode), time.Since(start))
		return Weather{}, &upstreamError{
			code:   resp.StatusCode,
			reason: fmt.Sprintf("upstream %d", resp.StatusCode),
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	dur := time.Since(start)
	if err != nil {
		return r.failTransport(ctx, ProviderOpenWeather, err, dur)
	}

	var payload openWeatherResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		r.recordUpstream(ctx, ProviderOpenWeather, "server_error", dur)
		return Weather{}, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream response"}
	}

	r.recordUpstream(ctx, ProviderOpenWeather, "ok", dur)
	return parseOpenWeather(payload), nil
}

func (r *Resolver) failTransport(ctx context.Context, provider string, err error, dur time.Duration) (Weather, error) {
	outcome := "network_error"
	reason := "upstream network error"
	if isTimeout(err) {
		outcome = "timeout"
		reason = "upstream timeout"
	}
	r.recordUpstream(ctx, provider, outcome, dur)
	return Weather{}, &upstreamError{code: http.StatusInternalServerError, reason: reason}
}

func (r *Resolver) recordUpstream(ctx context.Context, provider, outcome string, dur time.Duration) {
	if r.metrics != nil {
		r.metrics.RecordUpstreamCall(ctx, provider, outcome, dur)
	}
}

func (r *Resolver) lookupTimezone(lon, lat float64) (string, bool) {
	tz := strings.TrimSpace(r.tzLookup(lon, lat))
	if tz == "" {
		return "UTC", false
	}
	return tz, true
}

func defaultTimezoneLookup(lon, lat float64) string {
	finder, err := embeddedTZFinder()
	if err != nil {
		return ""
	}
	// tzf.F.GetTimezoneName takes longitude first, latitude second.
	return finder.GetTimezoneName(lon, lat)
}

func parseOpenWeather(resp openWeatherResponse) Weather {
	rawIcon := ""
	if len(resp.Weather) > 0 {
		rawIcon = resp.Weather[0].Icon
	}
	icon := MapOpenWeatherIcon(rawIcon)
	return Weather{
		Provider:          ProviderOpenWeather,
		Icon:              &icon,
		PrecipProbability: nil,
		Temperature:       resp.Main.Temp,
		TemperatureHigh:   nil,
		TemperatureLow:    nil,
		WindSpeed:         resp.Wind.Speed,
		Humidity:          resp.Main.Humidity / 100.0,
		Pressure:          resp.Main.Pressure,
	}
}

// MapOpenWeatherIcon maps OpenWeatherMap icon codes to the watchface icon vocabulary.
func MapOpenWeatherIcon(code string) string {
	switch code {
	case "01d":
		return "clear-day"
	case "01n":
		return "clear-night"
	case "02d", "04d":
		return "partly-cloudy-day"
	case "02n", "04n":
		return "partly-cloudy-night"
	case "03d", "03n":
		return "cloudy"
	case "09d", "09n", "10d", "10n", "11d", "11n":
		return "rain"
	case "13d", "13n":
		return "snow"
	case "50d", "50n":
		return "fog"
	default:
		return "clear-day"
	}
}

func formatCoord(v float64) string {
	r := math.Round(v*20) / 20
	if r == 0 {
		r = 0
	}
	return strconv.FormatFloat(r, 'f', 2, 64)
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
