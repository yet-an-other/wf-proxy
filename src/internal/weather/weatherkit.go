package weather

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
)

type appleWeatherResponse struct {
	CurrentWeather struct {
		Metadata struct {
			ExpireTime string `json:"expireTime"`
		} `json:"metadata"`
		ConditionCode string  `json:"conditionCode"`
		Daylight      *bool   `json:"daylight"`
		Temperature   float64 `json:"temperature"`
		Humidity      float64 `json:"humidity"`
		Pressure      float64 `json:"pressure"`
		WindSpeed     float64 `json:"windSpeed"`
	} `json:"currentWeather"`
	ForecastHourly struct {
		Hours []struct {
			PrecipitationChance float64 `json:"precipitationChance"`
		} `json:"hours"`
	} `json:"forecastHourly"`
	ForecastDaily struct {
		Days []struct {
			TemperatureMax *float64 `json:"temperatureMax"`
			TemperatureMin *float64 `json:"temperatureMin"`
		} `json:"days"`
	} `json:"forecastDaily"`
}

func (r *Resolver) resolveAppleWeatherKit(ctx context.Context, lat, lon float64) Result {
	tz, tzOK := r.lookupTimezone(lon, lat)
	latStr := formatCoord(lat)
	lonStr := formatCoord(lon)
	key := ProviderAppleDarkSky + "|" + latStr + "," + lonStr + "|" + tz

	res, err := r.cache.GetOrFetchTTL(ctx, key, func(fetchCtx context.Context) (Weather, time.Duration, error) {
		return r.fetchAppleWeatherKit(fetchCtx, latStr, lonStr, tz, tzOK)
	})
	return toWeatherResult(res, err)
}

func (r *Resolver) fetchAppleWeatherKit(ctx context.Context, latStr, lonStr, tz string, tzOK bool) (Weather, time.Duration, error) {
	now := r.now().UTC()
	hourlyEnd := now.Add(2 * time.Hour).Format(time.RFC3339)
	dailyEnd := now.Add(48 * time.Hour).Format(time.RFC3339)

	endpoint := fmt.Sprintf(
		"%s/api/v1/weather/en-UK/%s/%s?dataSets=currentWeather,forecastHourly,forecastDaily&timezone=%s&hourlyEnd=%s&dailyEnd=%s",
		r.appleBaseURL,
		latStr,
		lonStr,
		url.QueryEscape(tz),
		url.QueryEscape(hourlyEnd),
		url.QueryEscape(dailyEnd),
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return Weather{}, 0, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream request"}
	}
	req.Header.Set("Authorization", "Bearer "+r.appleToken)

	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		w, failErr := r.failTransport(ctx, ProviderAppleDarkSky, err, time.Since(start))
		return w, 0, failErr
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		r.recordUpstream(ctx, ProviderAppleDarkSky, statusOutcome(resp.StatusCode), time.Since(start))
		return Weather{}, 0, &upstreamError{
			code:   resp.StatusCode,
			reason: fmt.Sprintf("upstream %d", resp.StatusCode),
		}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	dur := time.Since(start)
	if err != nil {
		w, failErr := r.failTransport(ctx, ProviderAppleDarkSky, err, dur)
		return w, 0, failErr
	}

	var payload appleWeatherResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		r.recordUpstream(ctx, ProviderAppleDarkSky, "server_error", dur)
		return Weather{}, 0, &upstreamError{code: http.StatusInternalServerError, reason: "invalid upstream response"}
	}

	r.recordUpstream(ctx, ProviderAppleDarkSky, "ok", dur)

	var ttlCap time.Duration
	if expStr := strings.TrimSpace(payload.CurrentWeather.Metadata.ExpireTime); expStr != "" {
		if expTime, err := time.Parse(time.RFC3339Nano, expStr); err == nil {
			if rem := expTime.Sub(r.now().UTC()); rem > 0 {
				if rem < time.Minute {
					rem = time.Minute
				}
				ttlCap = rem
			}
		}
	}

	return parseAppleWeather(payload, tzOK), ttlCap, nil
}

func parseAppleWeather(resp appleWeatherResponse, tzOK bool) Weather {
	daylight := true
	if resp.CurrentWeather.Daylight != nil {
		daylight = *resp.CurrentWeather.Daylight
	}

	precip := 0.0
	if len(resp.ForecastHourly.Hours) > 0 {
		precip = resp.ForecastHourly.Hours[0].PrecipitationChance
	}

	var tempHigh, tempLow *float64
	if tzOK && len(resp.ForecastDaily.Days) > 0 {
		day := resp.ForecastDaily.Days[0]
		if day.TemperatureMax != nil && day.TemperatureMin != nil {
			hi := *day.TemperatureMax
			lo := *day.TemperatureMin
			tempHigh = &hi
			tempLow = &lo
		}
	}

	return Weather{
		Provider:          ProviderAppleDarkSky,
		Icon:              MapAppleWeatherIcon(resp.CurrentWeather.ConditionCode, daylight),
		PrecipProbability: &precip,
		Temperature:       resp.CurrentWeather.Temperature,
		TemperatureHigh:   tempHigh,
		TemperatureLow:    tempLow,
		WindSpeed:         resp.CurrentWeather.WindSpeed / 3.6,
		Humidity:          resp.CurrentWeather.Humidity,
		Pressure:          resp.CurrentWeather.Pressure,
	}
}

// MapAppleWeatherIcon maps an Apple WeatherKit conditionCode and daylight flag
// to the watchface icon vocabulary, falling back to lowercase kebab-case for
// unknown non-empty codes and nil for empty codes.
func MapAppleWeatherIcon(conditionCode string, daylight bool) *string {
	code := strings.TrimSpace(conditionCode)
	if code == "" {
		return nil
	}

	var mapped string
	switch code {
	case "Clear", "Frigid", "Hot":
		if daylight {
			mapped = "clear-day"
		} else {
			mapped = "clear-night"
		}
	case "MostlyClear", "MostlyCloudy", "PartlyCloudy":
		if daylight {
			mapped = "partly-cloudy-day"
		} else {
			mapped = "partly-cloudy-night"
		}
	case "Haze":
		if daylight {
			mapped = "fog"
		} else {
			mapped = "haze-night"
		}
	case "Cloudy", "WintryMix":
		mapped = "cloudy"
	case "Foggy", "Smoky":
		mapped = "fog"
	case "Breezy", "Windy", "Hurricane", "BlowingDust":
		mapped = "wind"
	case "Drizzle", "Rain", "HeavyRain", "SunShowers", "Hail",
		"ScatteredThunderstorms", "IsolatedThunderstorms", "Thunderstorms", "StrongStorms", "TropicalStorm":
		mapped = "rain"
	case "Sleet", "FreezingDrizzle", "FreezingRain":
		mapped = "sleet"
	case "Flurries", "SunFlurries", "Snow", "HeavySnow", "Blizzard", "BlowingSnow":
		mapped = "snow"
	default:
		mapped = toKebabCase(code)
	}
	return &mapped
}

func toKebabCase(s string) string {
	runes := []rune(s)
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i, r := range runes {
		if r == ' ' || r == '_' || r == '-' {
			if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
				b.WriteByte('-')
			}
			continue
		}
		if unicode.IsUpper(r) {
			if i > 0 {
				prev := runes[i-1]
				nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
				if (unicode.IsLower(prev) || unicode.IsDigit(prev)) || (unicode.IsUpper(prev) && nextLower) {
					if b.Len() > 0 && b.String()[b.Len()-1] != '-' {
						b.WriteByte('-')
					}
				}
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
