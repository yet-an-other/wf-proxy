package parity

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yet-an-other/wf-proxy/internal/exchange"
	"github.com/yet-an-other/wf-proxy/internal/httpapi"
	"github.com/yet-an-other/wf-proxy/internal/location"
	"github.com/yet-an-other/wf-proxy/internal/ratelimit"
	"github.com/yet-an-other/wf-proxy/internal/weather"
)

func strPtr(s string) *string   { return &s }
func f64Ptr(v float64) *float64 { return &v }
func intPtr(v int) *int         { return &v }
func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

func sampleWatchResponse() httpapi.WatchResponse {
	return httpapi.WatchResponse{
		RequestID:     "a1b2c3d4-00000001",
		ServerVersion: "sha-1234567",
		RefInterval:   15,
		Location: httpapi.LocationSection{
			CityName:     strPtr("Vienna, Austria"),
			LocalityName: "Vienna",
			CountryName:  "Austria",
			CountryCode:  "AUT",
			Status:       httpapi.RequestStatus{StatusCode: 1},
		},
		Weather: httpapi.WeatherSection{
			WeatherProvider:   strPtr("AppleDarkSky"),
			Icon:              strPtr("cloudy"),
			PrecipProbability: 0.30,
			Temperature:       10.0,
			TemperatureHigh:   f64Ptr(14.0),
			TemperatureLow:    f64Ptr(5.0),
			WindSpeed:         10.0,
			Humidity:          0.70,
			Pressure:          1015.0,
			Status:            httpapi.RequestStatus{StatusCode: 1},
		},
		Exchange: httpapi.ExchangeSection{
			ExchangeRate: 1.1000,
			Status:       httpapi.RequestStatus{StatusCode: 1},
		},
	}
}

func TestCheckWireInvariants(t *testing.T) {
	valid := mustJSON(t, sampleWatchResponse())
	if _, err := CheckWireInvariants(valid); err != nil {
		t.Fatalf("valid response failed: %v", err)
	}

	// Valid stale-if-error status
	staleResp := sampleWatchResponse()
	staleResp.Weather.Status = httpapi.RequestStatus{
		StatusCode:       1,
		ErrorDescription: strPtr("stale cache: upstream 503"),
		ErrorCode:        503,
		Stale:            true,
		CacheAgeSeconds:  intPtr(120),
	}
	if _, err := CheckWireInvariants(mustJSON(t, staleResp)); err != nil {
		t.Fatalf("valid stale response failed: %v", err)
	}

	// Leaked keys and wire contract violations must fail.
	badPayloads := []struct {
		name string
		body string
	}{
		{
			name: "leaked_location_requestId",
			body: strings.Replace(string(valid), `"localityName":"Vienna"`, `"localityName":"Vienna","requestId":"leak"`, 1),
		},
		{
			name: "leaked_exchange_remoteSource",
			body: strings.Replace(string(valid), `"exchangeRate":1.1`, `"exchangeRate":1.1,"remoteSource":"TwelveData"`, 1),
		},
		{
			name: "null_localityName",
			body: strings.Replace(string(valid), `"localityName":"Vienna"`, `"localityName":null`, 1),
		},
		{
			name: "null_exchangeRate",
			body: strings.Replace(string(valid), `"exchangeRate":1.1`, `"exchangeRate":null`, 1),
		},
		{
			name: "bad_requestId_format",
			body: strings.Replace(string(valid), `"a1b2c3d4-00000001"`, `"not-a-hex-id"`, 1),
		},
		{
			name: "stale_without_cacheAgeSeconds",
			body: strings.Replace(string(valid), `"errorCode":0}`, `"errorCode":0,"stale":true}`, 1),
		},
	}

	for _, tc := range badPayloads {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := CheckWireInvariants([]byte(tc.body)); err == nil {
				t.Fatalf("expected wire invariant error for %s, got nil", tc.name)
			}
		})
	}
}

func TestCompareWatchResponsesTolerances(t *testing.T) {
	base := sampleWatchResponse()
	opts := CompareOptions{
		CheckLocation:       true,
		CheckWeather:        true,
		CheckExchange:       true,
		WantWeatherProvider: "AppleDarkSky",
	}

	t.Run("within_tolerances_and_haze_night", func(t *testing.T) {
		oldFog := sampleWatchResponse()
		oldFog.Weather.Icon = strPtr("fog")
		cand := sampleWatchResponse()
		cand.Weather.Icon = strPtr("haze-night")
		cand.Weather.Temperature = 11.4
		cand.Weather.TemperatureHigh = f64Ptr(15.5)
		cand.Weather.TemperatureLow = f64Ptr(3.6)
		cand.Weather.PrecipProbability = 0.35
		cand.Weather.Humidity = 0.66
		cand.Weather.Pressure = 1060.0     // ~4.2%
		cand.Weather.WindSpeed = 10.4      // ~3.8%
		cand.Exchange.ExchangeRate = 1.110 // ~0.9%
		if err := CompareWatchResponses(oldFog, cand, opts); err != nil {
			t.Fatalf("expected pass within tolerances, got: %v", err)
		}
	})

	driftCases := []struct {
		name   string
		mutate func(*httpapi.WatchResponse)
	}{
		{"temp_exceeds_1.5C", func(r *httpapi.WatchResponse) { r.Weather.Temperature = 11.6 }},
		{"temp_high_exceeds_1.5C", func(r *httpapi.WatchResponse) { r.Weather.TemperatureHigh = f64Ptr(16.0) }},
		{"humidity_exceeds_5pct", func(r *httpapi.WatchResponse) { r.Weather.Humidity = 0.76 }},
		{"precip_exceeds_5pct", func(r *httpapi.WatchResponse) { r.Weather.PrecipProbability = 0.36 }},
		{"pressure_exceeds_5pct", func(r *httpapi.WatchResponse) { r.Weather.Pressure = 1080.0 }},
		{"wind_exceeds_5pct", func(r *httpapi.WatchResponse) { r.Weather.WindSpeed = 11.0 }},
		{"fx_exceeds_1pct", func(r *httpapi.WatchResponse) { r.Exchange.ExchangeRate = 1.12 }},
		{"icon_mismatch", func(r *httpapi.WatchResponse) { r.Weather.Icon = strPtr("rain") }},
		{"haze_night_does_not_mask_cloudy", func(r *httpapi.WatchResponse) { r.Weather.Icon = strPtr("haze-night") }},
		{"locality_mismatch", func(r *httpapi.WatchResponse) { r.Location.LocalityName = "Graz" }},
		{"provider_mismatch", func(r *httpapi.WatchResponse) { r.Weather.WeatherProvider = strPtr("OpenWeather") }},
	}

	for _, tc := range driftCases {
		t.Run(tc.name, func(t *testing.T) {
			cand := sampleWatchResponse()
			tc.mutate(&cand)
			if err := CompareWatchResponses(base, cand, opts); err == nil {
				t.Fatalf("expected drift failure for %s, got nil", tc.name)
			}
		})
	}
}

