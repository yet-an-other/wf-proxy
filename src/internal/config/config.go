package config

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
)

const NoneSentinel = "none"

// Config holds base runtime, telemetry, and S3 event sink configuration validated at startup.
type Config struct {
	Env                string
	ListenAddr         string
	LogLevel           string
	RefInterval        int
	PodName            string
	GeoapifyAPIKey     string
	OpenWeatherAPIKey  string
	TwelveDataAPIKey   string
	S3Bucket           string
	AWSRegion          string
	AWSAccessKeyID     string
	AWSSecretAccessKey string
	S3Endpoint         string
	OTELEndpoint       string
	OTELHeaders        string
}

// Load reads and validates configuration from process environment variables.
func Load() (Config, error) {
	return LoadFrom(os.Getenv)
}

// LoadFrom reads and validates configuration using getenv.
func LoadFrom(getenv func(string) string) (Config, error) {
	cfg := Config{
		Env:                defaultIfEmpty(getenv("ENV"), "local"),
		ListenAddr:         defaultIfEmpty(getenv("LISTEN_ADDR"), ":8080"),
		LogLevel:           defaultIfEmpty(getenv("LOG_LEVEL"), "info"),
		PodName:            strings.TrimSpace(getenv("POD_NAME")),
		GeoapifyAPIKey:     strings.TrimSpace(getenv("GEOAPIFY_API_KEY")),
		OpenWeatherAPIKey:  strings.TrimSpace(getenv("OPENWEATHER_API_KEY")),
		TwelveDataAPIKey:   strings.TrimSpace(getenv("TWELVEDATA_API_KEY")),
		S3Bucket:           strings.TrimSpace(getenv("S3_BUCKET")),
		AWSRegion:          defaultIfEmpty(getenv("AWS_REGION"), "eu-central-1"),
		AWSAccessKeyID:     strings.TrimSpace(getenv("AWS_ACCESS_KEY_ID")),
		AWSSecretAccessKey: strings.TrimSpace(getenv("AWS_SECRET_ACCESS_KEY")),
		S3Endpoint:         strings.TrimSpace(getenv("S3_ENDPOINT")),
		OTELEndpoint:       strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_ENDPOINT")),
		OTELHeaders:        strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_HEADERS")),
	}

	switch cfg.Env {
	case "prod", "staging", "local":
	default:
		return Config{}, fmt.Errorf("ENV must be prod, staging, or local (got %q)", cfg.Env)
	}

	if strings.TrimSpace(cfg.ListenAddr) == "" {
		return Config{}, fmt.Errorf("LISTEN_ADDR must be non-empty")
	}

	switch cfg.LogLevel {
	case "debug", "info", "warn":
	default:
		return Config{}, fmt.Errorf("LOG_LEVEL must be debug, info, or warn (got %q)", cfg.LogLevel)
	}

	refRaw := defaultIfEmpty(getenv("REF_INTERVAL"), "15")
	ref, err := strconv.Atoi(refRaw)
	if err != nil || ref <= 0 {
		return Config{}, fmt.Errorf("REF_INTERVAL must be a positive integer (got %q)", refRaw)
	}
	cfg.RefInterval = ref

	if err := validateAPIKey("GEOAPIFY_API_KEY", cfg.GeoapifyAPIKey, cfg.Env); err != nil {
		return Config{}, err
	}
	if err := validateAPIKey("OPENWEATHER_API_KEY", cfg.OpenWeatherAPIKey, cfg.Env); err != nil {
		return Config{}, err
	}
	if err := validateAPIKey("TWELVEDATA_API_KEY", cfg.TwelveDataAPIKey, cfg.Env); err != nil {
		return Config{}, err
	}

	if cfg.S3Bucket == "" {
		return Config{}, fmt.Errorf("S3_BUCKET is required (set to %q to disable outside prod)", NoneSentinel)
	}
	if cfg.S3Bucket == NoneSentinel {
		if cfg.Env == "prod" {
			return Config{}, fmt.Errorf("S3_BUCKET=%q is not allowed when ENV=prod", NoneSentinel)
		}
	} else {
		if cfg.AWSRegion == "" {
			return Config{}, fmt.Errorf("AWS_REGION must be non-empty when S3_BUCKET is enabled")
		}
		if cfg.AWSAccessKeyID == "" {
			return Config{}, fmt.Errorf("AWS_ACCESS_KEY_ID is required when S3_BUCKET is enabled")
		}
		if cfg.AWSSecretAccessKey == "" {
			return Config{}, fmt.Errorf("AWS_SECRET_ACCESS_KEY is required when S3_BUCKET is enabled")
		}
		if cfg.S3Endpoint != "" {
			u, err := url.Parse(cfg.S3Endpoint)
			if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return Config{}, fmt.Errorf("S3_ENDPOINT must be a valid http(s) URL (got %q)", cfg.S3Endpoint)
			}
		}
	}

	if cfg.OTELEndpoint == "" {
		return Config{}, fmt.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT is required (set to %q to disable outside prod)", NoneSentinel)
	}
	if cfg.OTELEndpoint == NoneSentinel {
		if cfg.Env == "prod" {
			return Config{}, fmt.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT=%q is not allowed when ENV=prod", NoneSentinel)
		}
		return cfg, nil
	}
	u, err := url.Parse(cfg.OTELEndpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Config{}, fmt.Errorf("OTEL_EXPORTER_OTLP_ENDPOINT must be a valid http(s) URL (got %q)", cfg.OTELEndpoint)
	}
	if cfg.OTELHeaders == "" {
		return Config{}, fmt.Errorf("OTEL_EXPORTER_OTLP_HEADERS is required when OTEL_EXPORTER_OTLP_ENDPOINT is enabled")
	}

	return cfg, nil
}

// GeoapifyEnabled reports whether Geoapify reverse geocoding is enabled.
func (c Config) GeoapifyEnabled() bool {
	return c.GeoapifyAPIKey != NoneSentinel
}

// OpenWeatherEnabled reports whether OpenWeatherMap weather lookup is enabled.
func (c Config) OpenWeatherEnabled() bool {
	return c.OpenWeatherAPIKey != NoneSentinel
}

// TwelveDataEnabled reports whether TwelveData FX lookup is enabled.
func (c Config) TwelveDataEnabled() bool {
	return c.TwelveDataAPIKey != NoneSentinel
}

// S3Enabled reports whether S3 Watch Usage Event uploads are enabled.
func (c Config) S3Enabled() bool {
	return c.S3Bucket != NoneSentinel
}

// OTLPEnabled reports whether OTLP metrics and logs push is enabled.
func (c Config) OTLPEnabled() bool {
	return c.OTELEndpoint != NoneSentinel
}

// SlogLevel returns the slog.Level for c.LogLevel.
func (c Config) SlogLevel() slog.Level {
	switch c.LogLevel {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	default:
		return slog.LevelInfo
	}
}

func validateAPIKey(name, val, env string) error {
	if val == "" {
		return fmt.Errorf("%s is required (set to %q to disable outside prod)", name, NoneSentinel)
	}
	if val == NoneSentinel && env == "prod" {
		return fmt.Errorf("%s=%q is not allowed when ENV=prod", name, NoneSentinel)
	}
	return nil
}

func defaultIfEmpty(val, fallback string) string {
	val = strings.TrimSpace(val)
	if val == "" {
		return fallback
	}
	return val
}
