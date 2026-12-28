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

	hasCoords bool
	lat       float64
	lon       float64

	weatherProviderRequested string
	weatherProvider          string
	weatherErr               string

	hasExchange       bool
	baseCurrency      string
	targetCurrency    string
	baseCurrencyRaw   string
	targetCurrencyRaw string
	exchangeErr       string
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
		baseCurrencyRaw:          strings.TrimSpace(params["bc"]),
		targetCurrencyRaw:        strings.TrimSpace(params["tc"]),
	}

	latRaw := params["lat"]
	lonRaw := params["lon"]
	var lat, lon float64
	var err error
	if latRaw != "" {
		lat, err = parseCoord(latRaw, -90, 90)
		if err != nil {
			return watchQuery{}, "Query parameter 'lat' must be a finite number between -90 and 90"
		}
	}
	if lonRaw != "" {
		lon, err = parseCoord(lonRaw, -180, 180)
		if err != nil {
			return watchQuery{}, "Query parameter 'lon' must be a finite number between -180 and 180"
		}
	}
	if latRaw != "" && lonRaw != "" {
		q.hasCoords = true
		q.lat = lat
		q.lon = lon
		if wp := params["wp"]; wp != "" {
			switch strings.ToLower(wp) {
			case "openweather":
				q.weatherProvider = "OpenWeather"
			case "appledarksky", "darksky":
				q.weatherProvider = "AppleDarkSky"
			default:
				q.weatherErr = fmt.Sprintf("Unknown weather provider %q", wp)
			}
		}
	}

	bcRaw := params["bc"]
	tcRaw := params["tc"]
	if bcRaw != "" && tcRaw != "" {
		bc := strings.ToUpper(strings.TrimSpace(bcRaw))
		tc := strings.ToUpper(strings.TrimSpace(tcRaw))
		if bc != tc {
			if !isCurrencyCode(bc) || !isCurrencyCode(tc) {
				q.exchangeErr = "Invalid currency code"
			} else {
				q.hasExchange = true
				q.baseCurrency = bc
				q.targetCurrency = tc
			}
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
