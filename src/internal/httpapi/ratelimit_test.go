package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/yet-an-other/wf-proxy/internal/events"
	"github.com/yet-an-other/wf-proxy/internal/ratelimit"
	"github.com/yet-an-other/wf-proxy/internal/telemetry"
)

func TestRateLimitHTTPContractEventsAndMetrics(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	clk := func() time.Time { return now }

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

	limiter := ratelimit.New(ratelimit.Config{Now: clk})
	tel.SetCacheEntriesSource("rate_limit", limiter.Len)

	h := New(Config{
		Version:     "test-1.0",
		ProcessID:   "aabbccdd",
		RefInterval: 15,
		Logger:      tel.Logger,
		Telemetry:   tel,
		EventSink:   sink,
		RateLimiter: limiter,
	})

	// 1. Validation runs before rate limiting: invalid lat returns 400 and does not consume quota.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace?did=d1&lat=999&lon=0", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid lat status = %d, want 400", rec.Code)
	}

	// 2. First valid request succeeds (200) and emits 1 S3 event.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace?did=d1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", rec.Code)
	}

	// 3. Immediate retry on different path casing/version alias hits the same bucket -> 429 (never 403).
	now = now.Add(1500 * time.Millisecond) // 3.5s remaining -> ceil 4
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/watch-api/v2.0/yaface/?did=d1", nil))
	assertRateLimit429(t, rec, 4)

	// 4. Exhaust daily quota for d2 (300 requests spaced 5s apart).
	for i := range ratelimit.DailyLimit {
		if i > 0 {
			now = now.Add(ratelimit.BurstWindow)
		}
		r := httptest.NewRecorder()
		h.ServeHTTP(r, httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace?did=d2", nil))
		if r.Code != http.StatusOK {
			t.Fatalf("d2 request %d/%d status = %d, want 200", i+1, ratelimit.DailyLimit, r.Code)
		}
	}

	// Immediate retry after 300th request keeps ~24h Retry-After (86400 - 1496 = 84904).
	now = now.Add(time.Second)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace?did=d2", nil))
	assertRateLimit429(t, rec, 84904)

	// Collect metrics before shutting down telemetry.
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	var reqSum metricdata.Sum[int64]
	var rejSum metricdata.Sum[int64]
	var cacheGauge metricdata.Gauge[int64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "wf_proxy.http.requests":
				reqSum = m.Data.(metricdata.Sum[int64])
			case "wf_proxy.rate_limit.rejected":
				rejSum = m.Data.(metricdata.Sum[int64])
			case "wf_proxy.cache.entries":
				cacheGauge = m.Data.(metricdata.Gauge[int64])
			}
		}
	}

	// Verify wf_proxy.rate_limit.rejected counts for throttle_5s and daily_quota.
	gotRej := make(map[string]int64)
	for _, dp := range rejSum.DataPoints {
		reason, _ := dp.Attributes.Value("reason")
		gotRej[reason.AsString()] = dp.Value
	}
	if gotRej["throttle_5s"] != 1 || gotRej["daily_quota"] != 1 {
		t.Errorf("rate_limit.rejected = %v, want throttle_5s=1 daily_quota=1", gotRej)
	}

	// Verify wf_proxy.http.requests recorded 429 (and never 403).
	got429 := int64(0)
	for _, dp := range reqSum.DataPoints {
		code, _ := dp.Attributes.Value("status_code")
		if code.AsString() == "403" {
			t.Errorf("unexpected 403 recorded in wf_proxy.http.requests")
		}
		if code.AsString() == "429" {
			got429 += dp.Value
		}
	}
	if got429 != 2 {
		t.Errorf("wf_proxy.http.requests 429 count = %d, want 2", got429)
	}

	// Verify wf_proxy.cache.entries{cache="rate_limit"} == 2 (d1 and d2).
	if len(cacheGauge.DataPoints) != 1 || cacheGauge.DataPoints[0].Value != 2 {
		t.Fatalf("cache.entries = %#v, want single datapoint value 2", cacheGauge.DataPoints)
	}
	cacheName, _ := cacheGauge.DataPoints[0].Attributes.Value("cache")
	if cacheName.AsString() != "rate_limit" {
		t.Errorf("cache label = %q, want rate_limit", cacheName.AsString())
	}

	// Verify zero Watch Usage Events emitted on 429 or 400: exactly 301 allowed requests (1 for d1 + 300 for d2).
	sink.Shutdown(context.Background())
	evs := putter.decodeAll(t)
	if len(evs) != 301 {
		t.Fatalf("emitted %d S3 events, want 301 (zero on 429/400)", len(evs))
	}
	for _, ev := range evs {
		if ev["http_status"] == float64(http.StatusTooManyRequests) {
			t.Fatalf("unexpected Watch Usage Event with http_status 429: %v", ev)
		}
	}
}

func assertRateLimit429(t *testing.T, rec *httptest.ResponseRecorder, wantRetryAfter int) {
	t.Helper()
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429; body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", ct)
	}
	if got := rec.Header().Get("Retry-After"); got != strconv.Itoa(wantRetryAfter) {
		t.Errorf("Retry-After = %q, want %q", got, strconv.Itoa(wantRetryAfter))
	}
	assertNoForbiddenHeaders(t, rec.Header())

	var errResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("invalid JSON: %v; body = %s", err, rec.Body.String())
	}
	if errResp["statusCode"] != float64(http.StatusTooManyRequests) {
		t.Errorf("statusCode = %#v, want 429", errResp["statusCode"])
	}
	if errResp["statusMessage"] != "Too Many Requests" {
		t.Errorf("statusMessage = %#v, want Too Many Requests", errResp["statusMessage"])
	}
	wantDesc := "Too many requests, retry after " + strconv.Itoa(wantRetryAfter)
	if errResp["description"] != wantDesc {
		t.Errorf("description = %#v, want %q", errResp["description"], wantDesc)
	}
	traceID, ok := errResp["traceId"].(string)
	if !ok || !requestIDPattern.MatchString(traceID) {
		t.Errorf("traceId = %#v, want 8hex-8hex", errResp["traceId"])
	}
	if errResp["serverVersion"] != "test-1.0" {
		t.Errorf("serverVersion = %#v, want test-1.0", errResp["serverVersion"])
	}
}
