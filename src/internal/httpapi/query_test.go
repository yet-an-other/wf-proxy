package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func getYAFace(t *testing.T, h *Handler, target string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code == http.StatusForbidden {
		t.Fatalf("%s returned forbidden HTTP 403", target)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Errorf("%s Content-Type = %q, want %q", target, ct, "application/json; charset=utf-8")
	}
	assertNoForbiddenHeaders(t, rec.Header())

	var root map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &root); err != nil {
		t.Fatalf("%s invalid JSON: %v; body = %s", target, err, rec.Body.String())
	}
	return rec, root
}

func assertErrorResponse(t *testing.T, rec *httptest.ResponseRecorder, root map[string]any, wantCode int, wantDesc string) {
	t.Helper()
	if rec.Code != wantCode {
		t.Fatalf("status = %d, want %d; body = %s", rec.Code, wantCode, rec.Body.String())
	}
	if root["statusCode"] != float64(wantCode) {
		t.Errorf("statusCode = %#v, want %d", root["statusCode"], wantCode)
	}
	if root["statusMessage"] != http.StatusText(wantCode) {
		t.Errorf("statusMessage = %#v, want %q", root["statusMessage"], http.StatusText(wantCode))
	}
	if wantDesc != "" && root["description"] != wantDesc {
		t.Errorf("description = %#v, want %q", root["description"], wantDesc)
	}
	traceID, ok := root["traceId"].(string)
	if !ok || !requestIDPattern.MatchString(traceID) {
		t.Errorf("traceId = %#v, want 8hex-8hex", root["traceId"])
	}
	if root["serverVersion"] != "test-1.0" {
		t.Errorf("serverVersion = %#v, want %q", root["serverVersion"], "test-1.0")
	}
}

func assertSectionStatus(t *testing.T, root map[string]any, section string, wantStatus int, wantErrCode int, wantNullDesc bool) {
	t.Helper()
	sec, ok := root[section].(map[string]any)
	if !ok {
		t.Fatalf("%s: expected object, got %T", section, root[section])
	}
	status, ok := sec["status"].(map[string]any)
	if !ok {
		t.Fatalf("%s.status: expected object, got %T", section, sec["status"])
	}
	if len(status) != 3 {
		t.Errorf("%s.status keys = %v, want exactly 3 base keys", section, status)
	}
	if status["statusCode"] != float64(wantStatus) {
		t.Errorf("%s.status.statusCode = %#v, want %d", section, status["statusCode"], wantStatus)
	}
	if status["errorCode"] != float64(wantErrCode) {
		t.Errorf("%s.status.errorCode = %#v, want %d", section, status["errorCode"], wantErrCode)
	}
	desc, exists := status["errorDescription"]
	if !exists {
		t.Errorf("%s.status missing errorDescription key", section)
	}
	if wantNullDesc && desc != nil {
		t.Errorf("%s.status.errorDescription = %#v, want nil", section, desc)
	}
	if !wantNullDesc {
		s, ok := desc.(string)
		if !ok || s == "" {
			t.Errorf("%s.status.errorDescription = %#v, want non-empty string", section, desc)
		}
	}
}

func TestYAFaceDIDValidation(t *testing.T) {
	h := newTestHandler(t)

	invalid := []struct {
		name  string
		query string
	}{
		{"missing", ""},
		{"empty", "did="},
		{"spaces", "did=%20%20"},
		{"tab_newline", "did=%09%0A"},
		{"duplicate_first_empty", "did=&DID=valid"},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?"+tc.query)
			assertErrorResponse(t, rec, root, http.StatusBadRequest, "Query parameter 'did' is required")
		})
	}

	valid := []string{
		"did=unknown",
		"did=null",
		"did=abc-123",
		"DID=upper-key",
		"did=%20padded%20",
		"DID=first&did=second",
	}
	for _, q := range valid {
		t.Run("accept_"+q, func(t *testing.T) {
			rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?"+q)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			assertSectionStatus(t, root, "location", 0, 0, true)
			assertSectionStatus(t, root, "weather", 0, 0, true)
			assertSectionStatus(t, root, "exchange", 0, 0, true)
		})
	}
}

func TestYAFaceLatLonValidationAndSkip(t *testing.T) {
	h := newTestHandler(t)

	invalid := []string{
		"did=d1&lat=abc&lon=10",
		"did=d1&lat=10&lon=xyz",
		"did=d1&lat=NaN&lon=10",
		"did=d1&lat=10&lon=nan",
		"did=d1&lat=Inf&lon=10",
		"did=d1&lat=10&lon=-Inf",
		"did=d1&lat=90.1&lon=10",
		"did=d1&lat=-90.1&lon=10",
		"did=d1&lat=10&lon=180.1",
		"did=d1&lat=10&lon=-180.1",
		"did=d1&lon=999",
		"did=d1&lat=%20&lon=10",
		"did=d1&LAT=bad&lat=10&lon=10",
	}
	for _, q := range invalid {
		t.Run(q, func(t *testing.T) {
			rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?"+q)
			assertErrorResponse(t, rec, root, http.StatusBadRequest, "")
		})
	}

	skipCases := []string{
		"did=d1",
		"did=d1&lat=52.52",
		"did=d1&lon=13.405",
		"did=d1&lat=&lon=13.405&wp=OpenWeather",
		"did=d1&lat=52.52&lon=&wp=AppleDarkSky",
		"did=d1&wp=UnknownProvider",
	}
	for _, q := range skipCases {
		t.Run("skip_"+q, func(t *testing.T) {
			rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?"+q)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			assertSectionStatus(t, root, "location", 0, 0, true)
			assertSectionStatus(t, root, "weather", 0, 0, true)
		})
	}

	// Boundary coordinates are valid and trigger location stub (501) while omitted wp skips weather (0).
	rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&lat=-90&lon=180")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	assertSectionStatus(t, root, "location", -1, http.StatusNotImplemented, false)
	assertSectionStatus(t, root, "weather", 0, 0, true)
}

