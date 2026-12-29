package config

import (
	"log/slog"
	"maps"
	"strings"
	"testing"
)

func envGetter(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func validLocalEnv(overrides map[string]string) map[string]string {
	m := map[string]string{
		"GEOAPIFY_API_KEY":            "none",
		"OPENWEATHER_API_KEY":         "none",
		"TWELVEDATA_API_KEY":          "none",
		"S3_BUCKET":                   "none",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "none",
	}
	maps.Copy(m, overrides)
	return m
}

func validProdEnv(overrides map[string]string) map[string]string {
	m := map[string]string{
		"ENV":                         "prod",
		"LISTEN_ADDR":                 ":9090",
		"LOG_LEVEL":                   "warn",
		"REF_INTERVAL":                "10",
		"GEOAPIFY_API_KEY":            "geoapify-live-key",
		"OPENWEATHER_API_KEY":         "openweather-live-key",
		"TWELVEDATA_API_KEY":          "twelvedata-live-key",
		"S3_BUCKET":                   "ib.wf-proxy-events",
		"AWS_ACCESS_KEY_ID":           "AKIAEXAMPLE",
		"AWS_SECRET_ACCESS_KEY":       "SECRETEXAMPLE",
		"OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp-gateway-prod-eu-west-2.grafana.net/otlp",
		"OTEL_EXPORTER_OTLP_HEADERS":  "Authorization=Basic%20abc",
	}
	maps.Copy(m, overrides)
	return m
}

func TestLoadFromDefaultsAndNoneSentinel(t *testing.T) {
	cfg, err := LoadFrom(envGetter(validLocalEnv(nil)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.Env != "local" {
		t.Errorf("Env = %q, want local", cfg.Env)
	}
	if cfg.ListenAddr != ":8080" {
		t.Errorf("ListenAddr = %q, want :8080", cfg.ListenAddr)
	}
	if cfg.LogLevel != "info" || cfg.SlogLevel() != slog.LevelInfo {
		t.Errorf("LogLevel = %q, want info", cfg.LogLevel)
	}
	if cfg.RefInterval != 15 {
		t.Errorf("RefInterval = %d, want 15", cfg.RefInterval)
	}
	if cfg.AWSRegion != "eu-central-1" {
		t.Errorf("AWSRegion = %q, want eu-central-1", cfg.AWSRegion)
	}
	if cfg.GeoapifyEnabled() {
		t.Errorf("GeoapifyEnabled = true, want false")
	}
	if cfg.OpenWeatherEnabled() {
		t.Errorf("OpenWeatherEnabled = true, want false")
	}
	if cfg.TwelveDataEnabled() {
		t.Errorf("TwelveDataEnabled = true, want false")
	}
	if cfg.S3Enabled() {
		t.Errorf("S3Enabled = true, want false")
	}
	if cfg.OTLPEnabled() {
		t.Errorf("OTLPEnabled = true, want false")
	}

	// "none" is also allowed in staging.
	cfg, err = LoadFrom(envGetter(validLocalEnv(map[string]string{
		"ENV":          "staging",
		"LOG_LEVEL":    "debug",
		"REF_INTERVAL": "30",
		"POD_NAME":     "wf-proxy-0",
	})))
	if err != nil {
		t.Fatalf("staging none unexpected error: %v", err)
	}
	if cfg.RefInterval != 30 || cfg.PodName != "wf-proxy-0" || cfg.SlogLevel() != slog.LevelDebug {
		t.Errorf("unexpected staging config: %+v", cfg)
	}
}

func TestLoadFromValidProd(t *testing.T) {
	cfg, err := LoadFrom(envGetter(validProdEnv(nil)))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.GeoapifyEnabled() {
		t.Errorf("GeoapifyEnabled = false, want true")
	}
	if !cfg.OpenWeatherEnabled() {
		t.Errorf("OpenWeatherEnabled = false, want true")
	}
	if !cfg.TwelveDataEnabled() {
		t.Errorf("TwelveDataEnabled = false, want true")
	}
	if !cfg.S3Enabled() {
		t.Errorf("S3Enabled = false, want true")
	}
	if !cfg.OTLPEnabled() {
		t.Errorf("OTLPEnabled = false, want true")
	}
	if cfg.SlogLevel() != slog.LevelWarn {
		t.Errorf("SlogLevel = %v, want warn", cfg.SlogLevel())
	}
}

func TestLoadFromValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "missing GEOAPIFY_API_KEY",
			env:  validLocalEnv(map[string]string{"GEOAPIFY_API_KEY": ""}),
			want: "GEOAPIFY_API_KEY",
		},
		{
			name: "GEOAPIFY_API_KEY none rejected in prod",
			env:  validProdEnv(map[string]string{"GEOAPIFY_API_KEY": "none"}),
			want: "GEOAPIFY_API_KEY",
		},
		{
			name: "missing OPENWEATHER_API_KEY",
			env:  validLocalEnv(map[string]string{"OPENWEATHER_API_KEY": ""}),
			want: "OPENWEATHER_API_KEY",
		},
		{
			name: "OPENWEATHER_API_KEY none rejected in prod",
			env:  validProdEnv(map[string]string{"OPENWEATHER_API_KEY": "none"}),
			want: "OPENWEATHER_API_KEY",
		},
		{
			name: "missing TWELVEDATA_API_KEY",
			env:  validLocalEnv(map[string]string{"TWELVEDATA_API_KEY": ""}),
			want: "TWELVEDATA_API_KEY",
		},
		{
			name: "TWELVEDATA_API_KEY none rejected in prod",
			env:  validProdEnv(map[string]string{"TWELVEDATA_API_KEY": "none"}),
			want: "TWELVEDATA_API_KEY",
		},
		{
			name: "missing S3 bucket",
			env:  validLocalEnv(map[string]string{"S3_BUCKET": ""}),
			want: "S3_BUCKET",
		},
		{
			name: "S3 none rejected in prod",
			env:  validProdEnv(map[string]string{"S3_BUCKET": "none"}),
			want: "S3_BUCKET",
		},
		{
			name: "missing AWS_ACCESS_KEY_ID when S3 enabled",
			env: validLocalEnv(map[string]string{
				"S3_BUCKET":             "ib.wf-proxy-events",
				"AWS_SECRET_ACCESS_KEY": "secret",
			}),
			want: "AWS_ACCESS_KEY_ID",
		},
		{
			name: "missing AWS_SECRET_ACCESS_KEY when S3 enabled",
			env: validLocalEnv(map[string]string{
				"S3_BUCKET":         "ib.wf-proxy-events",
				"AWS_ACCESS_KEY_ID": "key",
			}),
			want: "AWS_SECRET_ACCESS_KEY",
		},
		{
			name: "invalid S3_ENDPOINT URL",
			env: validLocalEnv(map[string]string{
				"S3_BUCKET":             "ib.wf-proxy-events",
				"AWS_ACCESS_KEY_ID":     "key",
				"AWS_SECRET_ACCESS_KEY": "secret",
				"S3_ENDPOINT":           "not-a-url",
			}),
			want: "S3_ENDPOINT",
		},
		{
			name: "missing OTLP endpoint",
			env:  validLocalEnv(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": ""}),
			want: "OTEL_EXPORTER_OTLP_ENDPOINT",
		},
		{
			name: "blank OTLP endpoint",
			env:  validLocalEnv(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "   "}),
			want: "OTEL_EXPORTER_OTLP_ENDPOINT",
		},
		{
			name: "none rejected in prod",
			env:  validProdEnv(map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "none"}),
			want: "ENV=prod",
		},
		{
			name: "invalid OTLP endpoint URL",
			env: validLocalEnv(map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT": "not-a-url",
				"OTEL_EXPORTER_OTLP_HEADERS":  "Authorization=Basic%20abc",
			}),
			want: "valid http(s) URL",
		},
		{
			name: "missing OTLP headers when enabled",
			env: validLocalEnv(map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT": "https://example.com/otlp",
			}),
			want: "OTEL_EXPORTER_OTLP_HEADERS",
		},
		{
			name: "invalid ENV",
			env:  validLocalEnv(map[string]string{"ENV": "dev"}),
			want: "ENV",
		},
		{
			name: "invalid LOG_LEVEL",
			env:  validLocalEnv(map[string]string{"LOG_LEVEL": "error"}),
			want: "LOG_LEVEL",
		},
		{
			name: "zero REF_INTERVAL",
			env:  validLocalEnv(map[string]string{"REF_INTERVAL": "0"}),
			want: "REF_INTERVAL",
		},
		{
			name: "negative REF_INTERVAL",
			env:  validLocalEnv(map[string]string{"REF_INTERVAL": "-5"}),
			want: "REF_INTERVAL",
		},
		{
			name: "non-integer REF_INTERVAL",
			env:  validLocalEnv(map[string]string{"REF_INTERVAL": "15m"}),
			want: "REF_INTERVAL",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := LoadFrom(envGetter(tc.env))
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
		})
	}
}
