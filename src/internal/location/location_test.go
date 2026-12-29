package location

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestAlpha2ToAlpha3(t *testing.T) {
	valid := map[string]string{
		"at":   "AUT",
		"AT":   "AUT",
		"de":   "DEU",
		"us":   "USA",
		"gb":   "GBR",
		"fr":   "FRA",
		"jp":   "JPN",
		"ua":   "UKR",
		"ch":   "CHE",
		"aq":   "ATA",
		"bq":   "BES",
		"cw":   "CUW",
		"sx":   "SXM",
		"ss":   "SSD",
		"ps":   "PSE",
		"tw":   "TWN",
		" de ": "DEU",
	}
	for in, want := range valid {
		if got := Alpha2ToAlpha3(in); got != want {
			t.Errorf("Alpha2ToAlpha3(%q) = %q, want %q", in, got, want)
		}
	}

	// User-assigned ranges: AA, QM-QZ, XA-XZ (including XK), ZZ must return "".
	var rejected []string
	rejected = append(rejected, "AA", "aa", "ZZ", "zz", "XK", "xk", "", "D", "DEU", "12", "99", "ÜA")
	for c := byte('M'); c <= 'Z'; c++ {
		rejected = append(rejected, string([]byte{'Q', c}))
	}
	for c := byte('A'); c <= 'Z'; c++ {
		rejected = append(rejected, string([]byte{'X', c}))
	}
	for _, in := range rejected {
		if got := Alpha2ToAlpha3(in); got != "" {
			t.Errorf("Alpha2ToAlpha3(%q) = %q, want empty", in, got)
		}
	}
}

func TestLocalityPrecedenceAndDisplayName(t *testing.T) {
	tests := []struct {
		name         string
		body         string
		wantCity     *string
		wantLocality string
		wantCountry  string
		wantCode     string
	}{
		{
			name:         "city wins over all lower fields",
			body:         `{"features":[{"properties":{"city":"Vienna","town":"T","village":"V","hamlet":"H","municipality":"M","suburb":"Sub","county":"C","state":"S","country":"Austria","country_code":"at"}}]}`,
			wantCity:     strPtr("Vienna, Austria"),
			wantLocality: "Vienna",
			wantCountry:  "Austria",
			wantCode:     "AUT",
		},
		{
			name:         "town fallback",
			body:         `{"features":[{"properties":{"town":"Smalltown","village":"V","country":"Germany","country_code":"de"}}]}`,
			wantCity:     strPtr("Smalltown, Germany"),
			wantLocality: "Smalltown",
			wantCountry:  "Germany",
			wantCode:     "DEU",
		},
		{
			name:         "village fallback",
			body:         `{"features":[{"properties":{"village":"Hallstatt","hamlet":"H","country":"Austria","country_code":"at"}}]}`,
			wantCity:     strPtr("Hallstatt, Austria"),
			wantLocality: "Hallstatt",
			wantCountry:  "Austria",
			wantCode:     "AUT",
		},
		{
			name:         "hamlet fallback",
			body:         `{"features":[{"properties":{"hamlet":"TinyHamlet","municipality":"M","country":"France","country_code":"fr"}}]}`,
			wantCity:     strPtr("TinyHamlet, France"),
			wantLocality: "TinyHamlet",
			wantCountry:  "France",
			wantCode:     "FRA",
		},
		{
			name:         "municipality fallback",
			body:         `{"features":[{"properties":{"municipality":"Muni","suburb":"Sub","country":"Spain","country_code":"es"}}]}`,
			wantCity:     strPtr("Muni, Spain"),
			wantLocality: "Muni",
			wantCountry:  "Spain",
			wantCode:     "ESP",
		},
		{
			name:         "suburb fallback",
			body:         `{"features":[{"properties":{"suburb":"Kreuzberg","county":"C","country":"Germany","country_code":"de"}}]}`,
			wantCity:     strPtr("Kreuzberg, Germany"),
			wantLocality: "Kreuzberg",
			wantCountry:  "Germany",
			wantCode:     "DEU",
		},
		{
			name:         "county fallback",
			body:         `{"features":[{"properties":{"county":"Orange County","state":"California","country":"United States","country_code":"us"}}]}`,
			wantCity:     strPtr("Orange County, United States"),
			wantLocality: "Orange County",
			wantCountry:  "United States",
			wantCode:     "USA",
		},
		{
			name:         "state fallback",
			body:         `{"features":[{"properties":{"state":"Bavaria","country":"Germany","country_code":"de"}}]}`,
			wantCity:     strPtr("Bavaria, Germany"),
			wantLocality: "Bavaria",
			wantCountry:  "Germany",
			wantCode:     "DEU",
		},
		{
			name:         "locality only has no dangling trailing comma",
			body:         `{"features":[{"properties":{"city":"Pristina","country":"","country_code":"xk"}}]}`,
			wantCity:     strPtr("Pristina"),
			wantLocality: "Pristina",
			wantCountry:  "",
			wantCode:     "",
		},
		{
			name:         "country only",
			body:         `{"features":[{"properties":{"country":"Antarctica","country_code":"aq"}}]}`,
			wantCity:     strPtr("Antarctica"),
			wantLocality: "",
			wantCountry:  "Antarctica",
			wantCode:     "ATA",
		},
		{
			name:         "open ocean empty features",
			body:         `{"features":[]}`,
			wantCity:     nil,
			wantLocality: "",
			wantCountry:  "",
			wantCode:     "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			r := New(Config{
				APIKey:  "test-key",
				Enabled: true,
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})

			res := r.Resolve(context.Background(), 48.2082, 16.3738)
			if res.Source != "remote" || res.ErrorCode != 0 {
				t.Fatalf("unexpected result: %+v", res)
			}
			loc := res.Location
			if (loc.DisplayName == nil) != (tc.wantCity == nil) || (loc.DisplayName != nil && *loc.DisplayName != *tc.wantCity) {
				t.Errorf("DisplayName = %v, want %v", loc.DisplayName, tc.wantCity)
			}
			if loc.LocalityName != tc.wantLocality {
				t.Errorf("LocalityName = %q, want %q", loc.LocalityName, tc.wantLocality)
			}
			if loc.CountryName != tc.wantCountry {
				t.Errorf("CountryName = %q, want %q", loc.CountryName, tc.wantCountry)
			}
			if loc.CountryCode != tc.wantCode {
				t.Errorf("CountryCode = %q, want %q", loc.CountryCode, tc.wantCode)
			}
		})
	}
}

