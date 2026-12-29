package httpapi

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/yet-an-other/wf-proxy/internal/events"
	"github.com/yet-an-other/wf-proxy/internal/exchange"
	"github.com/yet-an-other/wf-proxy/internal/location"
	"github.com/yet-an-other/wf-proxy/internal/telemetry"
	"github.com/yet-an-other/wf-proxy/internal/weather"
)

func TestThreeWayParallelFanOutPartialFailureEventsAndMetrics(t *testing.T) {
	var (
		failLoc atomic.Bool
		failOW  atomic.Bool
		failTD  atomic.Bool

		// Barrier proves all 3 upstreams execute concurrently on the first request.
		parallelGate atomic.Bool
		entered      atomic.Int32
		allEntered   = make(chan struct{})
		closeAllOnce atomic.Bool
	)
	parallelGate.Store(true)
	waitBarrier := func() {
		if !parallelGate.Load() {
			return
		}
		if entered.Add(1) == 3 && closeAllOnce.CompareAndSwap(false, true) {
			close(allEntered)
		}
		select {
		case <-allEntered:
		case <-time.After(2 * time.Second):
			t.Errorf("upstreams did not execute in parallel within 2s (entered=%d)", entered.Load())
		}
	}

	geoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		waitBarrier()
		if failLoc.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"features":[{"properties":{"city":"Vienna","country":"Austria","country_code":"at"}}]}`))
	}))
	defer geoSrv.Close()

	owSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		waitBarrier()
		if failOW.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"weather":[{"icon":"10d"}],"main":{"temp":14.2,"humidity":65,"pressure":1018},"wind":{"speed":3.5}}`))
	}))
	defer owSrv.Close()

	tdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		waitBarrier()
		if failTD.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("symbol") == "USD/ZZZ" {
			_, _ = w.Write([]byte(`{"code":400,"status":"error","message":"unsupported"}`))
			return
		}
		_, _ = w.Write([]byte(`{"symbol":"USD/EUR","rate":0.92}`))
	}))
	defer tdSrv.Close()

	reader := sdkmetric.NewManualReader()
	tel, err := telemetry.New(context.Background(), telemetry.Config{
		Env:          "local",
		Version:      "test-1.0",
		ProcessID:    "aabbccdd",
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
		ProcessID:     "aabbccdd",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		FlushInterval: time.Hour,
	})
	sink.Start()

	outbound := NewOutboundClient("test-1.0")
	locResolver := location.New(location.Config{
		APIKey:  "geo-key",
		Enabled: true,
		BaseURL: geoSrv.URL,
		Client:  outbound,
		Metrics: tel,
	})
	weatherResolver := weather.New(weather.Config{
		OpenWeatherAPIKey:  "ow-key",
		OpenWeatherEnabled: true,
		OpenWeatherBaseURL: owSrv.URL,
		Client:             outbound,
		Metrics:            tel,
	})
	exchangeResolver := exchange.New(exchange.Config{
		TwelveDataAPIKey:  "td-key",
		TwelveDataEnabled: true,
		TwelveDataBaseURL: tdSrv.URL,
		Client:            outbound,
		Metrics:           tel,
	})
	tel.SetCacheEntriesSource("location", locResolver.Len)
	tel.SetCacheEntriesSource("weather", weatherResolver.Len)
	tel.SetCacheEntriesSource("exchange", exchangeResolver.PositiveLen)
	tel.SetCacheEntriesSource("exchange_negative", exchangeResolver.NegativeLen)

	h := New(Config{
		Version:     "test-1.0",
		ProcessID:   "aabbccdd",
		RefInterval: 15,
		Logger:      tel.Logger,
		Telemetry:   tel,
		EventSink:   sink,
		Location:    locResolver,
		Weather:     weatherResolver,
		Exchange:    exchangeResolver,
	})

	// 1. 3-way parallel request: location + OpenWeather + TwelveData all succeed.
	rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&lat=48.2082&lon=16.3738&wp=OpenWeather&bc=usd&tc=eur")
	if rec.Code != http.StatusOK {
		t.Fatalf("3-way status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	parallelGate.Store(false)

	wObj := root["weather"].(map[string]any)
	if wObj["weatherProvider"] != "OpenWeather" || wObj["icon"] != "rain" ||
		wObj["precipProbability"] != float64(0) || wObj["temperature"] != 14.2 ||
		wObj["temperatureHigh"] != nil || wObj["temperatureLow"] != nil ||
		wObj["windSpeed"] != 3.5 || wObj["humidity"] != 0.65 || wObj["pressure"] != float64(1018) {
		t.Errorf("unexpected weather JSON: %#v", wObj)
	}
	assertSectionStatus(t, root, "weather", 1, 0, true)

	exObj := root["exchange"].(map[string]any)
	if exObj["exchangeRate"] != 0.92 {
		t.Errorf("exchangeRate = %#v, want 0.92", exObj["exchangeRate"])
	}
	assertSectionStatus(t, root, "exchange", 1, 0, true)

	// 2. Partial failure: location fails (503) on cold coord while OpenWeather succeeds -> 200.
	failLoc.Store(true)
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d2&lat=52.52&lon=13.405&wp=OpenWeather")
	if rec.Code != http.StatusOK {
		t.Fatalf("partial failure status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	assertSectionStatus(t, root, "location", -1, http.StatusServiceUnavailable, false)
	assertSectionStatus(t, root, "weather", 1, 0, true)
	// Skipped exchange must still emit numeric 0 (never null).
	if got, exists := root["exchange"].(map[string]any)["exchangeRate"]; !exists || got != float64(0) {
		t.Errorf("skipped exchangeRate = %#v (exists=%v), want 0", got, exists)
	}
	assertSectionStatus(t, root, "exchange", 0, 0, true)

	// 3. FX-only request (inverse cache hit EUR/USD -> 1 / 0.92).
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d3&bc=eur&tc=usd")
	if rec.Code != http.StatusOK {
		t.Fatalf("fx-only status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	assertSectionStatus(t, root, "location", 0, 0, true)
	assertSectionStatus(t, root, "weather", 0, 0, true)
	assertSectionStatus(t, root, "exchange", 1, 0, true)
	if rate := root["exchange"].(map[string]any)["exchangeRate"].(float64); rate < 1.08 || rate > 1.09 {
		t.Errorf("inverse exchangeRate = %v, want ~1.08695", rate)
	}

	// 4. Failed FX alongside working location -> 200 with exchangeRate: 0 (never null) and negative cache populated.
	failLoc.Store(false)
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d4&lat=48.2082&lon=16.3738&bc=usd&tc=zzz")
	if rec.Code != http.StatusOK {
		t.Fatalf("failed fx partial status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	if got, exists := root["exchange"].(map[string]any)["exchangeRate"]; !exists || got != float64(0) {
		t.Errorf("failed exchangeRate = %#v (exists=%v), want 0", got, exists)
	}
	assertSectionStatus(t, root, "exchange", -1, http.StatusBadRequest, false)

	// 5. Total failure on cold coord (both location and OpenWeather fail) -> 503 ErrorResponse.
	failLoc.Store(true)
	failOW.Store(true)
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d5&lat=35.68&lon=139.65&wp=OpenWeather")
	assertErrorResponse(t, rec, root, http.StatusServiceUnavailable, "Server Error: temporarily unable to process request")

	// Collect metrics and assert OpenWeather, TwelveData, and cache gauges.
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	metricsByName := make(map[string]metricdata.Metrics)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			metricsByName[m.Name] = m
		}
	}

	upSum := metricsByName["wf_proxy.upstream.requests"].Data.(metricdata.Sum[int64])
	upCounts := make(map[string]int64)
	for _, dp := range upSum.DataPoints {
		prov, _ := dp.Attributes.Value("provider")
		out, _ := dp.Attributes.Value("outcome")
		upCounts[prov.AsString()+":"+out.AsString()] = dp.Value
	}
	if upCounts["OpenWeather:ok"] != 2 || upCounts["OpenWeather:server_error"] != 1 {
		t.Errorf("OpenWeather upstream counts = %v, want ok=2 server_error=1", upCounts)
	}
	if upCounts["TwelveData:ok"] != 1 || upCounts["TwelveData:client_error"] != 1 {
		t.Errorf("TwelveData upstream counts = %v, want ok=1 client_error=1", upCounts)
	}

	cacheGauge := metricsByName["wf_proxy.cache.entries"].Data.(metricdata.Gauge[int64])
	cacheCounts := make(map[string]int64)
	for _, dp := range cacheGauge.DataPoints {
		name, _ := dp.Attributes.Value("cache")
		cacheCounts[name.AsString()] = dp.Value
	}
	if cacheCounts["weather"] != 2 || cacheCounts["exchange"] != 1 || cacheCounts["exchange_negative"] != 1 {
		t.Errorf("cache.entries = %v, want weather=2 exchange=1 exchange_negative=1", cacheCounts)
	}

	// Verify Watch Usage Events.
	sink.Shutdown(context.Background())
	evs := putter.decodeAll(t)
	if len(evs) != 5 {
		t.Fatalf("emitted %d events, want 5", len(evs))
	}

	// Event 0: OpenWeather null rules (precip_probability, temperature_high, temperature_low == nil) + TwelveData columns.
	ev0 := evs[0]
	if ev0["weather_provider"] != "OpenWeather" || ev0["weather_source"] != "remote" ||
		ev0["icon"] != "rain" || ev0["temperature"] != 14.2 ||
		ev0["precip_probability"] != nil || ev0["temperature_high"] != nil || ev0["temperature_low"] != nil ||
		ev0["wind_speed"] != 3.5 || ev0["humidity"] != 0.65 || ev0["pressure"] != float64(1018) {
		t.Errorf("unexpected ev0 weather columns: %v", ev0)
	}
	if ev0["base_currency"] != "USD" || ev0["target_currency"] != "EUR" ||
		ev0["exchange_rate"] != 0.92 || ev0["exchange_provider"] != "TwelveData" || ev0["exchange_source"] != "remote" {
		t.Errorf("unexpected ev0 exchange columns: %v", ev0)
	}

	// Event 2: FX-only inverse cache hit.
	ev2 := evs[2]
	if ev2["location_source"] != "skipped" || ev2["weather_source"] != "skipped" ||
		ev2["exchange_source"] != "cache" || ev2["exchange_provider"] != "TwelveData" ||
		ev2["base_currency"] != "EUR" || ev2["target_currency"] != "USD" {
		t.Errorf("unexpected ev2 FX-only columns: %v", ev2)
	}

	// Event 4: 503 total failure.
	ev4 := evs[4]
	if ev4["http_status"] != float64(503) || ev4["location_source"] != "error" || ev4["weather_source"] != "error" ||
		ev4["weather_provider"] != nil || ev4["temperature"] != nil {
		t.Errorf("unexpected ev4 503 columns: %v", ev4)
	}
}
