package telemetry

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/url"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/bridges/otelslog"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/metric"
	sdklog "go.opentelemetry.io/otel/sdk/log"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

const (
	serviceName          = "wf-proxy"
	metricExportInterval = 60 * time.Second
)

var (
	// HTTPDurationBuckets are the explicit histogram boundaries (seconds) for HTTP request latency.
	HTTPDurationBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2, 4, 6}
	// UpstreamDurationBuckets are the explicit histogram boundaries (seconds) for upstream calls.
	UpstreamDurationBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 3.5, 5.5}
)

// Config configures OTel metrics, logs, and resource attributes.
type Config struct {
	Env          string
	Version      string
	PodName      string
	ProcessID    string
	LogLevel     slog.Level
	LogWriter    io.Writer
	OTELEndpoint string
	OTELHeaders  string
	OTLPEnabled  bool

	// Optional overrides for unit tests.
	MetricReader sdkmetric.Reader
	LogProcessor sdklog.Processor
}

// Telemetry holds the configured slog logger and OTel providers/instruments.
type Telemetry struct {
	Logger *slog.Logger

	meterProvider  *sdkmetric.MeterProvider
	loggerProvider *sdklog.LoggerProvider

	httpRequests      metric.Int64Counter
	httpDuration      metric.Float64Histogram
	httpInflight      metric.Int64UpDownCounter
	rateLimitRejected metric.Int64Counter
	sectionRequests   metric.Int64Counter
	upstreamRequests  metric.Int64Counter
	upstreamDuration  metric.Float64Histogram
	s3Flushes         metric.Int64Counter
	s3EventsDropped   metric.Int64Counter
	s3PendingSource   atomic.Pointer[func() int64]
	cacheMu           sync.RWMutex
	cacheSources      map[string]func() int64
	fxBreakerSources  map[string]func() int64
}

// New initializes Service Telemetry (metrics and operational logs only, no traces).
func New(ctx context.Context, cfg Config) (*Telemetry, error) {
	instanceID := cfg.PodName
	if instanceID == "" {
		instanceID = cfg.ProcessID
	}
	res := resource.NewSchemaless(
		attribute.String("service.name", serviceName),
		attribute.String("deployment.environment.name", cfg.Env),
		attribute.String("service.instance.id", instanceID),
		attribute.String("service.version", cfg.Version),
	)

	logWriter := cfg.LogWriter
	if logWriter == nil {
		logWriter = os.Stdout
	}
	stdoutHandler := slog.NewJSONHandler(logWriter, &slog.HandlerOptions{Level: cfg.LogLevel})

	var (
		meterProvider  *sdkmetric.MeterProvider
		loggerProvider *sdklog.LoggerProvider
		logger         *slog.Logger
	)

	reader := cfg.MetricReader
	if reader == nil && cfg.OTLPEnabled {
		endpoint := strings.TrimRight(cfg.OTELEndpoint, "/")
		exp, err := otlpmetrichttp.New(ctx,
			otlpmetrichttp.WithEndpointURL(endpoint+"/v1/metrics"),
			otlpmetrichttp.WithHeaders(parseOTLPHeaders(cfg.OTELHeaders)),
		)
		if err != nil {
			return nil, err
		}
		reader = sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(metricExportInterval))
	}
	if reader != nil {
		meterProvider = sdkmetric.NewMeterProvider(
			sdkmetric.WithResource(res),
			sdkmetric.WithReader(reader),
			sdkmetric.WithView(
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "wf_proxy.http.request.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: HTTPDurationBuckets}},
				),
				sdkmetric.NewView(
					sdkmetric.Instrument{Name: "wf_proxy.upstream.duration", Kind: sdkmetric.InstrumentKindHistogram},
					sdkmetric.Stream{Aggregation: sdkmetric.AggregationExplicitBucketHistogram{Boundaries: UpstreamDurationBuckets}},
				),
			),
		)
	}

	logProc := cfg.LogProcessor
	if logProc == nil && cfg.OTLPEnabled {
		endpoint := strings.TrimRight(cfg.OTELEndpoint, "/")
		exp, err := otlploghttp.New(ctx,
			otlploghttp.WithEndpointURL(endpoint+"/v1/logs"),
			otlploghttp.WithHeaders(parseOTLPHeaders(cfg.OTELHeaders)),
		)
		if err != nil {
			if meterProvider != nil {
				_ = meterProvider.Shutdown(ctx)
			}
			return nil, err
		}
		logProc = sdklog.NewBatchProcessor(exp)
	}
	if logProc != nil {
		loggerProvider = sdklog.NewLoggerProvider(
			sdklog.WithResource(res),
			sdklog.WithProcessor(logProc),
		)
		otelHandler := otelslog.NewHandler(serviceName, otelslog.WithLoggerProvider(loggerProvider))
		logger = slog.New(slog.NewMultiHandler(stdoutHandler, otelHandler))
	} else {
		logger = slog.New(stdoutHandler)
	}

	t := &Telemetry{
		Logger:         logger,
		meterProvider:  meterProvider,
		loggerProvider: loggerProvider,
	}

	if meterProvider != nil {
		meter := meterProvider.Meter(serviceName)
		if err := t.initInstruments(meter); err != nil {
			_ = t.Shutdown(ctx)
			return nil, err
		}
	}

	return t, nil
}