func TestRoundingOpenOceanCachingAndStaleIfError(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	var calls atomic.Int32
	var failUpstream atomic.Bool
	var lastQuery atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		lastQuery.Store(r.URL.RawQuery)
		if failUpstream.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("lat") == "0.000" && r.URL.Query().Get("lon") == "0.000" {
			_, _ = w.Write([]byte(`{"features":[]}`))
			return
		}
		_, _ = w.Write([]byte(`{"features":[{"properties":{"city":"Berlin","country":"Germany","country_code":"de"}}]}`))
	}))
	defer srv.Close()

	r := New(Config{
		APIKey:  "secret-geo-key",
		Enabled: true,
		BaseURL: srv.URL,
		Client:  srv.Client(),
		Now:     func() time.Time { return now },
	})

	// 1. First request rounds 52.5204, 13.4054 -> 52.520, 13.405.
	res := r.Resolve(context.Background(), 52.5204, 13.4054)
	if res.Source != "remote" || res.Location.DisplayName == nil || *res.Location.DisplayName != "Berlin, Germany" {
		t.Fatalf("got %+v, want remote Berlin, Germany", res)
	}
	wantQ := "lon=13.405&lat=52.520&apiKey=secret-geo-key"
	if gotQ := lastQuery.Load().(string); gotQ != wantQ {
		t.Errorf("upstream query = %q, want %q", gotQ, wantQ)
	}

	// 2. Nearby coordinate rounding to same 0.001° grid cell hits cache.
	res = r.Resolve(context.Background(), 52.5196, 13.4046)
	if res.Source != "cache" || calls.Load() != 1 {
		t.Fatalf("expected cache hit with 1 call, got %+v calls=%d", res, calls.Load())
	}

	// 3. Open ocean (-0.0001, -0.0001 -> 0.000, 0.000) is cached as valid statusCode 1 with nil DisplayName.
	res = r.Resolve(context.Background(), -0.0001, -0.0001)
	if res.Source != "remote" || res.Location.DisplayName != nil || calls.Load() != 2 {
		t.Fatalf("open ocean miss got %+v calls=%d", res, calls.Load())
	}
	res = r.Resolve(context.Background(), 0.0001, 0.0001)
	if res.Source != "cache" || res.Location.DisplayName != nil || calls.Load() != 2 {
		t.Fatalf("open ocean cache hit got %+v calls=%d", res, calls.Load())
	}
	if r.Len() != 2 {
		t.Errorf("Len() = %d, want 2", r.Len())
	}

	// 4. Advance past 7d fresh TTL (8d) and fail upstream with 503 -> stale-if-error.
	now = now.Add(8 * 24 * time.Hour)
	failUpstream.Store(true)
	res = r.Resolve(context.Background(), 52.520, 13.405)
	if res.Source != "stale" || res.ErrorCode != http.StatusServiceUnavailable || res.ErrorReason != "upstream 503" {
		t.Fatalf("stale fallback got %+v", res)
	}
	if res.Location.DisplayName == nil || *res.Location.DisplayName != "Berlin, Germany" {
		t.Errorf("stale location = %+v, want Berlin, Germany", res.Location)
	}
	if res.CacheAge != 8*24*time.Hour {
		t.Errorf("CacheAge = %v, want %v", res.CacheAge, 8*24*time.Hour)
	}
}

func TestDisabledResolverMakesNoHTTPCalls(t *testing.T) {
	var called atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	r := New(Config{
		APIKey:  "none",
		Enabled: false,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})

	res := r.Resolve(context.Background(), 48.2, 16.37)
	if called.Load() {
		t.Fatal("disabled resolver must not call upstream")
	}
	if res.Source != "error" || res.ErrorCode != http.StatusInternalServerError || res.ErrorReason == "" {
		t.Fatalf("got %+v, want error 500", res)
	}
}

func strPtr(s string) *string { return &s }
