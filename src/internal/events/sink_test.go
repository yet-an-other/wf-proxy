package events

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type putCall struct {
	key  string
	body []byte
}

type fakePutter struct {
	mu    sync.Mutex
	calls []putCall
	errFn func(ctx context.Context, callIdx int) error
}

func (f *fakePutter) PutObject(ctx context.Context, key string, body []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	idx := len(f.calls)
	cp := make([]byte, len(body))
	copy(cp, body)
	f.calls = append(f.calls, putCall{key: key, body: cp})
	if f.errFn != nil {
		return f.errFn(ctx, idx)
	}
	return nil
}

func (f *fakePutter) snapshot() []putCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]putCall, len(f.calls))
	copy(cp, f.calls)
	return cp
}

type fakeMetrics struct {
	mu      sync.Mutex
	flushes map[string]int64
	drops   map[string]int64
}

func newFakeMetrics() *fakeMetrics {
	return &fakeMetrics{
		flushes: make(map[string]int64),
		drops:   make(map[string]int64),
	}
}

func (m *fakeMetrics) RecordS3Flush(_ context.Context, status string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.flushes[status]++
}

func (m *fakeMetrics) RecordS3EventsDropped(_ context.Context, reason string, count int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.drops[reason] += count
}

func (m *fakeMetrics) getDrop(reason string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.drops[reason]
}

func (m *fakeMetrics) getFlush(status string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.flushes[status]
}

func gunzipLines(t *testing.T, compressed []byte) []map[string]any {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("gzip.NewReader failed: %v", err)
	}
	defer func() { _ = gr.Close() }()
	raw, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gzip read failed: %v", err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return nil
	}
	lines := strings.Split(trimmed, "\n")
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("invalid NDJSON line %q: %v", line, err)
		}
		out = append(out, obj)
	}
	return out
}

func TestWatchUsageEventAll33ExplicitKeysAndCoordRounding(t *testing.T) {
	lat := RoundCoord(52.52437)
	lon := RoundCoord(-0.004)
	if lat != 52.52 {
		t.Errorf("RoundCoord(52.52437) = %v, want 52.52", lat)
	}
	if lon != 0 {
		t.Errorf("RoundCoord(-0.004) = %v, want 0", lon)
	}

	ev := WatchUsageEvent{
		RequestID:      "deadbeef-00000001",
		RequestTime:    FormatRequestTime(time.Date(2026, 5, 1, 23, 59, 59, 123000000, time.UTC)),
		DeviceID:       "dev-1",
		Lat:            Float64Ptr(lat),
		Lon:            Float64Ptr(lon),
		HTTPStatus:     200,
		DurationMS:     42,
		LocationSource: SourceSkipped,
		WeatherSource:  SourceSkipped,
		ExchangeSource: SourceSkipped,
	}

	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("Marshal failed: %v", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatalf("Unmarshal failed: %v", err)
	}

	wantKeys := []string{
		"request_id", "request_time", "device_id",
		"app_name", "device_name", "face_version", "framework_version", "ciq_version",
		"lat", "lon",
		"location_display_name", "locality_name", "country_name", "country_code",
		"weather_provider_requested", "weather_provider", "icon",
		"temperature", "temperature_high", "temperature_low",
		"wind_speed", "precip_probability", "humidity", "pressure",
		"base_currency", "target_currency", "exchange_rate", "exchange_provider",
		"http_status", "duration_ms",
		"location_source", "weather_source", "exchange_source",
	}
	if len(obj) != len(wantKeys) {
		t.Fatalf("got %d JSON keys, want %d: %v", len(obj), len(wantKeys), obj)
	}
	for _, k := range wantKeys {
		if _, ok := obj[k]; !ok {
			t.Errorf("missing explicit key %q", k)
		}
	}
	if obj["app_name"] != nil || obj["temperature_high"] != nil || obj["exchange_rate"] != nil {
		t.Errorf("expected explicit nulls for optional fields, got %v", obj)
	}
}