func (t *Telemetry) initInstruments(meter metric.Meter) error {
	var err error
	if t.httpRequests, err = meter.Int64Counter("wf_proxy.http.requests", metric.WithUnit("{request}")); err != nil {
		return err
	}
	if t.httpDuration, err = meter.Float64Histogram("wf_proxy.http.request.duration", metric.WithUnit("s")); err != nil {
		return err
	}
	if t.httpInflight, err = meter.Int64UpDownCounter("wf_proxy.http.inflight", metric.WithUnit("{request}")); err != nil {
		return err
	}
	if t.rateLimitRejected, err = meter.Int64Counter("wf_proxy.rate_limit.rejected", metric.WithUnit("{request}")); err != nil {
		return err
	}
	if t.sectionRequests, err = meter.Int64Counter("wf_proxy.section.requests", metric.WithUnit("{request}")); err != nil {
		return err
	}
	if t.upstreamRequests, err = meter.Int64Counter("wf_proxy.upstream.requests", metric.WithUnit("{request}")); err != nil {
		return err
	}
	if t.upstreamDuration, err = meter.Float64Histogram("wf_proxy.upstream.duration", metric.WithUnit("s")); err != nil {
		return err
	}
	if t.s3Flushes, err = meter.Int64Counter("wf_proxy.s3.flushes", metric.WithUnit("{flush}")); err != nil {
		return err
	}
	if t.s3EventsDropped, err = meter.Int64Counter("wf_proxy.s3.events_dropped", metric.WithUnit("{event}")); err != nil {
		return err
	}
	s3PendingGauge, err := meter.Int64ObservableGauge("wf_proxy.s3.pending_events", metric.WithUnit("{event}"))
	if err != nil {
		return err
	}
	cacheEntriesGauge, err := meter.Int64ObservableGauge("wf_proxy.cache.entries", metric.WithUnit("{entry}"))
	if err != nil {
		return err
	}
	fxBreakerGauge, err := meter.Int64ObservableGauge("wf_proxy.fx.circuit_breaker.open")
	if err != nil {
		return err
	}

	startTime := float64(time.Now().UnixNano()) / 1e9
	startGauge, err := meter.Float64ObservableGauge("wf_proxy_process_start_time_seconds", metric.WithUnit("s"))
	if err != nil {
		return err
	}
	allocGauge, err := meter.Int64ObservableGauge("wf_proxy_runtime_mem_alloc_bytes", metric.WithUnit("By"))
	if err != nil {
		return err
	}
	sysGauge, err := meter.Int64ObservableGauge("wf_proxy_runtime_mem_sys_bytes", metric.WithUnit("By"))
	if err != nil {
		return err
	}
	goroutinesGauge, err := meter.Int64ObservableGauge("wf_proxy_runtime_goroutines")
	if err != nil {
		return err
	}

	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		o.ObserveFloat64(startGauge, startTime)
		o.ObserveInt64(allocGauge, int64(ms.Alloc))
		o.ObserveInt64(sysGauge, int64(ms.Sys))
		o.ObserveInt64(goroutinesGauge, int64(runtime.NumGoroutine()))
		if fn := t.s3PendingSource.Load(); fn != nil {
			o.ObserveInt64(s3PendingGauge, (*fn)())
		} else {
			o.ObserveInt64(s3PendingGauge, 0)
		}
		type namedSource struct {
			name string
			fn   func() int64
		}
		t.cacheMu.RLock()
		sources := make([]namedSource, 0, len(t.cacheSources))
		for name, fn := range t.cacheSources {
			sources = append(sources, namedSource{name: name, fn: fn})
		}
		breakerSources := make([]namedSource, 0, len(t.fxBreakerSources))
		for name, fn := range t.fxBreakerSources {
			breakerSources = append(breakerSources, namedSource{name: name, fn: fn})
		}
		t.cacheMu.RUnlock()
		for _, s := range sources {
			o.ObserveInt64(cacheEntriesGauge, s.fn(), metric.WithAttributes(attribute.String("cache", s.name)))
		}
		for _, s := range breakerSources {
			o.ObserveInt64(fxBreakerGauge, s.fn(), metric.WithAttributes(attribute.String("provider", s.name)))
		}
		return nil
	}, startGauge, allocGauge, sysGauge, goroutinesGauge, s3PendingGauge, cacheEntriesGauge, fxBreakerGauge)
	return err
}

