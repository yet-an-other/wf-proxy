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
	"github.com/yet-an-other/wf-proxy/internal/exchange"
	"github.com/yet-an-other/wf-proxy/internal/telemetry"
)

func TestExchangeFallbackCleanStaleAndTotalFailure(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	var ffFail atomic.Bool

	tdSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer tdSrv.Close()

	ffSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if ffFail.Load() {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"date":"2026-06-01","base":"USD","quote":"EUR","rate":0.8},
			{"date":"2026-06-01","base":"USD","quote":"GBP","rate":0.6}
		]`))
	}))
	defer ffSrv.Close()

	reader := sdkmetric.NewManualReader()
	tel, err := telemetry.New(context.Background(), telemetry.Config{
		Env:          "local",
		Version:      "test-1.0",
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

	exch := exchange.New(exchange.Config{
		TwelveDataAPIKey:   "td-key",
		TwelveDataEnabled:  true,
		TwelveDataBaseURL:  tdSrv.URL,
		FrankfurterBaseURL: ffSrv.URL,
		Client:             NewOutboundClient("test-1.0"),
		Now:                func() time.Time { return now },
		Metrics:            tel,
	})
	tel.SetFXCircuitBreakerSource(exchange.ProviderTwelveData, exch.CircuitBreakerOpen)

	h := New(Config{
		Version:     "test-1.0",
		ProcessID:   "11223344",
		RefInterval: 15,
		Logger:      tel.Logger,
		Telemetry:   tel,
		EventSink:   sink,
		Exchange:    exch,
	})

	// 1. Clean fallback: TwelveData 503 trips breaker -> Frankfurter v2 answers cleanly (statusCode: 1).
	rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&bc=eur&tc=gbp")
	if rec.Code != http.StatusOK {
		t.Fatalf("clean fallback status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	assertSectionStatus(t, root, "exchange", 1, 0, true)
	exObj := root["exchange"].(map[string]any)
	if rate := exObj["exchangeRate"].(float64); math.Abs(rate-0.75) > 1e-9 {
		t.Errorf("exchangeRate = %v, want 0.75", rate)
	}
	exStatus := exObj["status"].(map[string]any)
	if _, hasStale := exStatus["stale"]; hasStale {
		t.Errorf("clean fallback should omit stale, got %v", exStatus)
	}
	if _, hasAge := exStatus["cacheAgeSeconds"]; hasAge {
		t.Errorf("clean fallback should omit cacheAgeSeconds, got %v", exStatus)
	}

	// Verify circuit breaker gauge reports 1 while open.
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect failed: %v", err)
	}
	var breakerVal int64 = -1
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "wf_proxy.fx.circuit_breaker.open" {
				g := m.Data.(metricdata.Gauge[int64])
				if len(g.DataPoints) == 1 {
					breakerVal = g.DataPoints[0].Value
				}
			}
		}
	}
	if breakerVal != 1 {
		t.Errorf("wf_proxy.fx.circuit_breaker.open = %d, want 1", breakerVal)
	}

	// 2. Stale fallback: advance 2h, fail Frankfurter 502 -> stale Frankfurter with stale: true and cacheAgeSeconds.
	now = now.Add(2 * time.Hour)
	ffFail.Store(true)
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d2&bc=usd&tc=eur")
	if rec.Code != http.StatusOK {
		t.Fatalf("stale fallback status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	exObj = root["exchange"].(map[string]any)
	if rate := exObj["exchangeRate"].(float64); math.Abs(rate-0.8) > 1e-9 {
		t.Errorf("stale exchangeRate = %v, want 0.8", rate)
	}
	exStatus = exObj["status"].(map[string]any)
	if exStatus["statusCode"] != float64(1) || exStatus["stale"] != true ||
		exStatus["cacheAgeSeconds"] != float64(7200) ||
		exStatus["errorCode"] != float64(http.StatusBadGateway) ||
		exStatus["errorDescription"] != "stale cache: upstream 502" {
		t.Errorf("unexpected stale exchange status: %#v", exStatus)
	}

	// 3. Total FX failure (only section requested) past 24h stale grace -> HTTP 503 ErrorResponse.
	now = now.Add(23 * time.Hour)
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d3&bc=usd&tc=eur")
	assertErrorResponse(t, rec, root, http.StatusServiceUnavailable, "Server Error: temporarily unable to process request")

	// Verify Watch Usage Events.
	sink.Shutdown(context.Background())
	evs := putter.decodeAll(t)
	if len(evs) != 3 {
		t.Fatalf("emitted %d events, want 3", len(evs))
	}
	if evs[0]["exchange_provider"] != "Frankfurter" || evs[0]["exchange_source"] != "remote" {
		t.Errorf("ev0 exchange = (provider=%v, source=%v), want (Frankfurter, remote)", evs[0]["exchange_provider"], evs[0]["exchange_source"])
	}
	if evs[1]["exchange_provider"] != "Frankfurter" || evs[1]["exchange_source"] != "stale" {
		t.Errorf("ev1 exchange = (provider=%v, source=%v), want (Frankfurter, stale)", evs[1]["exchange_provider"], evs[1]["exchange_source"])
	}
	if evs[2]["http_status"] != float64(503) || evs[2]["exchange_source"] != "error" ||
		evs[2]["exchange_provider"] != nil || evs[2]["exchange_rate"] != nil {
		t.Errorf("ev2 total failure = %v", evs[2])
	}
}