func TestSinkUTCMidnightSplitAndGzip(t *testing.T) {
	putter := &fakePutter{}
	metrics := newFakeMetrics()
	now := time.Date(2026, 5, 2, 0, 1, 0, 0, time.UTC)

	sink := NewSink(SinkConfig{
		Putter:        putter,
		ProcessID:     "abcd1234",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:       metrics,
		Now:           func() time.Time { return now },
		FlushInterval: time.Hour,
		BatchSize:     100,
	})
	sink.Start()

	sink.Enqueue(WatchUsageEvent{
		RequestID:      "r1",
		RequestTime:    FormatRequestTime(time.Date(2026, 5, 1, 23, 59, 59, 0, time.UTC)),
		DeviceID:       "d1",
		HTTPStatus:     200,
		LocationSource: SourceSkipped,
		WeatherSource:  SourceSkipped,
		ExchangeSource: SourceSkipped,
	})
	sink.Enqueue(WatchUsageEvent{
		RequestID:      "r2",
		RequestTime:    FormatRequestTime(time.Date(2026, 5, 2, 0, 0, 1, 0, time.UTC)),
		DeviceID:       "d2",
		HTTPStatus:     200,
		LocationSource: SourceSkipped,
		WeatherSource:  SourceSkipped,
		ExchangeSource: SourceSkipped,
	})

	sink.Shutdown(context.Background())

	calls := putter.snapshot()
	if len(calls) != 2 {
		t.Fatalf("got %d uploads, want 2 (split by UTC date)", len(calls))
	}
	if !strings.HasPrefix(calls[0].key, "raw/dt=2026-05-01/") || !strings.Contains(calls[0].key, "-abcd1234-") || !strings.HasSuffix(calls[0].key, ".ndjson.gz") {
		t.Errorf("unexpected key[0]: %q", calls[0].key)
	}
	if !strings.HasPrefix(calls[1].key, "raw/dt=2026-05-02/") || !strings.HasSuffix(calls[1].key, ".ndjson.gz") {
		t.Errorf("unexpected key[1]: %q", calls[1].key)
	}

	day1 := gunzipLines(t, calls[0].body)
	day2 := gunzipLines(t, calls[1].body)
	if len(day1) != 1 || day1[0]["request_id"] != "r1" {
		t.Errorf("day1 = %v, want r1", day1)
	}
	if len(day2) != 1 || day2[0]["request_id"] != "r2" {
		t.Errorf("day2 = %v, want r2", day2)
	}
	if metrics.getFlush("ok") != 2 {
		t.Errorf("flushes ok = %d, want 2", metrics.getFlush("ok"))
	}
	if sink.PendingEvents() != 0 {
		t.Errorf("PendingEvents = %d, want 0", sink.PendingEvents())
	}
}

func TestSinkBackoffAndIdenticalKeyReuse(t *testing.T) {
	putter := &fakePutter{
		errFn: func(_ context.Context, callIdx int) error {
			if callIdx == 0 {
				return errors.New("s3 temporarily unavailable")
			}
			return nil
		},
	}
	metrics := newFakeMetrics()
	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)

	sink := NewSink(SinkConfig{
		Putter:        putter,
		ProcessID:     "abcd1234",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:       metrics,
		Now:           func() time.Time { return now },
		Jitter:        func(d time.Duration) time.Duration { return d },
		BatchSize:     1,
		FlushInterval: time.Hour,
		BaseBackoff:   10 * time.Millisecond,
		MaxBackoff:    100 * time.Millisecond,
	})
	sink.Start()

	if got := sink.backoff(1); got != 10*time.Millisecond {
		t.Errorf("backoff(1) = %v, want 10ms", got)
	}
	if got := sink.backoff(2); got != 20*time.Millisecond {
		t.Errorf("backoff(2) = %v, want 20ms", got)
	}
	if got := sink.backoff(10); got != 100*time.Millisecond {
		t.Errorf("backoff(10) = %v, want capped 100ms", got)
	}

	sink.Enqueue(WatchUsageEvent{
		RequestID:      "r1",
		RequestTime:    FormatRequestTime(now),
		DeviceID:       "d1",
		HTTPStatus:     200,
		LocationSource: SourceSkipped,
		WeatherSource:  SourceSkipped,
		ExchangeSource: SourceSkipped,
	})

	// Wait for initial failed flush and subsequent retry success.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(putter.snapshot()) >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	sink.Shutdown(context.Background())

	calls := putter.snapshot()
	if len(calls) != 2 {
		t.Fatalf("got %d put calls, want 2", len(calls))
	}
	if calls[0].key != calls[1].key {
		t.Errorf("retry changed S3 key: first=%q retry=%q", calls[0].key, calls[1].key)
	}
	if metrics.getFlush("error") != 1 || metrics.getFlush("ok") != 1 {
		t.Errorf("flushes error=%d ok=%d, want 1/1", metrics.getFlush("error"), metrics.getFlush("ok"))
	}
}