func TestNewClientOverrideIPPreservesSNI(t *testing.T) {
	var seenSNI string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil {
			seenSNI = r.TLS.ServerName
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}

	// Point a non-resolvable hostname at 127.0.0.1 via -new-ip override.
	client, err := NewClient("https://watch.example.test:"+port, "127.0.0.1")
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	// Trust the httptest self-signed cert in this unit test while keeping SNI intact.
	tr := client.Transport.(*http.Transport)
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	resp, err := client.Get("https://watch.example.test:" + port + "/watch-api/health")
	if err != nil {
		t.Fatalf("GET via override IP failed: %v", err)
	}
	_ = resp.Body.Close()

	if seenSNI != "watch.example.test" {
		t.Fatalf("TLS ServerName = %q, want %q", seenSNI, "watch.example.test")
	}
}

type stubLocation struct{}

func (stubLocation) Resolve(_ context.Context, _, _ float64) location.Result {
	return location.Result{
		Source: "remote",
		Location: location.Location{
			DisplayName:  strPtr("Vienna, Austria"),
			LocalityName: "Vienna",
			CountryName:  "Austria",
			CountryCode:  "AUT",
		},
	}
}

type stubWeather struct{}

func (stubWeather) Resolve(_ context.Context, provider string, _, _ float64) weather.Result {
	if provider == weather.ProviderOpenWeather {
		return weather.Result{
			Source: "remote",
			Weather: weather.Weather{
				Provider:    weather.ProviderOpenWeather,
				Icon:        strPtr("cloudy"),
				Temperature: 10.2,
				WindSpeed:   10.1,
				Humidity:    0.71,
				Pressure:    1016.0,
			},
		}
	}
	return weather.Result{
		Source: "remote",
		Weather: weather.Weather{
			Provider:          weather.ProviderAppleDarkSky,
			Icon:              strPtr("cloudy"),
			PrecipProbability: f64Ptr(0.31),
			Temperature:       10.2,
			TemperatureHigh:   f64Ptr(14.3),
			TemperatureLow:    f64Ptr(5.1),
			WindSpeed:         10.1,
			Humidity:          0.71,
			Pressure:          1016.0,
		},
	}
}

type stubExchange struct{}

func (stubExchange) Resolve(_ context.Context, base, target string) exchange.Result {
	if base == "BAD" {
		return exchange.Result{
			Source:      "error",
			ErrorCode:   http.StatusBadRequest,
			ErrorReason: "invalid currency",
		}
	}
	return exchange.Result{
		Source: "remote",
		Exchange: exchange.Exchange{
			Rate:     1.102,
			Provider: exchange.ProviderTwelveData,
		},
	}
}

func TestRunSuiteAgainstLocalStubs(t *testing.T) {
	// Fake legacy watch-cluster server (includes legacy leaked fields and default weather when wp omitted).
	oldSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		resp := sampleWatchResponse()
		if q.Get("lat") == "" || q.Get("lon") == "" {
			resp.Location = httpapi.LocationSection{Status: httpapi.RequestStatus{StatusCode: 0}}
			resp.Weather = httpapi.WeatherSection{Status: httpapi.RequestStatus{StatusCode: 0}}
		} else if strings.EqualFold(q.Get("wp"), "OpenWeather") {
			resp.Weather.WeatherProvider = strPtr("OpenWeather")
			resp.Weather.TemperatureHigh = nil
			resp.Weather.TemperatureLow = nil
			resp.Weather.PrecipProbability = 0
		}
		if q.Get("bc") == "" || q.Get("tc") == "" {
			resp.Exchange = httpapi.ExchangeSection{Status: httpapi.RequestStatus{StatusCode: 0}}
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer oldSrv.Close()

	// Real wf-proxy httpapi.Handler behind an ingress-like wrapper that blocks /health/* externally.
	h := httpapi.New(httpapi.Config{
		Version:     "sha-test123",
		ProcessID:   "a1b2c3d4",
		RefInterval: 15,
		RateLimiter: ratelimit.New(ratelimit.Config{}),
		Location:    stubLocation{},
		Weather:     stubWeather{},
		Exchange:    stubExchange{},
	})
	newSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/health/") {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer newSrv.Close()

	RunSuite(t, SuiteConfig{
		OldBaseURL: oldSrv.URL,
		NewBaseURL: newSrv.URL,
		Now:        func() time.Time { return time.Unix(1700000000, 0) },
	})
}
