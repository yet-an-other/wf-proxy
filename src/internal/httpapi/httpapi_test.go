package httpapi

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/yet-an-other/wf-proxy/internal/events"
)

var requestIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{8}$`)

func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	return New(Config{
		Version: "test-1.0",
		Logger:  slog.New(slog.NewJSONHandler(io.Discard, nil)),
	})
}

func assertNoForbiddenHeaders(t *testing.T, h http.Header) {
	t.Helper()
	for _, name := range []string{
		"Access-Control-Allow-Origin",
		"api-supported-versions",
		"api-deprecated-versions",
	} {
		if got := h.Get(name); got != "" {
			t.Errorf("unexpected header %q: %q", name, got)
		}
	}
}

func assertStubErrorStatus(t *testing.T, raw map[string]any, section string) {
	t.Helper()
	sec, ok := raw[section].(map[string]any)
	if !ok {
		t.Fatalf("%s: expected object, got %T", section, raw[section])
	}
	status, ok := sec["status"].(map[string]any)
	if !ok {
		t.Fatalf("%s.status: expected object, got %T", section, sec["status"])
	}
	wantKeys := map[string]bool{
		"statusCode":       true,
		"errorDescription": true,
		"errorCode":        true,
	}
	if len(status) != len(wantKeys) {
		t.Errorf("%s.status: got keys %v, want %v (stale/cacheAgeSeconds must be omitted)", section, status, wantKeys)
	}
	if status["statusCode"] != float64(-1) {
		t.Errorf("%s.status.statusCode = %#v, want -1", section, status["statusCode"])
	}
	if status["errorDescription"] != "Not Implemented" {
		t.Errorf("%s.status.errorDescription = %#v, want %q", section, status["errorDescription"], "Not Implemented")
	}
	if status["errorCode"] != float64(501) {
		t.Errorf("%s.status.errorCode = %#v, want 501", section, status["errorCode"])
	}
}

func TestYAFaceStubAliases(t *testing.T) {
	h := newTestHandler(t)
	paths := []string{
		"/watch-api/v2/YAFace",
		"/watch-api/v2/YAFace/",
		"/watch-api/v2/yaface",
		"/watch-api/v2.0/yaface/",
		"/WATCH-API/V2.0/YAFACE",
	}

	var prevID string
	for _, p := range paths {
		t.Run(p, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, p+"?did=test-device&lat=52.52&lon=13.405&wp=OpenWeather&bc=USD&tc=EUR", nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Errorf("Content-Type = %q, want %q", ct, "application/json; charset=utf-8")
			}
			assertNoForbiddenHeaders(t, rec.Header())

			var root map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil {
				t.Fatalf("invalid JSON: %v; body = %s", err, rec.Body.String())
			}

			wantTopKeys := map[string]bool{
				"requestId":     true,
				"serverVersion": true,
				"ref-interval":  true,
				"location":      true,
				"weather":       true,
				"exchange":      true,
			}
			gotTopKeys := make(map[string]bool, len(root))
			for k := range root {
				gotTopKeys[k] = true
			}
			if !reflect.DeepEqual(gotTopKeys, wantTopKeys) {
				t.Fatalf("top keys = %v, want %v", gotTopKeys, wantTopKeys)
			}

			reqID, ok := root["requestId"].(string)
			if !ok || !requestIDPattern.MatchString(reqID) {
				t.Errorf("requestId = %#v, want 8hex-8hex", root["requestId"])
			}
			if reqID == prevID {
				t.Errorf("requestId did not increment: %q", reqID)
			}
			prevID = reqID

			if root["serverVersion"] != "test-1.0" {
				t.Errorf("serverVersion = %#v, want %q", root["serverVersion"], "test-1.0")
			}
			if root["ref-interval"] != float64(15) {
				t.Errorf("ref-interval = %#v, want 15", root["ref-interval"])
			}

			// Location: explicit null cityName, empty strings for localityName/countryName/countryCode, no leaked requestId.
			loc := root["location"].(map[string]any)
			wantLoc := map[string]any{
				"cityName":     nil,
				"localityName": "",
				"countryName":  "",
				"countryCode":  "",
			}
			if len(loc) != len(wantLoc)+1 {
				t.Errorf("location keys = %v (leaked or missing keys)", loc)
			}
			for k, want := range wantLoc {
				got, exists := loc[k]
				if !exists {
					t.Errorf("location missing required key %q", k)
				} else if got != want {
					t.Errorf("location.%s = %#v, want %#v", k, got, want)
				}
			}
			if _, leaked := loc["requestId"]; leaked {
				t.Errorf("location leaked requestId")
			}
			assertStubErrorStatus(t, root, "location")

			// Weather: explicit nulls and zeros, no leaked requestId.
			weather := root["weather"].(map[string]any)
			wantWeather := map[string]any{
				"weatherProvider":   nil,
				"icon":              nil,
				"precipProbability": float64(0),
				"temperature":       float64(0),
				"temperatureHigh":   nil,
				"temperatureLow":    nil,
				"windSpeed":         float64(0),
				"humidity":          float64(0),
				"pressure":          float64(0),
			}
			if len(weather) != len(wantWeather)+1 {
				t.Errorf("weather keys = %v (leaked or missing keys)", weather)
			}
			for k, want := range wantWeather {
				got, exists := weather[k]
				if !exists {
					t.Errorf("weather missing required key %q", k)
				} else if got != want {
					t.Errorf("weather.%s = %#v, want %#v", k, got, want)
				}
			}
			if _, leaked := weather["requestId"]; leaked {
				t.Errorf("weather leaked requestId")
			}
			assertStubErrorStatus(t, root, "weather")

			// Exchange: 0 (never null), no leaked requestId or remoteSource.
			exch := root["exchange"].(map[string]any)
			if len(exch) != 2 {
				t.Errorf("exchange keys = %v (leaked or missing keys)", exch)
			}
			if got, exists := exch["exchangeRate"]; !exists || got != float64(0) {
				t.Errorf("exchange.exchangeRate = %#v (exists=%v), want 0", got, exists)
			}
			if _, leaked := exch["requestId"]; leaked {
				t.Errorf("exchange leaked requestId")
			}
			if _, leaked := exch["remoteSource"]; leaked {
				t.Errorf("exchange leaked remoteSource")
			}
			assertStubErrorStatus(t, root, "exchange")
		})
	}
}

func TestYAFaceMethodNotAllowed(t *testing.T) {
	h := newTestHandler(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions, http.MethodHead} {
		for _, p := range []string{"/watch-api/v2/YAFace", "/watch-api/v2.0/yaface/"} {
			req := httptest.NewRequest(method, p, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s: status = %d, want 405", method, p, rec.Code)
			}
			if allow := rec.Header().Get("Allow"); allow != http.MethodGet {
				t.Errorf("%s %s: Allow = %q, want GET", method, p, allow)
			}
			if rec.Body.Len() != 0 {
				t.Errorf("%s %s: body = %q, want empty", method, p, rec.Body.String())
			}
			assertNoForbiddenHeaders(t, rec.Header())
		}
	}
}

func TestNotFoundPaths(t *testing.T) {
	h := newTestHandler(t)
	paths := []string{
		"/",
		"/metrics",
		"/watch-api/v1/YAFace",
		"/watch-api/v3/YAFace",
		"/watch-api/v2/yaface//",
		"/unknown",
	}
	for _, p := range paths {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", p, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			t.Errorf("%s: Content-Type = %q, want text/plain", p, ct)
		}
		assertNoForbiddenHeaders(t, rec.Header())
	}
}

func TestHealthEndpointsAndDrainFlip(t *testing.T) {
	h := newTestHandler(t)

	// Healthy state.
	tests := []struct {
		path string
		code int
		ct   string
		body string
	}{
		{"/watch-api/health", 200, "text/plain; charset=utf-8", "ok"},
		{"/health/live", 200, "text/plain; charset=utf-8", "Healthy"},
		{"/health/ready", 200, "application/json; charset=utf-8", `{"status":"Healthy","serverVersion":"test-1.0"}`},
	}
	for _, tc := range tests {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("ready %s: status = %d, want %d", tc.path, rec.Code, tc.code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != tc.ct {
			t.Errorf("ready %s: Content-Type = %q, want %q", tc.path, ct, tc.ct)
		}
		if rec.Body.String() != tc.body {
			t.Errorf("ready %s: body = %q, want %q", tc.path, rec.Body.String(), tc.body)
		}
		assertNoForbiddenHeaders(t, rec.Header())
	}

	// Draining state: ready and watch-api/health flip to 503; live stays 200.
	h.SetReady(false)
	drainTests := []struct {
		path string
		code int
		body string
	}{
		{"/watch-api/health", 503, "unhealthy"},
		{"/health/live", 200, "Healthy"},
		{"/health/ready", 503, `{"status":"Unhealthy","serverVersion":"test-1.0"}`},
	}
	for _, tc := range drainTests {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.code {
			t.Errorf("draining %s: status = %d, want %d", tc.path, rec.Code, tc.code)
		}
		if rec.Body.String() != tc.body {
			t.Errorf("draining %s: body = %q, want %q", tc.path, rec.Body.String(), tc.body)
		}
	}
}

func TestPanicRecovery(t *testing.T) {
	h := newTestHandler(t)
	h.handleYAFace = func(http.ResponseWriter, *http.Request, string, time.Time, **events.WatchUsageEvent) {
		panic("boom")
	}

	req := httptest.NewRequest(http.MethodGet, "/watch-api/v2/YAFace", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500; body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", ct, "application/json; charset=utf-8")
	}
	var errResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if errResp["statusCode"] != float64(500) {
		t.Errorf("statusCode = %#v, want 500", errResp["statusCode"])
	}
	if errResp["statusMessage"] != "Internal Server Error" {
		t.Errorf("statusMessage = %#v, want %q", errResp["statusMessage"], "Internal Server Error")
	}
	if errResp["description"] != "Server Error: temporarily unable to process request" {
		t.Errorf("description = %#v", errResp["description"])
	}
	traceID, ok := errResp["traceId"].(string)
	if !ok || !requestIDPattern.MatchString(traceID) {
		t.Errorf("traceId = %#v, want 8hex-8hex", errResp["traceId"])
	}
	if errResp["serverVersion"] != "test-1.0" {
		t.Errorf("serverVersion = %#v, want %q", errResp["serverVersion"], "test-1.0")
	}
}
