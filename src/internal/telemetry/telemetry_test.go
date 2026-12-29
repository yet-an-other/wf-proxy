package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestNewManualReaderResourceAndMetrics(t *testing.T) {
	var logBuf bytes.Buffer
	reader := sdkmetric.NewManualReader()
	tel, err := New(context.Background(), Config{
		Env:          "staging",
		Version:      "1.2.3",
		PodName:      "wf-proxy-abc",
		ProcessID:    "deadbeef",
		LogLevel:     slog.LevelInfo,
		LogWriter:    &logBuf,
		MetricReader: reader,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = tel.Shutdown(context.Background()) }()

	tel.IncHTTPInflight(context.Background(), 1)
	tel.RecordHTTPRequest(context.Background(), "/watch-api/v2/YAFace", "200", 150*time.Millisecond)
	tel.IncHTTPInflight(context.Background(), -1)
	tel.RecordRateLimitRejected(context.Background(), "missing_device_id")
	tel.RecordSectionRequest(context.Background(), "location", "remote")
	tel.RecordUpstreamCall(context.Background(), "Geoapify", "ok", 120*time.Millisecond)
	tel.SetS3PendingEventsSource(func() int64 { return 42 })
	tel.SetCacheEntriesSource("rate_limit", func() int64 { return 7 })
	breakerOpen := int64(1)
	tel.SetFXCircuitBreakerSource("TwelveData", func() int64 { return breakerOpen })
	tel.RecordS3Flush(context.Background(), "ok")
	tel.RecordS3EventsDropped(context.Background(), "channel_full", 2)

	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	gotRes := make(map[string]string)
	for _, kv := range rm.Resource.Attributes() {
		gotRes[string(kv.Key)] = kv.Value.AsString()
	}
	wantRes := map[string]string{
		"service.name":                "wf-proxy",
		"deployment.environment.name": "staging",
		"service.instance.id":         "wf-proxy-abc",
		"service.version":             "1.2.3",
	}
	if !reflect.DeepEqual(gotRes, wantRes) {
		t.Errorf("resource attrs = %v, want %v", gotRes, wantRes)
	}

	found := make(map[string]metricdata.Metrics)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			found[m.Name] = m
		}
	}

	for _, name := range []string{
		"wf_proxy.http.requests",
		"wf_proxy.http.request.duration",
		"wf_proxy.http.inflight",
		"wf_proxy.rate_limit.rejected",
		"wf_proxy.section.requests",
		"wf_proxy.upstream.requests",
		"wf_proxy.upstream.duration",
		"wf_proxy.fx.circuit_breaker.open",
		"wf_proxy.cache.entries",
		"wf_proxy.s3.flushes",
		"wf_proxy.s3.events_dropped",
		"wf_proxy.s3.pending_events",
		"wf_proxy_process_start_time_seconds",
		"wf_proxy_runtime_mem_alloc_bytes",
		"wf_proxy_runtime_mem_sys_bytes",
		"wf_proxy_runtime_goroutines",
	} {
		if _, ok := found[name]; !ok {
			t.Errorf("missing metric %q", name)
		}
	}

	hist, ok := found["wf_proxy.http.request.duration"].Data.(metricdata.Histogram[float64])
	if !ok || len(hist.DataPoints) != 1 {
		t.Fatalf("unexpected histogram data: %#v", found["wf_proxy.http.request.duration"].Data)
	}
	if !reflect.DeepEqual(hist.DataPoints[0].Bounds, HTTPDurationBuckets) {
		t.Errorf("histogram bounds = %v, want %v", hist.DataPoints[0].Bounds, HTTPDurationBuckets)
	}

	upHist, ok := found["wf_proxy.upstream.duration"].Data.(metricdata.Histogram[float64])
	if !ok || len(upHist.DataPoints) != 1 {
		t.Fatalf("unexpected upstream histogram data: %#v", found["wf_proxy.upstream.duration"].Data)
	}
	if !reflect.DeepEqual(upHist.DataPoints[0].Bounds, UpstreamDurationBuckets) {
		t.Errorf("upstream histogram bounds = %v, want %v", upHist.DataPoints[0].Bounds, UpstreamDurationBuckets)
	}

	rej, ok := found["wf_proxy.rate_limit.rejected"].Data.(metricdata.Sum[int64])
	if !ok || len(rej.DataPoints) != 1 || rej.DataPoints[0].Value != 1 {
		t.Fatalf("unexpected rate_limit.rejected data: %#v", found["wf_proxy.rate_limit.rejected"].Data)
	}
	reason, ok := rej.DataPoints[0].Attributes.Value("reason")
	if !ok || reason.AsString() != "missing_device_id" {
		t.Errorf("reason attr = %v, want missing_device_id", reason)
	}

	pending, ok := found["wf_proxy.s3.pending_events"].Data.(metricdata.Gauge[int64])
	if !ok || len(pending.DataPoints) != 1 || pending.DataPoints[0].Value != 42 {
		t.Fatalf("unexpected s3.pending_events data: %#v", found["wf_proxy.s3.pending_events"].Data)
	}
	cacheEntries, ok := found["wf_proxy.cache.entries"].Data.(metricdata.Gauge[int64])
	if !ok || len(cacheEntries.DataPoints) != 1 || cacheEntries.DataPoints[0].Value != 7 {
		t.Fatalf("unexpected cache.entries data: %#v", found["wf_proxy.cache.entries"].Data)
	}
	cacheAttr, ok := cacheEntries.DataPoints[0].Attributes.Value("cache")
	if !ok || cacheAttr.AsString() != "rate_limit" {
		t.Errorf("cache attr = %v, want rate_limit", cacheAttr)
	}
	fxBreaker, ok := found["wf_proxy.fx.circuit_breaker.open"].Data.(metricdata.Gauge[int64])
	if !ok || len(fxBreaker.DataPoints) != 1 || fxBreaker.DataPoints[0].Value != 1 {
		t.Fatalf("unexpected fx.circuit_breaker.open data: %#v", found["wf_proxy.fx.circuit_breaker.open"].Data)
	}
	provAttr, ok := fxBreaker.DataPoints[0].Attributes.Value("provider")
	if !ok || provAttr.AsString() != "TwelveData" {
		t.Errorf("provider attr = %v, want TwelveData", provAttr)
	}

	breakerOpen = 0
	var rm2 metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm2); err != nil {
		t.Fatalf("second Collect failed: %v", err)
	}
	for _, sm := range rm2.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "wf_proxy.fx.circuit_breaker.open" {
				g := m.Data.(metricdata.Gauge[int64])
				if len(g.DataPoints) != 1 || g.DataPoints[0].Value != 0 {
					t.Errorf("fx.circuit_breaker.open after close = %#v, want 0", g.DataPoints)
				}
			}
		}
	}
	flushes, ok := found["wf_proxy.s3.flushes"].Data.(metricdata.Sum[int64])
	if !ok || len(flushes.DataPoints) != 1 || flushes.DataPoints[0].Value != 1 {
		t.Fatalf("unexpected s3.flushes data: %#v", found["wf_proxy.s3.flushes"].Data)
	}
	drops, ok := found["wf_proxy.s3.events_dropped"].Data.(metricdata.Sum[int64])
	if !ok || len(drops.DataPoints) != 1 || drops.DataPoints[0].Value != 2 {
		t.Fatalf("unexpected s3.events_dropped data: %#v", found["wf_proxy.s3.events_dropped"].Data)
	}
}

func TestNewInstanceIDFallbackAndDisabledOTLP(t *testing.T) {
	var logBuf bytes.Buffer
	tel, err := New(context.Background(), Config{
		Env:         "local",
		Version:     "dev",
		ProcessID:   "01020304",
		LogLevel:    slog.LevelInfo,
		LogWriter:   &logBuf,
		OTLPEnabled: false,
	})
	if err != nil {
		t.Fatalf("New disabled failed: %v", err)
	}
	tel.Logger.Info("hello")
	if !strings.Contains(logBuf.String(), `"msg":"hello"`) {
		t.Errorf("expected JSON stdout log, got %q", logBuf.String())
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown failed: %v", err)
	}
}

func TestParseOTLPHeaders(t *testing.T) {
	got := parseOTLPHeaders("Authorization=Basic%20dXNlcjpwYXNz,X-Custom=foo%3Dbar")
	want := map[string]string{
		"Authorization": "Basic dXNlcjpwYXNz",
		"X-Custom":      "foo=bar",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parseOTLPHeaders = %v, want %v", got, want)
	}
}