func TestSinkRetryQueueDropOldest(t *testing.T) {
	putter := &fakePutter{
		errFn: func(context.Context, int) error {
			return errors.New("s3 down")
		},
	}
	metrics := newFakeMetrics()
	now := time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)

	sink := NewSink(SinkConfig{
		Putter:        putter,
		ProcessID:     "abcd1234",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:       metrics,
		Now:           func() time.Time { return now },
		Jitter:        func(d time.Duration) time.Duration { return d },
		BatchSize:     2,
		RetryQueueCap: 4,
		FlushInterval: time.Hour,
		BaseBackoff:   time.Hour, // stay queued until shutdown
		MaxBackoff:    time.Hour,
	})
	sink.Start()

	// 3 batches of 2 = 6 events against cap 4 => oldest batch (2 events) dropped.
	for i := range 6 {
		sink.Enqueue(WatchUsageEvent{
			RequestID:      string(rune('a' + i)),
			RequestTime:    FormatRequestTime(now),
			DeviceID:       "d1",
			HTTPStatus:     200,
			LocationSource: SourceSkipped,
			WeatherSource:  SourceSkipped,
			ExchangeSource: SourceSkipped,
		})
	}

	// Cancel shutdown immediately so pending 4 events drop as shutdown_timeout.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if metrics.getDrop(DropRetryQueueFull) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sink.Shutdown(ctx)

	if got := metrics.getDrop(DropRetryQueueFull); got != 2 {
		t.Errorf("retry_queue_full drops = %d, want 2", got)
	}
	if got := metrics.getDrop(DropShutdown); got != 4 {
		t.Errorf("shutdown_timeout drops = %d, want 4", got)
	}
}

func TestSinkShutdownDeadline(t *testing.T) {
	const budget = 30 * time.Millisecond
	for _, tc := range []struct {
		name      string
		batchSize int
		blockAt   int
		finishIn  time.Duration
		wantDrops int64
	}{
		{"in-flight upload and queued event", 1, 0, time.Minute, 2},
		{"in-flight retry and queued event", 1, 1, time.Minute, 2},
		{"final flush", 3, 0, time.Minute, 2},
		{"graceful drain", 1, 0, time.Millisecond, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := make(chan struct{})
				putter := &fakePutter{errFn: func(ctx context.Context, idx int) error {
					if idx < tc.blockAt {
						return errors.New("temporary failure")
					}
					if idx == tc.blockAt {
						close(started)
					}
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(tc.finishIn):
						return nil
					}
				}}
				metrics := newFakeMetrics()
				sink := NewSink(SinkConfig{
					Putter:        putter,
					Metrics:       metrics,
					BatchSize:     tc.batchSize,
					RetryQueueCap: 1,
					Jitter:        func(time.Duration) time.Duration { return 0 },
				})
				sink.Start()
				sink.Enqueue(WatchUsageEvent{RequestID: "1"})
				if tc.batchSize == 1 {
					<-started
				}
				sink.Enqueue(WatchUsageEvent{RequestID: "2"})

				start := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), budget)
				defer cancel()
				sink.Shutdown(ctx)
				if elapsed := time.Since(start); elapsed > budget || tc.wantDrops > 0 && elapsed < budget {
					t.Errorf("Shutdown took %v, budget %v", elapsed, budget)
				}
				select {
				case <-sink.done:
				default:
					t.Fatal("Shutdown returned before the worker exited")
				}
				if got := metrics.getDrop(DropShutdown); got != tc.wantDrops {
					t.Errorf("shutdown_timeout drops = %d, want %d", got, tc.wantDrops)
				}
				if tc.wantDrops > 0 {
					if got := len(putter.snapshot()); got != tc.blockAt+1 {
						t.Errorf("PutObject calls = %d, want %d", got, tc.blockAt+1)
					}
				} else if got := metrics.getFlush("ok"); got != 2 {
					t.Errorf("successful uploads = %d, want 2", got)
				}
				if got := sink.PendingEvents(); got != 0 {
					t.Errorf("PendingEvents = %d, want 0", got)
				}
			})
		})
	}
}

