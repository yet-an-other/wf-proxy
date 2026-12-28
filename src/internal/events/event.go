package events

import (
	"math"
	"strings"
	"time"
)

const (
	SourceSkipped = "skipped"
	SourceCache   = "cache"
	SourceStale   = "stale"
	SourceRemote  = "remote"
	SourceError   = "error"

	requestTimeLayout = "2006-01-02T15:04:05.000Z"
	partitionLayout   = "2006-01-02"
)

// WatchUsageEvent is the flat 33-column explicit-null NDJSON record written to S3.
// Fields must never use omitempty.
type WatchUsageEvent struct {
	RequestID                string   `json:"request_id"`
	RequestTime              string   `json:"request_time"`
	DeviceID                 string   `json:"device_id"`
	AppName                  *string  `json:"app_name"`
	DeviceName               *string  `json:"device_name"`
	FaceVersion              *string  `json:"face_version"`
	FrameworkVersion         *string  `json:"framework_version"`
	CIQVersion               *string  `json:"ciq_version"`
	Lat                      *float64 `json:"lat"`
	Lon                      *float64 `json:"lon"`
	LocationDisplayName      *string  `json:"location_display_name"`
	LocalityName             *string  `json:"locality_name"`
	CountryName              *string  `json:"country_name"`
	CountryCode              *string  `json:"country_code"`
	WeatherProviderRequested *string  `json:"weather_provider_requested"`
	WeatherProvider          *string  `json:"weather_provider"`
	Icon                     *string  `json:"icon"`
	Temperature              *float64 `json:"temperature"`
	TemperatureHigh          *float64 `json:"temperature_high"`
	TemperatureLow           *float64 `json:"temperature_low"`
	WindSpeed                *float64 `json:"wind_speed"`
	PrecipProbability        *float64 `json:"precip_probability"`
	Humidity                 *float64 `json:"humidity"`
	Pressure                 *float64 `json:"pressure"`
	BaseCurrency             *string  `json:"base_currency"`
	TargetCurrency           *string  `json:"target_currency"`
	ExchangeRate             *float64 `json:"exchange_rate"`
	ExchangeProvider         *string  `json:"exchange_provider"`
	HTTPStatus               int      `json:"http_status"`
	DurationMS               int64    `json:"duration_ms"`
	LocationSource           string   `json:"location_source"`
	WeatherSource            string   `json:"weather_source"`
	ExchangeSource           string   `json:"exchange_source"`
}

// FormatRequestTime formats t in UTC RFC3339Millis for request_time.
func FormatRequestTime(t time.Time) string {
	return t.UTC().Format(requestTimeLayout)
}

// RoundCoord rounds a coordinate to 0.01° (~1.1 km) for Watch Usage Events.
func RoundCoord(v float64) float64 {
	r := math.Round(v*100) / 100
	if r == 0 {
		return 0
	}
	return r
}

// StringPtr returns a pointer to the trimmed string, or nil when empty/blank.
func StringPtr(s string) *string {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return &s
}

// Float64Ptr returns a pointer to v.
func Float64Ptr(v float64) *float64 {
	return &v
}

func (e WatchUsageEvent) partitionDate(fallback time.Time) string {
	if len(e.RequestTime) >= len(partitionLayout) {
		if t, err := time.Parse(requestTimeLayout, e.RequestTime); err == nil {
			return t.UTC().Format(partitionLayout)
		}
	}
	return fallback.UTC().Format(partitionLayout)
}