// IncHTTPInflight adjusts the in-flight HTTP request gauge.
func (t *Telemetry) IncHTTPInflight(ctx context.Context, delta int64) {
	if t == nil || t.httpInflight == nil {
		return
	}
	t.httpInflight.Add(ctx, delta)
}

// RecordHTTPRequest records request count and duration for a normalized route.
func (t *Telemetry) RecordHTTPRequest(ctx context.Context, route, statusCode string, duration time.Duration) {
	if t == nil || t.httpRequests == nil {
		return
	}
	routeAttr := attribute.String("route", route)
	t.httpRequests.Add(ctx, 1, metric.WithAttributes(routeAttr, attribute.String("status_code", statusCode)))
	t.httpDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(routeAttr))
}

// RecordRateLimitRejected increments wf_proxy.rate_limit.rejected with the given reason.
func (t *Telemetry) RecordRateLimitRejected(ctx context.Context, reason string) {
	if t == nil || t.rateLimitRejected == nil {
		return
	}
	t.rateLimitRejected.Add(ctx, 1, metric.WithAttributes(attribute.String("reason", reason)))
}

// RecordSectionRequest increments wf_proxy.section.requests for section and source.
func (t *Telemetry) RecordSectionRequest(ctx context.Context, section, source string) {
	if t == nil || t.sectionRequests == nil {
		return
	}
	t.sectionRequests.Add(ctx, 1, metric.WithAttributes(
		attribute.String("section", section),
		attribute.String("source", source),
	))
}

// RecordUpstreamCall records wf_proxy.upstream.requests and wf_proxy.upstream.duration.
func (t *Telemetry) RecordUpstreamCall(ctx context.Context, provider, outcome string, duration time.Duration) {
	if t == nil || t.upstreamRequests == nil {
		return
	}
	provAttr := attribute.String("provider", provider)
	t.upstreamRequests.Add(ctx, 1, metric.WithAttributes(provAttr, attribute.String("outcome", outcome)))
	t.upstreamDuration.Record(ctx, duration.Seconds(), metric.WithAttributes(provAttr))
}

// RecordS3Flush increments wf_proxy.s3.flushes with status "ok" or "error".
func (t *Telemetry) RecordS3Flush(ctx context.Context, status string) {
	if t == nil || t.s3Flushes == nil {
		return
	}
	t.s3Flushes.Add(ctx, 1, metric.WithAttributes(attribute.String("status", status)))
}

// RecordS3EventsDropped increments wf_proxy.s3.events_dropped by count for reason.
func (t *Telemetry) RecordS3EventsDropped(ctx context.Context, reason string, count int64) {
	if t == nil || t.s3EventsDropped == nil || count <= 0 {
		return
	}
	t.s3EventsDropped.Add(ctx, count, metric.WithAttributes(attribute.String("reason", reason)))
}

// SetS3PendingEventsSource registers the callback reported by wf_proxy.s3.pending_events.
func (t *Telemetry) SetS3PendingEventsSource(fn func() int64) {
	if t == nil {
		return
	}
	if fn == nil {
		t.s3PendingSource.Store(nil)
		return
	}
	t.s3PendingSource.Store(&fn)
}

// SetCacheEntriesSource registers the callback reported by wf_proxy.cache.entries{cache=<name>}.
func (t *Telemetry) SetCacheEntriesSource(cache string, fn func() int64) {
	if t == nil {
		return
	}
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	if fn == nil {
		delete(t.cacheSources, cache)
		return
	}
	if t.cacheSources == nil {
		t.cacheSources = make(map[string]func() int64)
	}
	t.cacheSources[cache] = fn
}

// SetFXCircuitBreakerSource registers the callback reported by wf_proxy.fx.circuit_breaker.open{provider=<name>}.
func (t *Telemetry) SetFXCircuitBreakerSource(provider string, fn func() int64) {
	if t == nil {
		return
	}
	t.cacheMu.Lock()
	defer t.cacheMu.Unlock()
	if fn == nil {
		delete(t.fxBreakerSources, provider)
		return
	}
	if t.fxBreakerSources == nil {
		t.fxBreakerSources = make(map[string]func() int64)
	}
	t.fxBreakerSources[provider] = fn
}

// Shutdown flushes and shuts down OTel MeterProvider and LoggerProvider.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil {
		return nil
	}
	var errs []error
	if t.meterProvider != nil {
		if err := t.meterProvider.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	if t.loggerProvider != nil {
		if err := t.loggerProvider.Shutdown(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func parseOTLPHeaders(raw string) map[string]string {
	if raw == "" {
		return nil
	}
	headers := make(map[string]string)
	for part := range strings.SplitSeq(raw, ",") {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if unescaped, err := url.QueryUnescape(v); err == nil {
			v = unescaped
		}
		if k != "" {
			headers[k] = v
		}
	}
	return headers
}
