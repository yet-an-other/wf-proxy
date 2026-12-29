package weather

import (
	"context"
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

func TestMapOpenWeatherIconAll18AndFallback(t *testing.T) {
	cases := map[string]string{
		"01d":     "clear-day",
		"01n":     "clear-night",
		"02d":     "partly-cloudy-day",
		"04d":     "partly-cloudy-day",
		"02n":     "partly-cloudy-night",
		"04n":     "partly-cloudy-night",
		"03d":     "cloudy",
		"03n":     "cloudy",
		"09d":     "rain",
		"09n":     "rain",
		"10d":     "rain",
		"10n":     "rain",
		"11d":     "rain",
		"11n":     "rain",
		"13d":     "snow",
		"13n":     "snow",
		"50d":     "fog",
		"50n":     "fog",
		"":        "clear-day",
		"99x":     "clear-day",
		"unknown": "clear-day",
	}
	for code, want := range cases {
		if got := MapOpenWeatherIcon(code); got != want {
			t.Errorf("MapOpenWeatherIcon(%q) = %q, want %q", code, got, want)
		}
	}
}

func TestFormatCoordRounding005(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{
		{48.2082, "48.20"},
		{48.226, "48.25"},
		{16.3738, "16.35"},
		{16.376, "16.40"},
		{-0.01, "0.00"},
		{-0.026, "-0.05"},
	}
	for _, tc := range tests {
		if got := formatCoord(tc.in); got != tc.want {
			t.Errorf("formatCoord(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOpenWeatherResolveRoundingFieldsCacheAndStale(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	var failStatus atomic.Int32
	var lastQuery atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastQuery.Store(r.URL.RawQuery)
		if code := failStatus.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"weather": [{"icon": "04n"}],
			"main": {"temp": 18.5, "humidity": 76, "pressure": 1015.2},
			"wind": {"speed": 4.3}
		}`))
	}))
	defer srv.Close()

	metrics := &fakeMetrics{}
	res := New(Config{
		OpenWeatherAPIKey:  "ow-test-key",
		OpenWeatherEnabled: true,
		OpenWeatherBaseURL: srv.URL,
		Client:             srv.Client(),
		Now:                func() time.Time { return now },
		Metrics:            metrics,
	})

	// 1. Fresh remote call with 0.05° rounding and humidity/100 conversion.
	r1 := res.Resolve(context.Background(), ProviderOpenWeather, 48.2082, 16.3738)
	if r1.Source != "remote" {
		t.Fatalf("r1.Source = %q, want remote", r1.Source)
	}
	if gotQ, _ := lastQuery.Load().(string); gotQ != "lat=48.20&lon=16.35&units=metric&appid=ow-test-key" {
		t.Errorf("upstream query = %q, want rounded 0.05° query", gotQ)
	}
	w1 := r1.Weather
	if w1.Provider != ProviderOpenWeather || w1.Icon == nil || *w1.Icon != "partly-cloudy-night" {
		t.Errorf("unexpected provider/icon: %+v", w1)
	}
	if w1.Temperature != 18.5 || math.Abs(w1.Humidity-0.76) > 1e-9 || w1.Pressure != 1015.2 || w1.WindSpeed != 4.3 {
		t.Errorf("unexpected numeric fields: %+v", w1)
	}
	if w1.PrecipProbability != nil || w1.TemperatureHigh != nil || w1.TemperatureLow != nil {
		t.Errorf("expected nil precip/high/low for OpenWeather, got %+v", w1)
	}

	// 2. Nearby point within same 0.05° cell and same timezone hits cache.
	now = now.Add(14 * time.Minute)
	r2 := res.Resolve(context.Background(), ProviderOpenWeather, 48.221, 16.361)
	if r2.Source != "cache" {
		t.Fatalf("r2.Source = %q, want cache", r2.Source)
	}
	if calls.Load() != 1 {
		t.Errorf("calls = %d, want 1", calls.Load())
	}

	// 3. Advance past 15m fresh TTL (16m) and fail upstream with 503 -> stale-if-error.
	now = now.Add(2 * time.Minute) // total age 16m
	failStatus.Store(http.StatusServiceUnavailable)
	r3 := res.Resolve(context.Background(), ProviderOpenWeather, 48.2082, 16.3738)
	if r3.Source != "stale" || r3.ErrorCode != http.StatusServiceUnavailable || r3.ErrorReason != "upstream 503" {
		t.Fatalf("r3 = %+v, want stale with 503", r3)
	}
	if r3.CacheAge != 16*time.Minute {
		t.Errorf("r3.CacheAge = %v, want 16m", r3.CacheAge)
	}

	// 4. Advance past 60m stale TTL (61m total age) -> error, entry evicted.
	now = now.Add(45 * time.Minute) // total age 61m
	r4 := res.Resolve(context.Background(), ProviderOpenWeather, 48.2082, 16.3738)
	if r4.Source != "error" || r4.ErrorCode != http.StatusServiceUnavailable {
		t.Fatalf("r4 = %+v, want error 503", r4)
	}
	if res.Len() != 0 {
		t.Errorf("cache Len = %d, want 0 after stale expiry", res.Len())
	}

	// Verify recorded upstream metrics.
	if len(metrics.calls) != 3 ||
		metrics.calls[0] != (recordedCall{ProviderOpenWeather, "ok"}) ||
		metrics.calls[1] != (recordedCall{ProviderOpenWeather, "server_error"}) ||
		metrics.calls[2] != (recordedCall{ProviderOpenWeather, "server_error"}) {
		t.Errorf("unexpected metrics calls: %+v", metrics.calls)
	}
}

func TestRawCoordTimezoneBorderSplitsCacheKey(t *testing.T) {
	// Along the Spain/Portugal border near Badajoz/Elvas (~-7.04°), both points round to
	// (38.90, -7.05) at 0.05°, while raw coordinates lie in Europe/Madrid vs Europe/Lisbon.
	latA, lonA := 38.88, -7.03 // Spain -> Europe/Madrid
	latB, lonB := 38.88, -7.07 // Portugal -> Europe/Lisbon

	if formatCoord(latA) != formatCoord(latB) || formatCoord(lonA) != formatCoord(lonB) {
		t.Fatalf("test setup: points must round to same 0.05° cell, got (%s,%s) vs (%s,%s)",
			formatCoord(latA), formatCoord(lonA), formatCoord(latB), formatCoord(lonB))
	}
	tzA := defaultTimezoneLookup(lonA, latA)
	tzB := defaultTimezoneLookup(lonB, latB)
	if tzA == "" || tzB == "" || tzA == tzB {
		t.Fatalf("expected distinct IANA timezones across border, got %q vs %q", tzA, tzB)
	}

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"weather":[{"icon":"01d"}],"main":{"temp":25,"humidity":40,"pressure":1012},"wind":{"speed":2}}`))
	}))
	defer srv.Close()

	res := New(Config{
		OpenWeatherAPIKey:  "ow-key",
		OpenWeatherEnabled: true,
		OpenWeatherBaseURL: srv.URL,
		Client:             srv.Client(),
	})

	rA := res.Resolve(context.Background(), ProviderOpenWeather, latA, lonA)
	rB := res.Resolve(context.Background(), ProviderOpenWeather, latB, lonB)
	if rA.Source != "remote" || rB.Source != "remote" {
		t.Fatalf("expected both sides of timezone border to fetch remotely, got %q and %q", rA.Source, rB.Source)
	}
	if calls.Load() != 2 || res.Len() != 2 {
		t.Errorf("calls=%d len=%d, want 2 and 2", calls.Load(), res.Len())
	}
}

