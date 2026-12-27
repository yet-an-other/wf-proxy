package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/yet-an-other/wf-proxy/internal/telemetry"
)

func TestTelemetryMiddlewareAndRefInterval(t *testing.T) {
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

	h := New(Config{
		Version:     "test-1.0",
		ProcessID:   "aabbccdd",
		RefInterval: 42,
		Logger:      tel.Logger,
		Telemetry:   tel,
	})

	// Excluded probes.
	for _, p := range []string{"/health/live", "/health/ready"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d, want 200", p, rec.Code)
		}
	}

	// Custom REF_INTERVAL wired into WatchResponse.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace?did=d1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("YAFace status = %d, want 200", rec.Code)
	}
	var root map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if root["ref-interval"] != float64(42) {
		t.Errorf("ref-interval = %#v, want 42", root["ref-interval"])
	}

	// Missing did increments wf_proxy.rate_limit.rejected{reason="missing_device_id"}.
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing did status = %d, want 400", rec.Code)
	}

	// Public health check and 404.
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/watch-api/health", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/does-not-exist", nil))

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	var reqSum metricdata.Sum[int64]
	var rejSum metricdata.Sum[int64]
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case "wf_proxy.http.requests":
				reqSum = m.Data.(metricdata.Sum[int64])
			case "wf_proxy.rate_limit.rejected":
				rejSum = m.Data.(metricdata.Sum[int64])
			}
		}
	}

	gotRoutes := make(map[string]int64)
	for _, dp := range reqSum.DataPoints {
		route, _ := dp.Attributes.Value("route")
		code, _ := dp.Attributes.Value("status_code")
		gotRoutes[route.AsString()+"|"+code.AsString()] = dp.Value
	}

	wantRoutes := map[string]int64{
		"/watch-api/v2/YAFace|200": 1,
		"/watch-api/v2/YAFace|400": 1,
		"/watch-api/health|200":    1,
		"other|404":                1,
	}
	if len(gotRoutes) != len(wantRoutes) {
		t.Fatalf("recorded routes = %v, want %v", gotRoutes, wantRoutes)
	}
	for k, want := range wantRoutes {
		if gotRoutes[k] != want {
			t.Errorf("route %s count = %d, want %d", k, gotRoutes[k], want)
		}
	}

	if len(rejSum.DataPoints) != 1 || rejSum.DataPoints[0].Value != 1 {
		t.Fatalf("rate_limit.rejected = %#v, want single datapoint value 1", rejSum.DataPoints)
	}
	reason, _ := rejSum.DataPoints[0].Attributes.Value("reason")
	if reason.AsString() != "missing_device_id" {
		t.Errorf("reason = %q, want missing_device_id", reason.AsString())
	}
}