func TestYAFaceWeatherProviderDispatch(t *testing.T) {
	h := newTestHandler(t)

	for _, wp := range []string{"OpenWeather", "openweather", "AppleDarkSky", "appledarksky", "DarkSky", "DARKSKY"} {
		t.Run("valid_"+wp, func(t *testing.T) {
			rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&lat=48.2&lon=16.37&wp="+wp)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			assertSectionStatus(t, root, "location", -1, http.StatusNotImplemented, false)
			assertSectionStatus(t, root, "weather", -1, http.StatusNotImplemented, false)
		})
	}

	t.Run("empty_wp_skips_weather", func(t *testing.T) {
		rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&lat=48.2&lon=16.37&wp=")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		assertSectionStatus(t, root, "location", -1, http.StatusNotImplemented, false)
		assertSectionStatus(t, root, "weather", 0, 0, true)
	})

	t.Run("unknown_wp_returns_section_error_not_400", func(t *testing.T) {
		rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&lat=48.2&lon=16.37&wp=MeteoGroup")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
		}
		assertSectionStatus(t, root, "location", -1, http.StatusNotImplemented, false)
		assertSectionStatus(t, root, "weather", -1, http.StatusBadRequest, false)
	})
}

func TestYAFaceCurrencyDispatch(t *testing.T) {
	h := newTestHandler(t)

	skipCases := []string{
		"did=d1",
		"did=d1&bc=USD",
		"did=d1&tc=EUR",
		"did=d1&bc=&tc=EUR",
		"did=d1&bc=usd&tc=USD",
		"did=d1&bc=%20eur%20&tc=EUR",
	}
	for _, q := range skipCases {
		t.Run("skip_"+q, func(t *testing.T) {
			rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?"+q)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			assertSectionStatus(t, root, "exchange", 0, 0, true)
		})
	}

	malformed := []string{
		"did=d1&bc=US&tc=EUR",
		"did=d1&bc=USDD&tc=EUR",
		"did=d1&bc=USD&tc=123",
		"did=d1&bc=U$D&tc=EUR",
		"did=d1&bc=%20%20%20&tc=EUR",
	}
	for _, q := range malformed {
		t.Run("malformed_"+q, func(t *testing.T) {
			rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?"+q)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			assertSectionStatus(t, root, "exchange", -1, http.StatusBadRequest, false)
		})
	}

	t.Run("valid_pair_requests_exchange", func(t *testing.T) {
		rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&BC=%20usd%20&tc=eur")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		assertSectionStatus(t, root, "exchange", -1, http.StatusNotImplemented, false)
	})
}

func TestYAFaceIgnoredAndDuplicateParams(t *testing.T) {
	h := newTestHandler(t)

	rec, root := getYAFace(t, h, "/watch-api/v2/YAFace?DID=first&did=second&apiToken=secret&wapikey=other&unknown=1&an=twf&dn=fenix7&av=1.2&fw=10.0&ciqv=4.2&WP=DarkSky&wp=BadProvider&BC=USD&bc=BAD&TC=EUR&tc=BAD")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
	}
	assertSectionStatus(t, root, "location", 0, 0, true)
	assertSectionStatus(t, root, "weather", 0, 0, true)
	assertSectionStatus(t, root, "exchange", -1, http.StatusNotImplemented, false)

	// Confirm duplicate WP/BC/TC pick first value even when coords are present.
	rec2, root2 := getYAFace(t, h, "/watch-api/v2/YAFace?did=d1&LAT=52.5&lat=999&LON=13.4&lon=999&WP=DarkSky&wp=Bad&BC=USD&bc=BAD&TC=EUR&tc=BAD")
	if rec2.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body = %s", rec2.Code, rec2.Body.String())
	}
	assertSectionStatus(t, root2, "location", -1, http.StatusNotImplemented, false)
	assertSectionStatus(t, root2, "weather", -1, http.StatusNotImplemented, false)
	assertSectionStatus(t, root2, "exchange", -1, http.StatusNotImplemented, false)
}

func TestParseWatchQueryMetadataAndPreservation(t *testing.T) {
	q, errDesc := parseWatchQuery("DID=%20DevA%20&did=DevB&AN=twf&dn=%20%20&av=2.1&fw=15.0&ciqv=&lat=52.5&lon=13.4&wp=darksky&bc=%20eur%20&tc=usd")
	if errDesc != "" {
		t.Fatalf("unexpected error: %s", errDesc)
	}
	if q.deviceID != " DevA " {
		t.Errorf("deviceID = %q, want %q (never trimmed, case-sensitive, first value wins)", q.deviceID, " DevA ")
	}
	if q.appName != "twf" || q.deviceName != "" || q.faceVersion != "2.1" || q.frameworkVersion != "15.0" || q.ciqVersion != "" {
		t.Errorf("unexpected metadata: %+v", q)
	}
	if !q.hasCoords || q.lat != 52.5 || q.lon != 13.4 {
		t.Errorf("unexpected coords: %+v", q)
	}
	if q.weatherProvider != "AppleDarkSky" || q.weatherErr != "" {
		t.Errorf("unexpected weather: provider=%q err=%q", q.weatherProvider, q.weatherErr)
	}
	if !q.hasExchange || q.baseCurrency != "EUR" || q.targetCurrency != "USD" || q.exchangeErr != "" {
		t.Errorf("unexpected exchange: %+v", q)
	}
}
