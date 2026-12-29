//go:build live

package parity

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/yet-an-other/wf-proxy/internal/exchange"
	"github.com/yet-an-other/wf-proxy/internal/httpapi"
	"github.com/yet-an-other/wf-proxy/internal/location"
	"github.com/yet-an-other/wf-proxy/internal/weather"
)

const (
	smokeLat = 48.2082
	smokeLon = 16.3738
)

func TestLiveUpstreams(t *testing.T) {
	client := httpapi.NewOutboundClient("live-smoke")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	t.Run("Geoapify", func(t *testing.T) {
		key := envKey("GEOAPIFY_API_KEY")
		if key == "" {
			t.Skip("GEOAPIFY_API_KEY not set")
		}
		r := location.New(location.Config{
			APIKey:  key,
			Enabled: true,
			Client:  client,
		})
		res := r.Resolve(ctx, smokeLat, smokeLon)
		if res.Source != "remote" {
			t.Fatalf("Geoapify source=%q err=%d %q", res.Source, res.ErrorCode, res.ErrorReason)
		}
		if res.Location.LocalityName == "" || res.Location.CountryCode != "AUT" {
			t.Fatalf("unexpected Geoapify location: %+v", res.Location)
		}
	})

	t.Run("AppleWeatherKit", func(t *testing.T) {
		token := envKey("APPLE_WEATHERKIT_TOKEN")
		if token == "" {
			t.Skip("APPLE_WEATHERKIT_TOKEN not set")
		}
		r := weather.New(weather.Config{
			AppleWeatherKitToken:   token,
			AppleWeatherKitEnabled: true,
			Client:                 client,
		})
		res := r.Resolve(ctx, weather.ProviderAppleDarkSky, smokeLat, smokeLon)
		if res.Source != "remote" {
			t.Fatalf("AppleWeatherKit source=%q err=%d %q", res.Source, res.ErrorCode, res.ErrorReason)
		}
		if res.Weather.Provider != weather.ProviderAppleDarkSky || res.Weather.Icon == nil || res.Weather.Pressure <= 0 {
			t.Fatalf("unexpected AppleWeatherKit weather: %+v", res.Weather)
		}
	})

	t.Run("OpenWeather", func(t *testing.T) {
		key := envKey("OPENWEATHER_API_KEY")
		if key == "" {
			t.Skip("OPENWEATHER_API_KEY not set")
		}
		r := weather.New(weather.Config{
			OpenWeatherAPIKey:  key,
			OpenWeatherEnabled: true,
			Client:             client,
		})
		res := r.Resolve(ctx, weather.ProviderOpenWeather, smokeLat, smokeLon)
		if res.Source != "remote" {
			t.Fatalf("OpenWeather source=%q err=%d %q", res.Source, res.ErrorCode, res.ErrorReason)
		}
		if res.Weather.Provider != weather.ProviderOpenWeather || res.Weather.Icon == nil || res.Weather.Pressure <= 0 {
			t.Fatalf("unexpected OpenWeather weather: %+v", res.Weather)
		}
		if res.Weather.TemperatureHigh != nil || res.Weather.TemperatureLow != nil {
			t.Fatalf("OpenWeather expected nil high/low, got %v / %v", res.Weather.TemperatureHigh, res.Weather.TemperatureLow)
		}
	})

	t.Run("TwelveData", func(t *testing.T) {
		key := envKey("TWELVEDATA_API_KEY")
		if key == "" {
			t.Skip("TWELVEDATA_API_KEY not set")
		}
		r := exchange.New(exchange.Config{
			TwelveDataAPIKey:  key,
			TwelveDataEnabled: true,
			Client:            client,
		})
		res := r.Resolve(ctx, "EUR", "USD")
		if res.Source != "remote" {
			t.Fatalf("TwelveData source=%q err=%d %q", res.Source, res.ErrorCode, res.ErrorReason)
		}
		if res.Exchange.Provider != exchange.ProviderTwelveData || res.Exchange.Rate <= 0 {
			t.Fatalf("unexpected TwelveData exchange: %+v", res.Exchange)
		}
	})

	t.Run("Frankfurter", func(t *testing.T) {
		r := exchange.New(exchange.Config{
			TwelveDataEnabled: false,
			Client:            client,
		})
		res := r.Resolve(ctx, "EUR", "USD")
		if res.Source != "remote" {
			t.Fatalf("Frankfurter source=%q err=%d %q", res.Source, res.ErrorCode, res.ErrorReason)
		}
		if res.Exchange.Provider != exchange.ProviderFrankfurter || res.Exchange.Rate <= 0 {
			t.Fatalf("unexpected Frankfurter exchange: %+v", res.Exchange)
		}
	})
}

func envKey(name string) string {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" || v == "none" {
		return ""
	}
	return v
}
