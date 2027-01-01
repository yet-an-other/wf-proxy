package httpapi

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yet-an-other/wf-proxy/internal/events"
)

type capturePutter struct {
	mu      sync.Mutex
	objects [][]byte
}

func (c *capturePutter) PutObject(_ context.Context, _ string, body []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := make([]byte, len(body))
	copy(cp, body)
	c.objects = append(c.objects, cp)
	return nil
}

func (c *capturePutter) decodeAll(t *testing.T) []map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []map[string]any
	for _, obj := range c.objects {
		gr, err := gzip.NewReader(bytes.NewReader(obj))
		if err != nil {
			t.Fatalf("gzip open failed: %v", err)
		}
		raw, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil {
			t.Fatalf("gzip read failed: %v", err)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if line == "" {
				continue
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(line), &m); err != nil {
				t.Fatalf("invalid event JSON %q: %v", line, err)
			}
			out = append(out, m)
		}
	}
	return out
}

func TestEventEmissionScopeAndPanicAfterValidation(t *testing.T) {
	putter := &capturePutter{}
	sink := events.NewSink(events.SinkConfig{
		Putter:        putter,
		ProcessID:     "aabbccdd",
		Logger:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		FlushInterval: time.Hour,
	})
	sink.Start()

	h := New(Config{
		Version:     "test-1.0",
		ProcessID:   "aabbccdd",
		RefInterval: 15,
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
		EventSink:   sink,
		Location:    stubLocationResolver{},
	})

	// Skipped endpoints / statuses: 400, 404, 405, health probes.
	skipped := []struct {
		method string
		path   string
		want   int
	}{
		{http.MethodGet, "/watch-api/v2/YAFace", http.StatusBadRequest},
		{http.MethodGet, "/watch-api/v2/YAFace?did=d1&lat=999&lon=0", http.StatusBadRequest},
		{http.MethodPost, "/watch-api/v2/YAFace?did=d1", http.StatusMethodNotAllowed},
		{http.MethodGet, "/does-not-exist", http.StatusNotFound},
		{http.MethodGet, "/health/live", http.StatusOK},
		{http.MethodGet, "/health/ready", http.StatusOK},
		{http.MethodGet, "/watch-api/health", http.StatusOK},
	}
	for _, tc := range skipped {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != tc.want {
			t.Fatalf("%s %s status = %d, want %d", tc.method, tc.path, rec.Code, tc.want)
		}
	}

	// Emitted: handled 200 with coordinates rounded only in the event.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace?did=d1&an=twf&lat=52.52437&lon=13.40495&wp=DarkSky&bc=usd&tc=eur", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("YAFace 200 status = %d, want 200", rec.Code)
	}

	// Emitted: recovered panic after validation (500).
	h.handleYAFace = func(w http.ResponseWriter, r *http.Request, requestID string, start time.Time, evSlot **events.WatchUsageEvent) {
		q, errDesc := parseWatchQuery(r.URL.RawQuery)
		if errDesc != "" {
			t.Fatalf("unexpected validation error: %s", errDesc)
		}
		*evSlot = buildBaseEvent(q, requestID, start)
		panic("boom after validation")
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace?did=d2", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("panic status = %d, want 500", rec.Code)
	}

	sink.Shutdown(context.Background())

	evs := putter.decodeAll(t)
	if len(evs) != 2 {
		t.Fatalf("emitted %d events, want 2: %v", len(evs), evs)
	}

	ev0 := evs[0]
	if ev0["device_id"] != "d1" || ev0["app_name"] != "twf" || ev0["http_status"] != float64(200) {
		t.Errorf("unexpected ev0: %v", ev0)
	}
	if ev0["lat"] != 52.52 || ev0["lon"] != 13.4 {
		t.Errorf("expected rounded coords 52.52/13.4, got %v/%v", ev0["lat"], ev0["lon"])
	}
	if ev0["weather_provider_requested"] != "DarkSky" || ev0["base_currency"] != "USD" || ev0["target_currency"] != "EUR" {
		t.Errorf("unexpected wp/currency fields: %v", ev0)
	}
	if ev0["location_source"] != "remote" || ev0["weather_source"] != "error" || ev0["exchange_source"] != "error" {
		t.Errorf("unexpected source fields on event: %v", ev0)
	}
	if ev0["location_display_name"] != "Berlin, Germany" || ev0["locality_name"] != "Berlin" || ev0["country_name"] != "Germany" || ev0["country_code"] != "DEU" {
		t.Errorf("unexpected location fields on event: %v", ev0)
	}

	ev1 := evs[1]
	if ev1["device_id"] != "d2" || ev1["http_status"] != float64(500) {
		t.Errorf("unexpected panic event ev1: %v", ev1)
	}
}

func TestEventIndependentQueryFields(t *testing.T) {
	for _, tc := range []struct {
		query                  string
		lat, lon, base, target any
		invalidPair            bool
	}{
		{"lat=52.524&bc=usd&tc=xx", 52.52, nil, "USD", "xx", true},
		{"lon=-13.406&bc=+xY+&tc=+eur+", nil, -13.41, "xY", "EUR", true},
		{"lat=0&lon=&bc=usd", 0.0, nil, "USD", nil, false},
		{"lon=0&tc=eur", nil, 0.0, nil, "EUR", false},
	} {
		t.Run(tc.query, func(t *testing.T) {
			putter := &capturePutter{}
			sink := events.NewSink(events.SinkConfig{Putter: putter})
			sink.Start()
			h := New(Config{EventSink: sink})
			rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d&wp=OpenWeather&"+tc.query)
			sink.Shutdown(context.Background())
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			assertSectionStatus(t, root, "location", 0, 0, true)
			assertSectionStatus(t, root, "weather", 0, 0, true)
			if tc.invalidPair {
				assertSectionStatus(t, root, "exchange", -1, http.StatusBadRequest, false)
			} else {
				assertSectionStatus(t, root, "exchange", 0, 0, true)
			}
			evs := putter.decodeAll(t)
			if len(evs) != 1 {
				t.Fatalf("emitted %d events, want 1", len(evs))
			}
			ev := evs[0]
			if ev["request_id"] != root["requestId"] || ev["http_status"] != 200.0 || ev["lat"] != tc.lat ||
				ev["lon"] != tc.lon || ev["base_currency"] != tc.base || ev["target_currency"] != tc.target {
				t.Errorf("unexpected event: %v", ev)
			}
		})
	}
}
