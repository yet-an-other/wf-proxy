package parity

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yet-an-other/wf-proxy/internal/httpapi"
)

const (
	TempToleranceC     = 1.5
	FractionTolerance  = 0.05
	WeatherRelTol      = 0.05
	ExchangeRelTol     = 0.01
	defaultHTTPTimeout = 15 * time.Second
)

var requestIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{8}$`)

var forbiddenHeaders = []string{
	"Access-Control-Allow-Origin",
	"api-supported-versions",
	"api-deprecated-versions",
}

// NewClient builds an HTTP client for targetURL. When overrideIP is non-empty,
// TCP connections to targetURL's host are routed to overrideIP while preserving
// TLS SNI and certificate verification for targetURL's hostname.
func NewClient(targetURL, overrideIP string) (*http.Client, error) {
	u, err := url.Parse(targetURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid target URL %q", targetURL)
	}

	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}

	if ipStr := strings.TrimSpace(overrideIP); ipStr != "" {
		if net.ParseIP(ipStr) == nil {
			return nil, fmt.Errorf("invalid override IP %q", overrideIP)
		}
		targetHost := u.Hostname()
		defaultPort := u.Port()
		if defaultPort == "" {
			if strings.EqualFold(u.Scheme, "https") {
				defaultPort = "443"
			} else {
				defaultPort = "80"
			}
		}
		tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr == nil && strings.EqualFold(host, targetHost) {
				if port == "" {
					port = defaultPort
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ipStr, port))
			}
			return dialer.DialContext(ctx, network, addr)
		}
	}

	return &http.Client{
		Transport: tr,
		Timeout:   defaultHTTPTimeout,
	}, nil
}

// CheckResponseHeaders verifies Content-Type and ensures dropped legacy headers are absent.
func CheckResponseHeaders(h http.Header) error {
	ct := strings.TrimSpace(h.Get("Content-Type"))
	if !strings.EqualFold(ct, "application/json; charset=utf-8") {
		return fmt.Errorf("Content-Type = %q, want %q", ct, "application/json; charset=utf-8")
	}
	for _, name := range forbiddenHeaders {
		if v := h.Get(name); v != "" {
			return fmt.Errorf("forbidden legacy header %s present (%q)", name, v)
		}
	}
	return nil
}

// CheckWireInvariants verifies raw JSON wire invariants on a 200 WatchResponse from wf-proxy.
func CheckWireInvariants(raw []byte) (httpapi.WatchResponse, error) {
	top, err := decodeObject(raw, "top-level")
	if err != nil {
		return httpapi.WatchResponse{}, err
	}
	if err := checkExactKeys(top, "top-level", "requestId", "serverVersion", "ref-interval", "location", "weather", "exchange"); err != nil {
		return httpapi.WatchResponse{}, err
	}

	if err := checkJSONType(top["requestId"], "requestId", false, jsonString); err != nil {
		return httpapi.WatchResponse{}, err
	}
	if err := checkJSONType(top["serverVersion"], "serverVersion", false, jsonString); err != nil {
		return httpapi.WatchResponse{}, err
	}
	if err := checkJSONType(top["ref-interval"], "ref-interval", false, jsonNumber); err != nil {
		return httpapi.WatchResponse{}, err
	}

	if err := checkLocationWire(top["location"]); err != nil {
		return httpapi.WatchResponse{}, err
	}
	if err := checkWeatherWire(top["weather"]); err != nil {
		return httpapi.WatchResponse{}, err
	}
	if err := checkExchangeWire(top["exchange"]); err != nil {
		return httpapi.WatchResponse{}, err
	}

	var resp httpapi.WatchResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return httpapi.WatchResponse{}, fmt.Errorf("unmarshal WatchResponse: %w", err)
	}
	if !requestIDPattern.MatchString(resp.RequestID) {
		return httpapi.WatchResponse{}, fmt.Errorf("requestId = %q, want <8-hex>-<8-hex>", resp.RequestID)
	}
	if resp.ServerVersion == "" {
		return httpapi.WatchResponse{}, fmt.Errorf("serverVersion is empty")
	}
	if resp.RefInterval <= 0 {
		return httpapi.WatchResponse{}, fmt.Errorf("ref-interval = %d, want > 0", resp.RefInterval)
	}
	return resp, nil
}

// CheckErrorResponse verifies raw JSON wire invariants on an ErrorResponse from wf-proxy.
func CheckErrorResponse(raw []byte, wantStatus int) (httpapi.ErrorResponse, error) {
	top, err := decodeObject(raw, "error")
	if err != nil {
		return httpapi.ErrorResponse{}, err
	}
	if err := checkExactKeys(top, "error", "statusCode", "statusMessage", "description", "traceId", "serverVersion"); err != nil {
		return httpapi.ErrorResponse{}, err
	}
	if err := checkJSONType(top["statusCode"], "error.statusCode", false, jsonNumber); err != nil {
		return httpapi.ErrorResponse{}, err
	}
	if err := checkJSONType(top["statusMessage"], "error.statusMessage", true, jsonString); err != nil {
		return httpapi.ErrorResponse{}, err
	}
	if err := checkJSONType(top["description"], "error.description", true, jsonString); err != nil {
		return httpapi.ErrorResponse{}, err
	}
	if err := checkJSONType(top["traceId"], "error.traceId", true, jsonString); err != nil {
		return httpapi.ErrorResponse{}, err
	}
	if err := checkJSONType(top["serverVersion"], "error.serverVersion", false, jsonString); err != nil {
		return httpapi.ErrorResponse{}, err
	}

	var resp httpapi.ErrorResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return httpapi.ErrorResponse{}, fmt.Errorf("unmarshal ErrorResponse: %w", err)
	}
	if resp.StatusCode != wantStatus {
		return httpapi.ErrorResponse{}, fmt.Errorf("error.statusCode = %d, want %d", resp.StatusCode, wantStatus)
	}
	if resp.TraceID == nil || !requestIDPattern.MatchString(*resp.TraceID) {
		return httpapi.ErrorResponse{}, fmt.Errorf("error.traceId = %q, want <8-hex>-<8-hex>", derefStr(resp.TraceID))
	}
	if resp.ServerVersion == "" {
		return httpapi.ErrorResponse{}, fmt.Errorf("error.serverVersion is empty")
	}
	return resp, nil
}

func checkLocationWire(raw json.RawMessage) error {
	obj, err := decodeObject(raw, "location")
	if err != nil {
		return err
	}
	if err := checkExactKeys(obj, "location", "cityName", "localityName", "countryName", "countryCode", "status"); err != nil {
		return err
	}
	if err := checkJSONType(obj["cityName"], "location.cityName", true, jsonString); err != nil {
		return err
	}
	for _, field := range []string{"localityName", "countryName", "countryCode"} {
		if err := checkJSONType(obj[field], "location."+field, false, jsonString); err != nil {
			return err
		}
	}
	return checkStatusWire(obj["status"], "location.status")
}

func checkWeatherWire(raw json.RawMessage) error {
	obj, err := decodeObject(raw, "weather")
	if err != nil {
		return err
	}
	if err := checkExactKeys(obj, "weather",
		"weatherProvider", "icon", "precipProbability", "temperature",
		"temperatureHigh", "temperatureLow", "windSpeed", "humidity", "pressure", "status"); err != nil {
		return err
	}
	for _, field := range []string{"weatherProvider", "icon"} {
		if err := checkJSONType(obj[field], "weather."+field, true, jsonString); err != nil {
			return err
		}
	}
	for _, field := range []string{"precipProbability", "temperature", "windSpeed", "humidity", "pressure"} {
		if err := checkJSONType(obj[field], "weather."+field, false, jsonNumber); err != nil {
			return err
		}
	}
	for _, field := range []string{"temperatureHigh", "temperatureLow"} {
		if err := checkJSONType(obj[field], "weather."+field, true, jsonNumber); err != nil {
			return err
		}
	}
	return checkStatusWire(obj["status"], "weather.status")
}

func checkExchangeWire(raw json.RawMessage) error {
	obj, err := decodeObject(raw, "exchange")
	if err != nil {
		return err
	}
	if err := checkExactKeys(obj, "exchange", "exchangeRate", "status"); err != nil {
		return err
	}
	if err := checkJSONType(obj["exchangeRate"], "exchange.exchangeRate", false, jsonNumber); err != nil {
		return err
	}
	return checkStatusWire(obj["status"], "exchange.status")
}

func checkStatusWire(raw json.RawMessage, path string) error {
	obj, err := decodeObject(raw, path)
	if err != nil {
		return err
	}
	for _, req := range []string{"statusCode", "errorDescription", "errorCode"} {
		if _, ok := obj[req]; !ok {
			return fmt.Errorf("%s missing required key %q", path, req)
		}
	}
	for k := range obj {
		switch k {
		case "statusCode", "errorDescription", "errorCode", "stale", "cacheAgeSeconds":
		default:
			return fmt.Errorf("%s has unexpected key %q", path, k)
		}
	}
	if err := checkJSONType(obj["statusCode"], path+".statusCode", false, jsonNumber); err != nil {
		return err
	}
	if err := checkJSONType(obj["errorDescription"], path+".errorDescription", true, jsonString); err != nil {
		return err
	}
	if err := checkJSONType(obj["errorCode"], path+".errorCode", false, jsonNumber); err != nil {
		return err
	}

	var status httpapi.RequestStatus
	if err := json.Unmarshal(raw, &status); err != nil {
		return fmt.Errorf("unmarshal %s: %w", path, err)
	}
	if status.StatusCode != -1 && status.StatusCode != 0 && status.StatusCode != 1 {
		return fmt.Errorf("%s.statusCode = %d, want -1, 0, or 1", path, status.StatusCode)
	}

	_, hasStale := obj["stale"]
	_, hasAge := obj["cacheAgeSeconds"]
	if hasStale != hasAge {
		return fmt.Errorf("%s must include both stale and cacheAgeSeconds together (stale=%v, cacheAgeSeconds=%v)", path, hasStale, hasAge)
	}
	if hasStale {
		if !status.Stale {
			return fmt.Errorf("%s.stale must be omitted when false", path)
		}
		if status.CacheAgeSeconds == nil || *status.CacheAgeSeconds < 0 {
			return fmt.Errorf("%s.cacheAgeSeconds must be non-negative int when stale=true", path)
		}
	}
	return nil
}

type jsonKind int

const (
	jsonString jsonKind = iota
	jsonNumber
)

func checkJSONType(raw json.RawMessage, path string, allowNull bool, kind jsonKind) error {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "null" {
		if allowNull {
			return nil
		}
		return fmt.Errorf("%s is null, expected non-null", path)
	}
	switch kind {
	case jsonString:
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return fmt.Errorf("%s is not a JSON string (%s)", path, trimmed)
		}
	case jsonNumber:
		var n float64
		if err := json.Unmarshal(raw, &n); err != nil {
			return fmt.Errorf("%s is not a JSON number (%s)", path, trimmed)
		}
	}
	return nil
}

func decodeObject(raw []byte, path string) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, fmt.Errorf("%s is not a JSON object: %w", path, err)
	}
	if obj == nil {
		return nil, fmt.Errorf("%s is null, expected JSON object", path)
	}
	return obj, nil
}

func checkExactKeys(obj map[string]json.RawMessage, path string, allowed ...string) error {
	want := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		want[k] = struct{}{}
		if _, ok := obj[k]; !ok {
			return fmt.Errorf("%s missing key %q", path, k)
		}
	}
	for k := range obj {
		if _, ok := want[k]; !ok {
			return fmt.Errorf("%s has unexpected key %q", path, k)
		}
	}
	return nil
}

// CompareOptions controls which sections CompareWatchResponses checks.
type CompareOptions struct {
	CheckLocation       bool
	CheckWeather        bool
	CheckExchange       bool
	WantWeatherProvider string // if non-empty, require new.Weather.WeatherProvider == this
	ExpectNullHighLow   bool   // OpenWeather leaves temperatureHigh/Low null and precipProbability 0
}

// CompareWatchResponses compares legacy (old) and wf-proxy (new) WatchResponses
// using exact string/icon matching (allowing "haze-night") and spec numeric tolerances.
func CompareWatchResponses(oldResp, newResp httpapi.WatchResponse, opts CompareOptions) error {
	if opts.CheckLocation {
		if err := compareLocation(oldResp.Location, newResp.Location); err != nil {
			return err
		}
	}
	if opts.CheckWeather {
		if err := compareWeather(oldResp.Weather, newResp.Weather, opts); err != nil {
			return err
		}
	}
	if opts.CheckExchange {
		if err := compareExchange(oldResp.Exchange, newResp.Exchange); err != nil {
			return err
		}
	}
	return nil
}

func compareLocation(oldLoc, newLoc httpapi.LocationSection) error {
	if oldLoc.Status.StatusCode != newLoc.Status.StatusCode {
		return fmt.Errorf("location.status.statusCode: old=%d new=%d", oldLoc.Status.StatusCode, newLoc.Status.StatusCode)
	}
	if oldLoc.LocalityName != newLoc.LocalityName {
		return fmt.Errorf("location.localityName: old=%q new=%q", oldLoc.LocalityName, newLoc.LocalityName)
	}
	if oldLoc.CountryName != newLoc.CountryName {
		return fmt.Errorf("location.countryName: old=%q new=%q", oldLoc.CountryName, newLoc.CountryName)
	}
	if oldLoc.CountryCode != newLoc.CountryCode {
		return fmt.Errorf("location.countryCode: old=%q new=%q", oldLoc.CountryCode, newLoc.CountryCode)
	}
	oldCity := derefStr(oldLoc.CityName)
	newCity := derefStr(newLoc.CityName)
	if oldCity != newCity {
		// ADR 0001 deliberate delta: wf-proxy omits trailing ", " when countryName is empty.
		if !(newLoc.CountryName == "" && strings.TrimSuffix(oldCity, ", ") == newCity) {
			return fmt.Errorf("location.cityName: old=%q new=%q", oldCity, newCity)
		}
	}
	return nil
}

func compareWeather(oldW, newW httpapi.WeatherSection, opts CompareOptions) error {
	if oldW.Status.StatusCode != newW.Status.StatusCode {
		return fmt.Errorf("weather.status.statusCode: old=%d new=%d", oldW.Status.StatusCode, newW.Status.StatusCode)
	}
	newProv := derefStr(newW.WeatherProvider)
	if opts.WantWeatherProvider != "" {
		if newProv != opts.WantWeatherProvider {
			return fmt.Errorf("weather.weatherProvider: new=%q want=%q", newProv, opts.WantWeatherProvider)
		}
	} else if derefStr(oldW.WeatherProvider) != newProv {
		return fmt.Errorf("weather.weatherProvider: old=%q new=%q", derefStr(oldW.WeatherProvider), newProv)
	}

	oldIcon := derefStr(oldW.Icon)
	newIcon := derefStr(newW.Icon)
	hazeNightDelta := newIcon == "haze-night" && (oldIcon == "" || oldIcon == "fog")
	if oldIcon != newIcon && !hazeNightDelta {
		return fmt.Errorf("weather.icon: old=%q new=%q", oldIcon, newIcon)
	}

	if newW.Status.StatusCode != 1 {
		return nil
	}

	if err := checkAbsTol("weather.temperature", oldW.Temperature, newW.Temperature, TempToleranceC); err != nil {
		return err
	}
	if opts.ExpectNullHighLow {
		if newW.TemperatureHigh != nil || newW.TemperatureLow != nil {
			return fmt.Errorf("weather.temperatureHigh/Low: want null for OpenWeather, got high=%v low=%v", newW.TemperatureHigh, newW.TemperatureLow)
		}
		if newW.PrecipProbability != 0 {
			return fmt.Errorf("weather.precipProbability: want 0 for OpenWeather, got %v", newW.PrecipProbability)
		}
	} else {
		if err := checkOptAbsTol("weather.temperatureHigh", oldW.TemperatureHigh, newW.TemperatureHigh, TempToleranceC); err != nil {
			return err
		}
		if err := checkOptAbsTol("weather.temperatureLow", oldW.TemperatureLow, newW.TemperatureLow, TempToleranceC); err != nil {
			return err
		}
		if err := checkAbsTol("weather.precipProbability", oldW.PrecipProbability, newW.PrecipProbability, FractionTolerance); err != nil {
			return err
		}
	}
	if err := checkAbsTol("weather.humidity", oldW.Humidity, newW.Humidity, FractionTolerance); err != nil {
		return err
	}
	if err := checkRelTol("weather.pressure", oldW.Pressure, newW.Pressure, WeatherRelTol); err != nil {
		return err
	}
	if err := checkRelTol("weather.windSpeed", oldW.WindSpeed, newW.WindSpeed, WeatherRelTol); err != nil {
		return err
	}
	return nil
}

func compareExchange(oldEx, newEx httpapi.ExchangeSection) error {
	if oldEx.Status.StatusCode != newEx.Status.StatusCode {
		return fmt.Errorf("exchange.status.statusCode: old=%d new=%d", oldEx.Status.StatusCode, newEx.Status.StatusCode)
	}
	if newEx.Status.StatusCode != 1 {
		return nil
	}
	if newEx.ExchangeRate <= 0 {
		return fmt.Errorf("exchange.exchangeRate: new=%v want > 0", newEx.ExchangeRate)
	}
	return checkRelTol("exchange.exchangeRate", oldEx.ExchangeRate, newEx.ExchangeRate, ExchangeRelTol)
}

func checkAbsTol(name string, oldVal, newVal, tol float64) error {
	if math.Abs(newVal-oldVal) > tol+1e-9 {
		return fmt.Errorf("%s drift: old=%v new=%v (tol=±%v)", name, oldVal, newVal, tol)
	}
	return nil
}

func checkOptAbsTol(name string, oldVal, newVal *float64, tol float64) error {
	if oldVal == nil && newVal == nil {
		return nil
	}
	if oldVal == nil || newVal == nil {
		return fmt.Errorf("%s nullability mismatch: old=%v new=%v", name, oldVal, newVal)
	}
	return checkAbsTol(name, *oldVal, *newVal, tol)
}

func checkRelTol(name string, oldVal, newVal, relTol float64) error {
	scale := math.Max(math.Abs(oldVal), math.Abs(newVal))
	if scale == 0 {
		return nil
	}
	if math.Abs(newVal-oldVal) > scale*relTol+1e-9 {
		return fmt.Errorf("%s drift: old=%v new=%v (tol=±%.1f%%)", name, oldVal, newVal, relTol*100)
	}
	return nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// SuiteConfig configures the 11-case side-by-side parity suite.
type SuiteConfig struct {
	OldBaseURL string
	NewBaseURL string
	OldClient  *http.Client
	NewClient  *http.Client
	Now        func() time.Time
}

// RunSuite executes all 11 side-by-side parity cases from docs/spec.md Section 6.5.
func RunSuite(t *testing.T, cfg SuiteConfig) {
	t.Helper()

	oldBase := strings.TrimRight(cfg.OldBaseURL, "/")
	newBase := strings.TrimRight(cfg.NewBaseURL, "/")
	if oldBase == "" || newBase == "" {
		t.Fatalf("OldBaseURL and NewBaseURL are required")
	}
	oldClient := cfg.OldClient
	if oldClient == nil {
		oldClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	newClient := cfg.NewClient
	if newClient == nil {
		newClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	ts := nowFn().Unix()
	did := func(name string) string {
		return fmt.Sprintf("wf-parity-%d-%s", ts, name)
	}

	// 1. ya-watchface full
	t.Run("01_ya_watchface_full", func(t *testing.T) {
		q := fmt.Sprintf("/watch-api/v2/YAFace?did=%s&lat=48.2082&lon=16.3738&wp=AppleDarkSky&bc=EUR&tc=USD&dn=fenix7&av=1.2.3&fw=16.22&ciqv=4.2.4&apiToken=parity-token", did("01"))
		oldResp := fetchOldWatch(t, oldClient, oldBase+q)
		newResp := fetchNewWatch(t, newClient, newBase+q)
		if newResp.Location.Status.StatusCode != 1 || newResp.Weather.Status.StatusCode != 1 || newResp.Exchange.Status.StatusCode != 1 {
			t.Fatalf("expected all sections statusCode=1, got loc=%d weather=%d ex=%d",
				newResp.Location.Status.StatusCode, newResp.Weather.Status.StatusCode, newResp.Exchange.Status.StatusCode)
		}
		if err := CompareWatchResponses(oldResp, newResp, CompareOptions{
			CheckLocation:       true,
			CheckWeather:        true,
			CheckExchange:       true,
			WantWeatherProvider: "AppleDarkSky",
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 2. Legacy wp=DarkSky alias -> weatherProvider: "AppleDarkSky"
	t.Run("02_darksky_alias", func(t *testing.T) {
		q := fmt.Sprintf("/watch-api/v2/YAFace?did=%s&lat=48.2082&lon=16.3738&wp=DarkSky", did("02"))
		oldResp := fetchOldWatch(t, oldClient, oldBase+q)
		newResp := fetchNewWatch(t, newClient, newBase+q)
		if newResp.Weather.Status.StatusCode != 1 {
			t.Fatalf("expected weather statusCode=1, got %d", newResp.Weather.Status.StatusCode)
		}
		if err := CompareWatchResponses(oldResp, newResp, CompareOptions{
			CheckLocation:       true,
			CheckWeather:        true,
			WantWeatherProvider: "AppleDarkSky",
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 3. wp=OpenWeather
	t.Run("03_openweather", func(t *testing.T) {
		q := fmt.Sprintf("/watch-api/v2/YAFace?did=%s&lat=48.2082&lon=16.3738&wp=OpenWeather", did("03"))
		oldResp := fetchOldWatch(t, oldClient, oldBase+q)
		newResp := fetchNewWatch(t, newClient, newBase+q)
		if newResp.Weather.Status.StatusCode != 1 {
			t.Fatalf("expected weather statusCode=1, got %d", newResp.Weather.Status.StatusCode)
		}
		if err := CompareWatchResponses(oldResp, newResp, CompareOptions{
			CheckLocation:       true,
			CheckWeather:        true,
			WantWeatherProvider: "OpenWeather",
			ExpectNullHighLow:   true,
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 4. ya-twf full
	t.Run("04_ya_twf_full", func(t *testing.T) {
		q := fmt.Sprintf("/watch-api/v2/YAFace?did=%s&an=twf&lat=48.2082&lon=16.3738&wp=AppleDarkSky&bc=EUR&tc=USD&dn=epix2&av=2.0.0&fw=17.28&ciqv=5.0.0", did("04"))
		oldResp := fetchOldWatch(t, oldClient, oldBase+q)
		newResp := fetchNewWatch(t, newClient, newBase+q)
		if newResp.Location.Status.StatusCode != 1 || newResp.Weather.Status.StatusCode != 1 || newResp.Exchange.Status.StatusCode != 1 {
			t.Fatalf("expected all sections statusCode=1, got loc=%d weather=%d ex=%d",
				newResp.Location.Status.StatusCode, newResp.Weather.Status.StatusCode, newResp.Exchange.Status.StatusCode)
		}
		if err := CompareWatchResponses(oldResp, newResp, CompareOptions{
			CheckLocation:       true,
			CheckWeather:        true,
			CheckExchange:       true,
			WantWeatherProvider: "AppleDarkSky",
		}); err != nil {
			t.Fatal(err)
		}
	})

	// 5. ya-twf location-only (omitted wp -> deliberate ADR 0001 weather.status.statusCode == 0 delta + location parity)
	t.Run("05_ya_twf_location_only", func(t *testing.T) {
		q := fmt.Sprintf("/watch-api/v2/YAFace?did=%s&an=twf&lat=48.2082&lon=16.3738", did("05"))
		oldResp := fetchOldWatch(t, oldClient, oldBase+q)
		newResp := fetchNewWatch(t, newClient, newBase+q)
		if newResp.Location.Status.StatusCode != 1 {
			t.Fatalf("expected location statusCode=1, got %d", newResp.Location.Status.StatusCode)
		}
		if newResp.Weather.Status.StatusCode != 0 {
			t.Fatalf("ADR 0001 delta: expected new weather.status.statusCode=0 when wp omitted, got %d", newResp.Weather.Status.StatusCode)
		}
		if newResp.Exchange.Status.StatusCode != 0 {
			t.Fatalf("expected exchange.status.statusCode=0, got %d", newResp.Exchange.Status.StatusCode)
		}
		if err := CompareWatchResponses(oldResp, newResp, CompareOptions{CheckLocation: true}); err != nil {
			t.Fatal(err)
		}
	})

	// 6. ya-twf FX-only (omitted lat/lon)
	t.Run("06_ya_twf_fx_only", func(t *testing.T) {
		q := fmt.Sprintf("/watch-api/v2/YAFace?did=%s&an=twf&bc=EUR&tc=USD", did("06"))
		oldResp := fetchOldWatch(t, oldClient, oldBase+q)
		newResp := fetchNewWatch(t, newClient, newBase+q)
		if newResp.Location.Status.StatusCode != 0 || newResp.Weather.Status.StatusCode != 0 {
			t.Fatalf("expected location/weather statusCode=0, got loc=%d weather=%d",
				newResp.Location.Status.StatusCode, newResp.Weather.Status.StatusCode)
		}
		if newResp.Exchange.Status.StatusCode != 1 {
			t.Fatalf("expected exchange statusCode=1, got %d", newResp.Exchange.Status.StatusCode)
		}
		if err := CompareWatchResponses(oldResp, newResp, CompareOptions{CheckExchange: true}); err != nil {
			t.Fatal(err)
		}
	})

	// 7. Same-currency FX (bc=EUR&tc=eur -> statusCode: 0, exchangeRate: 0)
	t.Run("07_same_currency_fx", func(t *testing.T) {
		q := fmt.Sprintf("/watch-api/v2/YAFace?did=%s&bc=EUR&tc=eur", did("07"))
		newResp := fetchNewWatch(t, newClient, newBase+q)
		if newResp.Exchange.Status.StatusCode != 0 || newResp.Exchange.ExchangeRate != 0 {
			t.Fatalf("expected exchange statusCode=0 rate=0, got statusCode=%d rate=%v",
				newResp.Exchange.Status.StatusCode, newResp.Exchange.ExchangeRate)
		}
	})

	// 8. Invalid FX (bc=BAD&tc=USD) and unknown wp (wp=NoSuchProvider) -> per-section -1 on 200
	t.Run("08_invalid_fx_and_unknown_wp", func(t *testing.T) {
		q := fmt.Sprintf("/watch-api/v2/YAFace?did=%s&lat=48.2082&lon=16.3738&wp=NoSuchProvider&bc=BAD&tc=USD", did("08"))
		newResp := fetchNewWatch(t, newClient, newBase+q)
		if newResp.Location.Status.StatusCode != 1 {
			t.Fatalf("expected location statusCode=1, got %d", newResp.Location.Status.StatusCode)
		}
		if newResp.Weather.Status.StatusCode != -1 {
			t.Fatalf("expected weather statusCode=-1 for unknown wp, got %d", newResp.Weather.Status.StatusCode)
		}
		if newResp.Exchange.Status.StatusCode != -1 {
			t.Fatalf("expected exchange statusCode=-1 for invalid FX, got %d", newResp.Exchange.Status.StatusCode)
		}
	})

	// 9. 400 validation errors (missing/whitespace did, lat=95), never 403
	t.Run("09_validation_errors_400", func(t *testing.T) {
		cases := []struct {
			name string
			path string
		}{
			{"missing_did", "/watch-api/v2/YAFace"},
			{"whitespace_did", "/watch-api/v2/YAFace?did=%20%20"},
			{"lat_out_of_range", fmt.Sprintf("/watch-api/v2/YAFace?did=%s&lat=95&lon=16.3738", did("09lat"))},
		}
		for _, tc := range cases {
			status, hdr, body := doRequest(t, newClient, http.MethodGet, newBase+tc.path)
			if status == http.StatusForbidden {
				t.Fatalf("%s: got forbidden 403 (must never return 403)", tc.name)
			}
			if status != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400 (body=%s)", tc.name, status, string(body))
			}
			if err := CheckResponseHeaders(hdr); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if _, err := CheckErrorResponse(body, http.StatusBadRequest); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
		}
	})

	// 10. Routing and health
	t.Run("10_routing_and_health", func(t *testing.T) {
		// v2.0 case-insensitive trailing slash
		_ = fetchNewWatch(t, newClient, fmt.Sprintf("%s/watch-api/v2.0/yaface/?did=%s", newBase, did("10v20")))

		// POST -> 405 + Allow: GET + empty body
		status, hdr, body := doRequest(t, newClient, http.MethodPost, fmt.Sprintf("%s/watch-api/v2/YAFace?did=%s", newBase, did("10post")))
		if status != http.StatusMethodNotAllowed {
			t.Fatalf("POST status = %d, want 405", status)
		}
		if allow := hdr.Get("Allow"); allow != http.MethodGet {
			t.Fatalf("POST Allow = %q, want GET", allow)
		}
		if len(body) != 0 {
			t.Fatalf("POST body = %q, want empty", string(body))
		}

		// /watch-api/health -> 200 text/plain ok
		status, hdr, body = doRequest(t, newClient, http.MethodGet, newBase+"/watch-api/health")
		if status != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
			t.Fatalf("/watch-api/health: status=%d body=%q, want 200 ok", status, string(body))
		}
		if ct := strings.ToLower(hdr.Get("Content-Type")); !strings.HasPrefix(ct, "text/plain") {
			t.Fatalf("/watch-api/health Content-Type = %q, want text/plain", hdr.Get("Content-Type"))
		}

		// External /health/live and /health/ready -> 404
		for _, p := range []string{"/health/live", "/health/ready"} {
			status, _, _ = doRequest(t, newClient, http.MethodGet, newBase+p)
			if status != http.StatusNotFound {
				t.Fatalf("%s: status = %d, want 404 externally", p, status)
			}
		}
	})

	// 11. Back-to-back burst with fresh did -> 429 with Retry-After.
	// Send up to 4 rapid requests so 2-replica round-robin deployments still hit one pod twice within 5s.
	t.Run("11_burst_rate_limit_429", func(t *testing.T) {
		u := fmt.Sprintf("%s/watch-api/v2/YAFace?did=%s", newBase, did("11burst"))
		_ = fetchNewWatch(t, newClient, u)

		var got429 bool
		for attempt := 0; attempt < 3; attempt++ {
			status, hdr, body := doRequest(t, newClient, http.MethodGet, u)
			if status == http.StatusForbidden {
				t.Fatalf("burst: got 403 (must never return 403)")
			}
			if status == http.StatusOK {
				continue
			}
			if status != http.StatusTooManyRequests {
				t.Fatalf("burst request status = %d, want 429 (body=%s)", status, string(body))
			}
			if err := CheckResponseHeaders(hdr); err != nil {
				t.Fatalf("burst headers: %v", err)
			}
			retryAfter, err := strconv.Atoi(strings.TrimSpace(hdr.Get("Retry-After")))
			if err != nil || retryAfter < 1 {
				t.Fatalf("burst Retry-After = %q, want integer >= 1", hdr.Get("Retry-After"))
			}
			if _, err := CheckErrorResponse(body, http.StatusTooManyRequests); err != nil {
				t.Fatalf("burst ErrorResponse: %v", err)
			}
			got429 = true
			break
		}
		if !got429 {
			t.Fatalf("burst did not trigger 429 within 4 rapid requests")
		}
	})
}

func fetchOldWatch(t *testing.T, client *http.Client, target string) httpapi.WatchResponse {
	t.Helper()
	status, _, body := doRequest(t, client, http.MethodGet, target)
	if status != http.StatusOK {
		t.Fatalf("old %s: status = %d, want 200 (body=%s)", target, status, string(body))
	}
	var resp httpapi.WatchResponse
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("old %s: unmarshal failed: %v", target, err)
	}
	return resp
}

func fetchNewWatch(t *testing.T, client *http.Client, target string) httpapi.WatchResponse {
	t.Helper()
	status, hdr, body := doRequest(t, client, http.MethodGet, target)
	if status == http.StatusForbidden {
		t.Fatalf("new %s: got 403 (must never return 403)", target)
	}
	if status != http.StatusOK {
		t.Fatalf("new %s: status = %d, want 200 (body=%s)", target, status, string(body))
	}
	if err := CheckResponseHeaders(hdr); err != nil {
		t.Fatalf("new %s: %v", target, err)
	}
	resp, err := CheckWireInvariants(body)
	if err != nil {
		t.Fatalf("new %s wire invariant failed: %v\nbody=%s", target, err, string(body))
	}
	return resp
}

func doRequest(t *testing.T, client *http.Client, method, target string) (int, http.Header, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, target, nil)
	if err != nil {
		t.Fatalf("build request %s %s: %v", method, target, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, httpapi.MaxResponseBodyBytes))
	if err != nil {
		t.Fatalf("read body %s %s: %v", method, target, err)
	}
	return resp.StatusCode, resp.Header, body
}
