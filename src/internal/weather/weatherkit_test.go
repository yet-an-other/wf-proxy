package weather

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"
)

func TestMapAppleWeatherIconAll34CodesHazeFallbackAndEmpty(t *testing.T) {
	type pair struct {
		day   string
		night string
	}
	cases := map[string]pair{
		// Daylight-sensitive (6 + Haze)
		"Clear":        {"clear-day", "clear-night"},
		"Frigid":       {"clear-day", "clear-night"},
		"Hot":          {"clear-day", "clear-night"},
		"MostlyClear":  {"partly-cloudy-day", "partly-cloudy-night"},
		"MostlyCloudy": {"partly-cloudy-day", "partly-cloudy-night"},
		"PartlyCloudy": {"partly-cloudy-day", "partly-cloudy-night"},
		"Haze":         {"fog", "haze-night"},

		// Cloudy (2)
		"Cloudy":    {"cloudy", "cloudy"},
		"WintryMix": {"cloudy", "cloudy"},

		// Fog (2)
		"Foggy": {"fog", "fog"},
		"Smoky": {"fog", "fog"},

		// Wind (4)
		"Breezy":      {"wind", "wind"},
		"Windy":       {"wind", "wind"},
		"Hurricane":   {"wind", "wind"},
		"BlowingDust": {"wind", "wind"},

		// Rain (10)
		"Drizzle":                {"rain", "rain"},
		"Rain":                   {"rain", "rain"},
		"HeavyRain":              {"rain", "rain"},
		"SunShowers":             {"rain", "rain"},
		"Hail":                   {"rain", "rain"},
		"ScatteredThunderstorms": {"rain", "rain"},
		"IsolatedThunderstorms":  {"rain", "rain"},
		"Thunderstorms":          {"rain", "rain"},
		"StrongStorms":           {"rain", "rain"},
		"TropicalStorm":          {"rain", "rain"},

		// Sleet (3)
		"Sleet":           {"sleet", "sleet"},
		"FreezingDrizzle": {"sleet", "sleet"},
		"FreezingRain":    {"sleet", "sleet"},

		// Snow (6)
		"Flurries":    {"snow", "snow"},
		"SunFlurries": {"snow", "snow"},
		"Snow":        {"snow", "snow"},
		"HeavySnow":   {"snow", "snow"},
		"Blizzard":    {"snow", "snow"},
		"BlowingSnow": {"snow", "snow"},
	}

	if len(cases) != 34 {
		t.Fatalf("expected 34 mapped Apple condition codes, got %d", len(cases))
	}

	for code, want := range cases {
		gotDay := MapAppleWeatherIcon(code, true)
		if gotDay == nil || *gotDay != want.day {
			t.Errorf("MapAppleWeatherIcon(%q, true) = %v, want %q", code, gotDay, want.day)
		}
		gotNight := MapAppleWeatherIcon(code, false)
		if gotNight == nil || *gotNight != want.night {
			t.Errorf("MapAppleWeatherIcon(%q, false) = %v, want %q", code, gotNight, want.night)
		}
	}

	// Unmapped non-empty condition codes -> lowercase kebab-case.
	unmapped := map[string]string{
		"BlowingHail": "blowing-hail",
		"UVIndex":     "uv-index",
		"FreezingFog": "freezing-fog",
	}
	for code, want := range unmapped {
		gotDay := MapAppleWeatherIcon(code, true)
		gotNight := MapAppleWeatherIcon(code, false)
		if gotDay == nil || *gotDay != want || gotNight == nil || *gotNight != want {
			t.Errorf("MapAppleWeatherIcon(%q) = (%v, %v), want %q", code, gotDay, gotNight, want)
		}
	}

	// Empty conditionCode -> nil (JSON null).
	if got := MapAppleWeatherIcon("", true); got != nil {
		t.Errorf("MapAppleWeatherIcon(\"\", true) = %q, want nil", *got)
	}
	if got := MapAppleWeatherIcon("   ", false); got != nil {
		t.Errorf("MapAppleWeatherIcon(\"   \", false) = %q, want nil", *got)
	}
}

