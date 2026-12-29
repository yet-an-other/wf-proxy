package httpapi

import (
	"context"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/yet-an-other/wf-proxy/internal/events"
	"github.com/yet-an-other/wf-proxy/internal/telemetry"
	"github.com/yet-an-other/wf-proxy/internal/weather"
)

func TestWeatherKitHTTPContractAliasEventsAndMetrics(t *testing.T) {
	var wkCalls atomic.Int32
	wkSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wkCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer wk-test-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"currentWeather": {
				"conditionCode": "Haze",
				"daylight": true,
				"temperature": 21.5,
				"humidity": 0.64,
				"pressure": 1014.2,
				"windSpeed": 14.4
			},
			"forecastHourly": {
				"hours": [{"precipitationChance": 0.25}]
			},
			"forecastDaily": {
				"days": [{"temperatureMax": 26.0, "temperatureMin": 14.5}]
			}
		}`))
	}))
	defer wkSrv.Close()

	reader := sdkmetric.NewManualReader()
	tel, err := telemetry.New(context.Background(), telemetry.Config{
		Env:          "local",
		Version:      "test-wk",
		ProcessID:    "11223344",
		LogLevel:     slog.LevelInfo,
		LogWriter:    io.Discard,
		MetricReader: reader,
	})
	if err != nil {
		t.Fatalf("telemetry.New failed: %v", err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()

	putter := &capturePutter{}
	sink := events.NewSink(events.SinkConfig{
		Putter:        putter,
		ProcessID:     "11223344",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		FlushInterval: time.Hour,
	})
	sink.Start()

	weatherResolver := weather.New(weather.Config{
		AppleWeatherKitToken:   "wk-test-token",
		AppleWeatherKitEnabled: true,
		AppleWeatherKitBaseURL: wkSrv.URL,
		Client:                 wkSrv.Client(),
		Metrics:                tel,
	})

	h := New(Config{
		Version:     "test-wk",
		ProcessID:   "11223344",
		RefInterval: 15,
		Logger:      tel.Logger,
		Telemetry:   tel,
		EventSink:   sink,
		Weather:     weatherResolver,
	})

	// 1. wp=AppleDarkSky -> remote fetch with full WeatherKit fields.
	rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=wk1&lat=48.2082&lon=16.3738&wp=AppleDarkSky")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	wObj := root["weather"].(map[string]any)
	if wObj["weatherProvider"] != "AppleDarkSky" || wObj["icon"] != "fog" ||
		wObj["precipProbability"] != 0.25 || wObj["temperature"] != 21.5 ||
		wObj["temperatureHigh"] != 26.0 || wObj["temperatureLow"] != 14.5 ||
		math.Abs(wObj["windSpeed"].(float64)-4.0) > 1e-9 ||
		wObj["humidity"] != 0.64 || wObj["pressure"] != 1014.2 {
		t.Errorf("unexpected AppleDarkSky weather JSON: %#v", wObj)
	}
	assertSectionStatus(t, root, "weather", 1, 0, true)

	// 2. wp=DarkSky (case-insensitive alias) hits the same cache entry and returns weatherProvider: "AppleDarkSky".
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=wk2&lat=48.2082&lon=16.3738&wp=DarkSky")
	if rec.Code != http.StatusOK {
		t.Fatalf("DarkSky alias status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	wAlias := root["weather"].(map[string]any)
	if wAlias["weatherProvider"] != "AppleDarkSky" || wAlias["temperatureHigh"] != 26.0 || wAlias["temperatureLow"] != 14.5 {
		t.Errorf("unexpected DarkSky alias weather JSON: %#v", wAlias)
	}
	if wkCalls.Load() != 1 {
		t.Errorf("wkCalls = %d, want 1 (DarkSky alias should reuse cache)", wkCalls.Load())
	}

	// Verify AppleDarkSky upstream metric.
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	var appleOK int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "wf_proxy.upstream.requests" {
				continue
			}
			for _, dp := range m.Data.(metricdata.Sum[int64]).DataPoints {
				prov, _ := dp.Attributes.Value("provider")
				out, _ := dp.Attributes.Value("outcome")
				if prov.AsString() == "AppleDarkSky" && out.AsString() == "ok" {
					appleOK = dp.Value
				}
			}
		}
	}
	if appleOK != 1 {
		t.Errorf("wf_proxy.upstream.requests{provider=AppleDarkSky,outcome=ok} = %d, want 1", appleOK)
	}

	// Verify WatchUsageEvent populates temperature_high, temperature_low, and precip_probability.
	sink.Shutdown(context.Background())
	evs := putter.decodeAll(t)
	if len(evs) != 2 {
		t.Fatalf("emitted %d events, want 2", len(evs))
	}
	ev0 := evs[0]
	if ev0["weather_provider_requested"] != "AppleDarkSky" || ev0["weather_provider"] != "AppleDarkSky" ||
		ev0["weather_source"] != "remote" || ev0["icon"] != "fog" ||
		ev0["temperature"] != 21.5 || ev0["temperature_high"] != 26.0 || ev0["temperature_low"] != 14.5 ||
		ev0["precip_probability"] != 0.25 || math.Abs(ev0["wind_speed"].(float64)-4.0) > 1e-9 {
		t.Errorf("unexpected ev0 WeatherKit columns: %v", ev0)
	}
	ev1 := evs[1]
	if ev1["weather_provider_requested"] != "DarkSky" || ev1["weather_provider"] != "AppleDarkSky" ||
		ev1["weather_source"] != "cache" || ev1["temperature_high"] != 26.0 || ev1["temperature_low"] != 14.5 ||
		ev1["precip_probability"] != 0.25 {
		t.Errorf("unexpected ev1 DarkSky alias columns: %v", ev1)
	}
}
