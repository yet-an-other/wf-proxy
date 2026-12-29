package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/yet-an-other/wf-proxy/internal/events"
	"github.com/yet-an-other/wf-proxy/internal/location"
	"github.com/yet-an-other/wf-proxy/internal/telemetry"
)

func TestLocationContractStale503EventsAndMetrics(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	var failUpstream atomic.Bool
	var lastUA atomic.Value

	geoSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastUA.Store(r.Header.Get("User-Agent"))
		if failUpstream.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("lat") == "0.000" && r.URL.Query().Get("lon") == "0.000" {
			_, _ = w.Write([]byte(`{"features":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"features":[{"properties":{"city":"Vienna","country":"Austria","country_code":"at"}}]}`))
	}))
	defer geoSrv.Close()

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
		APIKey:  "test-geo-key",
		Enabled: true,
		BaseURL: geoSrv.URL,
		Client:  outbound,
		Now:     func() time.Time { return now },
		Metrics: tel,
	})
	tel.SetCacheEntriesSource("location", locResolver.Len)

	h := New(Config{
		Version:     "test-1.0",
		ProcessID:   "aabbccdd",
		RefInterval: 15,
		Logger:      tel.Logger,
		Telemetry:   tel,
		EventSink:   sink,
		Location:    locResolver,
	})

	// 1. Fresh remote 200: stale/cacheAgeSeconds must be omitted, User-Agent set.
	rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&lat=48.2082&lon=16.3738")
	if rec.Code != http.StatusOK {
		t.Fatalf("fresh status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	if gotUA, _ := lastUA.Load().(string); gotUA != "wf-proxy/test-1.0" {
		t.Errorf("User-Agent = %q, want wf-proxy/test-1.0", gotUA)
	}
	locObj := root["location"].(map[string]any)
	if locObj["cityName"] != "Vienna, Austria" || locObj["localityName"] != "Vienna" || locObj["countryName"] != "Austria" || locObj["countryCode"] != "AUT" {
		t.Errorf("unexpected fresh location: %v", locObj)
	}
	assertSectionStatus(t, root, "location", 1, 0, true)

	// 2. Cache hit 200: exact same location, no extra upstream call.
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d2&lat=48.2081&lon=16.3739")
	if rec.Code != http.StatusOK {
		t.Fatalf("cache hit status = %d, want 200", rec.Code)
	}
	assertSectionStatus(t, root, "location", 1, 0, true)

	// 3. Open ocean 200: explicit null cityName, empty strings, statusCode 1.
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d3&lat=0&lon=0")
	if rec.Code != http.StatusOK {
		t.Fatalf("open ocean status = %d, want 200", rec.Code)
	}
	oceanLoc := root["location"].(map[string]any)
	if oceanLoc["cityName"] != nil || oceanLoc["localityName"] != "" || oceanLoc["countryName"] != "" || oceanLoc["countryCode"] != "" {
		t.Errorf("unexpected open ocean location: %v", oceanLoc)
	}
	assertSectionStatus(t, root, "location", 1, 0, true)

	// 4. Advance past 7d fresh TTL (8d = 691200s) and fail Geoapify with 503 -> stale-if-error 200.
	now = now.Add(8 * 24 * time.Hour)
	failUpstream.Store(true)
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d4&lat=48.2082&lon=16.3738")
	if rec.Code != http.StatusOK {
		t.Fatalf("stale status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	staleStatus := root["location"].(map[string]any)["status"].(map[string]any)
	wantStale := map[string]any{
		"statusCode":       float64(1),
		"errorDescription": "stale cache: upstream 503",
		"errorCode":        float64(503),
		"stale":            true,
		"cacheAgeSeconds":  float64(8 * 24 * 3600),
	}
	if !reflect.DeepEqual(staleStatus, wantStale) {
		t.Errorf("stale status = %#v, want %#v", staleStatus, wantStale)
	}

	// 5. Cold coordinate when Geoapify fails with no stale cache -> 503 ErrorResponse + 503 Watch Usage Event.
	rec, root = getYAFace(t, h, "/watch-api/v2/YAFace?did=d5&lat=35.6762&lon=139.6503")
	assertErrorResponse(t, rec, root, http.StatusServiceUnavailable, "Server Error: temporarily unable to process request")

	// Collect metrics before shutting down telemetry.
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

	// wf_proxy.section.requests for location: 2 remote (Vienna + ocean), 1 cache, 1 stale, 1 error.
	secSum := metricsByName["wf_proxy.section.requests"].Data.(metricdata.Sum[int64])
	locSources := make(map[string]int64)
	for _, dp := range secSum.DataPoints {
		sec, _ := dp.Attributes.Value("section")
		src, _ := dp.Attributes.Value("source")
		if sec.AsString() == "location" {
			locSources[src.AsString()] = dp.Value
		}
	}
	wantLocSources := map[string]int64{"remote": 2, "cache": 1, "stale": 1, "error": 1}
	if !reflect.DeepEqual(locSources, wantLocSources) {
		t.Errorf("location section.requests = %v, want %v", locSources, wantLocSources)
	}

	// wf_proxy.upstream.requests for Geoapify: 2 ok, 2 server_error.
	upSum := metricsByName["wf_proxy.upstream.requests"].Data.(metricdata.Sum[int64])
	upOutcomes := make(map[string]int64)
	for _, dp := range upSum.DataPoints {
		prov, _ := dp.Attributes.Value("provider")
		out, _ := dp.Attributes.Value("outcome")
		if prov.AsString() == "Geoapify" {
			upOutcomes[out.AsString()] = dp.Value
		}
	}
	wantUpOutcomes := map[string]int64{"ok": 2, "server_error": 2}
	if !reflect.DeepEqual(upOutcomes, wantUpOutcomes) {
		t.Errorf("Geoapify upstream.requests = %v, want %v", upOutcomes, wantUpOutcomes)
	}

	// wf_proxy.upstream.duration uses UpstreamDurationBuckets.
	upHist := metricsByName["wf_proxy.upstream.duration"].Data.(metricdata.Histogram[float64])
	if len(upHist.DataPoints) != 1 || !reflect.DeepEqual(upHist.DataPoints[0].Bounds, telemetry.UpstreamDurationBuckets) {
		t.Errorf("upstream.duration = %#v, want bounds %v", upHist.DataPoints, telemetry.UpstreamDurationBuckets)
	}

	// wf_proxy.cache.entries{cache="location"} == 2 (Vienna + open ocean).
	cacheGauge := metricsByName["wf_proxy.cache.entries"].Data.(metricdata.Gauge[int64])
	if len(cacheGauge.DataPoints) != 1 || cacheGauge.DataPoints[0].Value != 2 {
		t.Fatalf("cache.entries = %#v, want 2", cacheGauge.DataPoints)
	}
	cacheAttr, _ := cacheGauge.DataPoints[0].Attributes.Value("cache")
	if cacheAttr.AsString() != "location" {
		t.Errorf("cache attr = %q, want location", cacheAttr.AsString())
	}

	// Verify all 5 Watch Usage Events (including 503).
	sink.Shutdown(context.Background())
	evs := putter.decodeAll(t)
	if len(evs) != 5 {
		t.Fatalf("emitted %d events, want 5", len(evs))
	}

	// Event 0: fresh remote Vienna.
	if evs[0]["http_status"] != float64(200) || evs[0]["location_source"] != "remote" ||
		evs[0]["location_display_name"] != "Vienna, Austria" || evs[0]["locality_name"] != "Vienna" ||
		evs[0]["country_name"] != "Austria" || evs[0]["country_code"] != "AUT" {
		t.Errorf("unexpected ev0: %v", evs[0])
	}
	// Event 1: cache hit.
	if evs[1]["location_source"] != "cache" || evs[1]["location_display_name"] != "Vienna, Austria" {
		t.Errorf("unexpected ev1: %v", evs[1])
	}
	// Event 2: open ocean -> explicit null location fields, source remote.
	if evs[2]["location_source"] != "remote" || evs[2]["location_display_name"] != nil ||
		evs[2]["locality_name"] != nil || evs[2]["country_name"] != nil || evs[2]["country_code"] != nil {
		t.Errorf("unexpected ev2: %v", evs[2])
	}
	// Event 3: stale-if-error 200.
	if evs[3]["http_status"] != float64(200) || evs[3]["location_source"] != "stale" ||
		evs[3]["location_display_name"] != "Vienna, Austria" {
		t.Errorf("unexpected ev3: %v", evs[3])
	}
	// Event 4: 503 all-requested-failed.
	if evs[4]["http_status"] != float64(503) || evs[4]["location_source"] != "error" ||
		evs[4]["location_display_name"] != nil {
		t.Errorf("unexpected ev4: %v", evs[4])
	}

	// Ensure unused json import check stays valid via quick marshaling check of raw event.
	if _, err := json.Marshal(evs[4]); err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
}
