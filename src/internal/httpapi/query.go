package httpapi

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
)

type watchQuery struct {
	deviceID         string
	appName          string
	deviceName       string
	faceVersion      string
	frameworkVersion string
	ciqVersion       string

	hasLat, hasLon bool
	lat, lon       float64

	weatherProviderRequested string
	weatherProvider          string
	weatherErr               string

	hasExchange    bool
	baseCurrency   string
	targetCurrency string
	exchangeErr    string
}

func (q watchQuery) hasCoords() bool {
	return q.hasLat && q.hasLon
}

const errMissingDID = "Query parameter 'did' is required"

func parseWatchQuery(rawQuery string) (watchQuery, string) {
	params := parseQueryFirstLower(rawQuery)

	did := params["did"]
	if strings.TrimSpace(did) == "" {
		return watchQuery{}, errMissingDID
	}

	q := watchQuery{
		deviceID:                 did,
		appName:                  strings.TrimSpace(params["an"]),
		deviceName:               strings.TrimSpace(params["dn"]),
		faceVersion:              strings.TrimSpace(params["av"]),
		frameworkVersion:         strings.TrimSpace(params["fw"]),
		ciqVersion:               strings.TrimSpace(params["ciqv"]),
		weatherProviderRequested: strings.TrimSpace(params["wp"]),
		baseCurrency:             strings.TrimSpace(params["bc"]),
		targetCurrency:           strings.TrimSpace(params["tc"]),
		hasLat:                   params["lat"] != "",
		hasLon:                   params["lon"] != "",
	}

	var err error
	if q.hasLat {
		q.lat, err = parseCoord(params["lat"], -90, 90)
		if err != nil {
			return watchQuery{}, "Query parameter 'lat' must be a finite number between -90 and 90"
		}
	}
	if q.hasLon {
		q.lon, err = parseCoord(params["lon"], -180, 180)
		if err != nil {
			return watchQuery{}, "Query parameter 'lon' must be a finite number between -180 and 180"
		}
	}
	if wp := params["wp"]; q.hasCoords() && wp != "" {
		switch strings.ToLower(wp) {
		case "openweather":
			q.weatherProvider = "OpenWeather"
		case "appledarksky", "darksky":
			q.weatherProvider = "AppleDarkSky"
		default:
			q.weatherErr = fmt.Sprintf("Unknown weather provider %q", wp)
		}
	}

	bc, tc := strings.ToUpper(q.baseCurrency), strings.ToUpper(q.targetCurrency)
	validBase, validTarget := isCurrencyCode(bc), isCurrencyCode(tc)
	if validBase {
		q.baseCurrency = bc
	}
	if validTarget {
		q.targetCurrency = tc
	}
	if params["bc"] != "" && params["tc"] != "" && bc != tc {
		if validBase && validTarget {
			q.hasExchange = true
		} else {
			q.exchangeErr = "Invalid currency code"
		}
	}

	return q, ""
}

// parseQueryFirstLower preserves raw query order so mixed-case duplicate keys
// deterministically pick the first value.
func parseQueryFirstLower(rawQuery string) map[string]string {
	params := make(map[string]string)
	for rawQuery != "" {
		pair := rawQuery
		if i := strings.IndexByte(pair, '&'); i >= 0 {
			pair, rawQuery = pair[:i], pair[i+1:]
		} else {
			rawQuery = ""
		}
		if pair == "" {
			continue
		}
		key, val, _ := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(key)
		if err != nil {
			continue
		}
		val, err = url.QueryUnescape(val)
		if err != nil {
			continue
		}
		lower := strings.ToLower(key)
		if _, exists := params[lower]; !exists {
			params[lower] = val
		}
	}
	return params
}

func parseCoord(raw string, minVal, maxVal float64) (float64, error) {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < minVal || v > maxVal {
		return 0, fmt.Errorf("invalid coordinate")
	}
	return v, nil
}

func isCurrencyCode(s string) bool {
	return len(s) == 3 &&
		s[0] >= 'A' && s[0] <= 'Z' &&
		s[1] >= 'A' && s[1] <= 'Z' &&
		s[2] >= 'A' && s[2] <= 'Z'
}