func TestSinkChannelFullDrop(t *testing.T) {
	metrics := newFakeMetrics()
	sink := NewSink(SinkConfig{
		Putter:     &fakePutter{},
		ProcessID:  "abcd1234",
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Metrics:    metrics,
		ChannelCap: 1,
	})
	// Intentionally do not call Start yet so the channel fills immediately.
	sink.Enqueue(WatchUsageEvent{RequestID: "1"})
	sink.Enqueue(WatchUsageEvent{RequestID: "2"})

	if got := metrics.getDrop(DropChannelFull); got != 1 {
		t.Errorf("channel_full drops = %d, want 1", got)
	}
	if got := sink.PendingEvents(); got != 1 {
		t.Errorf("PendingEvents = %d, want 1", got)
	}
}

func TestS3PutterAdapterAgainstHTTPTestServer(t *testing.T) {
	var (
		gotMethod          string
		gotPath            string
		gotContentEncoding string
		gotContentType     string
		gotBody            []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotContentEncoding = r.Header.Get("Content-Encoding")
		gotContentType = r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	putter := NewS3Putter(S3Config{
		Bucket:          "ib.wf-proxy-events-test",
		Region:          "eu-central-1",
		AccessKeyID:     "AKIAEXAMPLE",
		SecretAccessKey: "SECRETEXAMPLE",
		Endpoint:        srv.URL,
	})

	payload, err := encodeNDJSONGzip([]WatchUsageEvent{{
		RequestID:      "r1",
		RequestTime:    FormatRequestTime(time.Date(2026, 5, 2, 12, 0, 0, 0, time.UTC)),
		DeviceID:       "d1",
		HTTPStatus:     200,
		LocationSource: SourceSkipped,
		WeatherSource:  SourceSkipped,
		ExchangeSource: SourceSkipped,
	}})
	if err != nil {
		t.Fatalf("encode failed: %v", err)
	}

	key := "raw/dt=2026-05-02/123456-abcd1234-1.ndjson.gz"
	if err := putter.PutObject(context.Background(), key, payload); err != nil {
		t.Fatalf("PutObject failed: %v", err)
	}

	if gotMethod != http.MethodPut {
		t.Errorf("method = %q, want PUT", gotMethod)
	}
	wantPath := "/ib.wf-proxy-events-test/" + key
	if gotPath != wantPath {
		t.Errorf("path = %q, want %q", gotPath, wantPath)
	}
	if gotContentEncoding != "gzip" {
		t.Errorf("Content-Encoding = %q, want gzip", gotContentEncoding)
	}
	if gotContentType != "application/x-ndjson" {
		t.Errorf("Content-Type = %q, want application/x-ndjson", gotContentType)
	}
	if !slices.Equal(gotBody, payload) {
		t.Errorf("body mismatch: got %d bytes, want %d bytes", len(gotBody), len(payload))
	}
}