func TestTimezoneFallbackToUTC(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"weather":[],"main":{"temp":10,"humidity":50,"pressure":1000},"wind":{"speed":1}}`))
	}))
	defer srv.Close()

	res := New(Config{
		OpenWeatherAPIKey:  "ow-key",
		OpenWeatherEnabled: true,
		OpenWeatherBaseURL: srv.URL,
		Client:             srv.Client(),
		TimezoneLookup:     func(_, _ float64) string { return "" },
	})

	r := res.Resolve(context.Background(), ProviderOpenWeather, 10.0, 20.0)
	if r.Source != "remote" || r.Weather.Icon == nil || *r.Weather.Icon != "clear-day" {
		t.Fatalf("unexpected result with empty tz + empty weather array: %+v", r)
	}
}

func TestDisabledProviders(t *testing.T) {
	res := New(Config{
		OpenWeatherAPIKey:      "none",
		OpenWeatherEnabled:     false,
		AppleWeatherKitToken:   "none",
		AppleWeatherKitEnabled: false,
	})
	r1 := res.Resolve(context.Background(), ProviderOpenWeather, 48.2, 16.3)
	if r1.Source != "error" || r1.ErrorCode != http.StatusInternalServerError {
		t.Errorf("disabled OpenWeather = %+v, want error 500", r1)
	}
	r2 := res.Resolve(context.Background(), ProviderAppleDarkSky, 48.2, 16.3)
	if r2.Source != "error" || r2.ErrorCode != http.StatusInternalServerError {
		t.Errorf("disabled AppleDarkSky = %+v, want error 500", r2)
	}
}