func TestAppleWeatherKitResolveParamsFieldsAliasAndTTLCap(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	var failStatus atomic.Int32
	var lastAuth atomic.Value
	var lastPath atomic.Value
	var lastQuery atomic.Value
	var expireOffset atomic.Int64 // seconds from now
	expireOffset.Store(int64((5 * time.Minute).Seconds()))

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastAuth.Store(r.Header.Get("Authorization"))
		lastPath.Store(r.URL.Path)
		lastQuery.Store(r.URL.RawQuery)
		if code := failStatus.Load(); code != 0 {
			w.WriteHeader(int(code))
			return
		}
		expStr := now.Add(time.Duration(expireOffset.Load()) * time.Second).Format(time.RFC3339)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{
			"currentWeather": {
				"metadata": {"expireTime": %q},
				"conditionCode": "Haze",
				"daylight": false,
				"temperature": 12.4,
				"humidity": 0.72,
				"pressure": 1019.5,
				"windSpeed": 18.0
			},
			"forecastHourly": {
				"hours": [{"precipitationChance": 0.35}]
			},
			"forecastDaily": {
				"days": [{"temperatureMax": 16.8, "temperatureMin": 7.1}]
			}
		}`, expStr)
	}))
	defer srv.Close()

	metrics := &fakeMetrics{}
	res := New(Config{
		AppleWeatherKitToken:   "test-wk-jwt",
		AppleWeatherKitEnabled: true,
		AppleWeatherKitBaseURL: srv.URL,
		Client:                 srv.Client(),
		Now:                    func() time.Time { return now },
		Metrics:                metrics,
	})

	// 1. Fresh remote call for Vienna (48.2082, 16.3738) -> rounds to 48.20 / 16.35, tz Europe/Vienna.
	r1 := res.Resolve(context.Background(), ProviderAppleDarkSky, 48.2082, 16.3738)
	if r1.Source != "remote" {
		t.Fatalf("r1.Source = %q, want remote (err=%d %q)", r1.Source, r1.ErrorCode, r1.ErrorReason)
	}
	if auth, _ := lastAuth.Load().(string); auth != "Bearer test-wk-jwt" {
		t.Errorf("Authorization = %q, want Bearer test-wk-jwt", auth)
	}
	if path, _ := lastPath.Load().(string); path != "/api/v1/weather/en-UK/48.20/16.35" {
		t.Errorf("path = %q, want /api/v1/weather/en-UK/48.20/16.35", path)
	}
	rawQ, _ := lastQuery.Load().(string)
	q, err := url.ParseQuery(rawQ)
	if err != nil {
		t.Fatalf("parse query %q: %v", rawQ, err)
	}
	if q.Get("dataSets") != "currentWeather,forecastHourly,forecastDaily" {
		t.Errorf("dataSets = %q", q.Get("dataSets"))
	}
	if q.Get("timezone") != "Europe/Vienna" {
		t.Errorf("timezone = %q, want Europe/Vienna", q.Get("timezone"))
	}
	if q.Get("hourlyEnd") != "2026-06-01T14:00:00Z" {
		t.Errorf("hourlyEnd = %q, want 2026-06-01T14:00:00Z", q.Get("hourlyEnd"))
	}
	if q.Get("dailyEnd") != "2026-06-03T12:00:00Z" {
		t.Errorf("dailyEnd = %q, want 2026-06-03T12:00:00Z", q.Get("dailyEnd"))
	}

	w1 := r1.Weather
	if w1.Provider != ProviderAppleDarkSky {
		t.Errorf("Provider = %q, want AppleDarkSky", w1.Provider)
	}
	if w1.Icon == nil || *w1.Icon != "haze-night" {
		t.Errorf("Icon = %v, want haze-night", w1.Icon)
	}
	if math.Abs(w1.WindSpeed-5.0) > 1e-9 {
		t.Errorf("WindSpeed = %v, want 5.0 (18.0/3.6)", w1.WindSpeed)
	}
	if w1.PrecipProbability == nil || *w1.PrecipProbability != 0.35 {
		t.Errorf("PrecipProbability = %v, want 0.35", w1.PrecipProbability)
	}
	if w1.Temperature != 12.4 || w1.Humidity != 0.72 || w1.Pressure != 1019.5 {
		t.Errorf("unexpected temp/humidity/pressure: %+v", w1)
	}
	if w1.TemperatureHigh == nil || *w1.TemperatureHigh != 16.8 || w1.TemperatureLow == nil || *w1.TemperatureLow != 7.1 {
		t.Errorf("daily high/low = (%v, %v), want (16.8, 7.1)", w1.TemperatureHigh, w1.TemperatureLow)
	}

	// 2. DarkSky alias (case-insensitive) hits the exact same cache entry within the 5m expireTime TTL cap.
	now = now.Add(4 * time.Minute)
	r2 := res.Resolve(context.Background(), "darksky", 48.21, 16.36)
	if r2.Source != "cache" || r2.Weather.Provider != ProviderAppleDarkSky || calls.Load() != 1 {
		t.Fatalf("DarkSky alias hit = %+v calls=%d, want cache AppleDarkSky with 1 call", r2, calls.Load())
	}

	// 3. Advance past 5m expireTime cap (still well under 15m default) -> refreshes remotely.
	now = now.Add(2 * time.Minute) // total age 6m > 5m cap
	failStatus.Store(http.StatusServiceUnavailable)
	r3 := res.Resolve(context.Background(), ProviderAppleDarkSky, 48.2082, 16.3738)
	if r3.Source != "stale" || r3.ErrorCode != http.StatusServiceUnavailable || r3.CacheAge != 6*time.Minute {
		t.Fatalf("past expireTime cap got %+v, want stale 503 age 6m", r3)
	}
	if calls.Load() != 2 {
		t.Errorf("calls = %d, want 2", calls.Load())
	}

	// Verify AppleDarkSky metrics recorded.
	if len(metrics.calls) != 2 ||
		metrics.calls[0] != (recordedCall{ProviderAppleDarkSky, "ok"}) ||
		metrics.calls[1] != (recordedCall{ProviderAppleDarkSky, "server_error"}) {
		t.Errorf("unexpected metrics calls: %+v", metrics.calls)
	}
}

func TestAppleWeatherKitMissingDaylightEmptyHoursAndTimezoneFailure(t *testing.T) {
	var lastTZ atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastTZ.Store(r.URL.Query().Get("timezone"))
		w.Header().Set("Content-Type", "application/json")
		// daylight omitted (defaults to true -> Clear => clear-day), hours empty (-> precip 0),
		// days present with valid high/low (must become nil because timezone lookup failed).
		_, _ = w.Write([]byte(`{
			"currentWeather": {
				"conditionCode": "Clear",
				"temperature": 20.0,
				"humidity": 0.5,
				"pressure": 1012.0,
				"windSpeed": 7.2
			},
			"forecastHourly": {"hours": []},
			"forecastDaily": {"days": [{"temperatureMax": 25.0, "temperatureMin": 15.0}]}
		}`))
	}))
	defer srv.Close()

	res := New(Config{
		AppleWeatherKitToken:   "test-wk-jwt",
		AppleWeatherKitEnabled: true,
		AppleWeatherKitBaseURL: srv.URL,
		Client:                 srv.Client(),
		TimezoneLookup:         func(_, _ float64) string { return "" },
	})

	r := res.Resolve(context.Background(), ProviderAppleDarkSky, 10.0, 20.0)
	if r.Source != "remote" {
		t.Fatalf("r.Source = %q, want remote", r.Source)
	}
	if tz, _ := lastTZ.Load().(string); tz != "UTC" {
		t.Errorf("timezone param = %q, want UTC", tz)
	}
	if r.Weather.Icon == nil || *r.Weather.Icon != "clear-day" {
		t.Errorf("missing daylight Icon = %v, want clear-day", r.Weather.Icon)
	}
	if r.Weather.PrecipProbability == nil || *r.Weather.PrecipProbability != 0 {
		t.Errorf("empty hours PrecipProbability = %v, want 0", r.Weather.PrecipProbability)
	}
	if r.Weather.TemperatureHigh != nil || r.Weather.TemperatureLow != nil {
		t.Errorf("tz failure daily high/low = (%v, %v), want (nil, nil)", r.Weather.TemperatureHigh, r.Weather.TemperatureLow)
	}
}
