package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yet-an-other/wf-proxy/internal/events"
	"github.com/yet-an-other/wf-proxy/internal/exchange"
	"github.com/yet-an-other/wf-proxy/internal/location"
	"github.com/yet-an-other/wf-proxy/internal/ratelimit"
	"github.com/yet-an-other/wf-proxy/internal/telemetry"
	"github.com/yet-an-other/wf-proxy/internal/weather"
)

const (
	defaultVersion     = "dev"
	defaultRefInterval = 15
	slowRequestThresh  = 2 * time.Second
	requestDeadline    = 6 * time.Second
)

// LocationResolver resolves coordinates to a Location.
type LocationResolver interface {
	Resolve(ctx context.Context, lat, lon float64) location.Result
}

// WeatherResolver resolves coordinates and provider name to Weather.
type WeatherResolver interface {
	Resolve(ctx context.Context, provider string, lat, lon float64) weather.Result
}

// ExchangeResolver resolves currency pairs to an Exchange rate.
type ExchangeResolver interface {
	Resolve(ctx context.Context, base, target string) exchange.Result
}

// WatchResponse is the top-level JSON envelope for GET /watch-api/v2/YAFace.
type WatchResponse struct {
	RequestID     string          `json:"requestId"`
	ServerVersion string          `json:"serverVersion"`
	RefInterval   int             `json:"ref-interval"`
	Location      LocationSection `json:"location"`
	Weather       WeatherSection  `json:"weather"`
	Exchange      ExchangeSection `json:"exchange"`
}

// LocationSection holds resolved location data without leaked requestId.
type LocationSection struct {
	CityName     *string       `json:"cityName"`
	LocalityName string        `json:"localityName"`
	CountryName  string        `json:"countryName"`
	CountryCode  string        `json:"countryCode"`
	Status       RequestStatus `json:"status"`
}

// WeatherSection holds weather data without leaked requestId.
type WeatherSection struct {
	WeatherProvider   *string       `json:"weatherProvider"`
	Icon              *string       `json:"icon"`
	PrecipProbability float64       `json:"precipProbability"`
	Temperature       float64       `json:"temperature"`
	TemperatureHigh   *float64      `json:"temperatureHigh"`
	TemperatureLow    *float64      `json:"temperatureLow"`
	WindSpeed         float64       `json:"windSpeed"`
	Humidity          float64       `json:"humidity"`
	Pressure          float64       `json:"pressure"`
	Status            RequestStatus `json:"status"`
}

// ExchangeSection holds exchange rate data without leaked requestId or remoteSource.
type ExchangeSection struct {
	ExchangeRate float64       `json:"exchangeRate"`
	Status       RequestStatus `json:"status"`
}

// RequestStatus reports per-section outcome. Only Stale and CacheAgeSeconds use omitempty.
type RequestStatus struct {
	StatusCode       int     `json:"statusCode"`
	ErrorDescription *string `json:"errorDescription"`
	ErrorCode        int     `json:"errorCode"`
	Stale            bool    `json:"stale,omitempty"`
	CacheAgeSeconds  *int    `json:"cacheAgeSeconds,omitempty"`
}

// ErrorResponse is the JSON error envelope for 400, 429, 500, and 503 responses.
type ErrorResponse struct {
	StatusCode    int     `json:"statusCode"`
	StatusMessage *string `json:"statusMessage"`
	Description   *string `json:"description"`
	TraceID       *string `json:"traceId"`
	ServerVersion string  `json:"serverVersion"`
}

type readyResponse struct {
	Status        string `json:"status"`
	ServerVersion string `json:"serverVersion"`
}

// Config configures a Handler. Zero values pick local defaults.
type Config struct {
	Version     string
	ProcessID   string
	RefInterval int
	Logger      *slog.Logger
	Telemetry   *telemetry.Telemetry
	EventSink   *events.Sink
	RateLimiter *ratelimit.Limiter
	Location    LocationResolver
	Weather     WeatherResolver
	Exchange    ExchangeResolver
}

// Handler serves watchface and health endpoints with panic recovery and structured logs.
type Handler struct {
	version      string
	processID    string
	refInterval  int
	logger       *slog.Logger
	telemetry    *telemetry.Telemetry
	eventSink    *events.Sink
	rateLimiter  *ratelimit.Limiter
	location     LocationResolver
	weather      WeatherResolver
	exchange     ExchangeResolver
	ready        atomic.Bool
	seq          atomic.Uint64
	handleYAFace func(w http.ResponseWriter, r *http.Request, requestID string, start time.Time, ev **events.WatchUsageEvent)
}

// New constructs a ready Handler.
func New(cfg Config) *Handler {
	version := cfg.Version
	if version == "" {
		version = defaultVersion
	}
	processID := cfg.ProcessID
	if processID == "" {
		processID = NewProcessID()
	}
	refInterval := cfg.RefInterval
	if refInterval <= 0 {
		refInterval = defaultRefInterval
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	h := &Handler{
		version:     version,
		processID:   processID,
		refInterval: refInterval,
		logger:      logger,
		telemetry:   cfg.Telemetry,
		eventSink:   cfg.EventSink,
		rateLimiter: cfg.RateLimiter,
		location:    cfg.Location,
		weather:     cfg.Weather,
		exchange:    cfg.Exchange,
	}
	h.ready.Store(true)
	h.handleYAFace = h.serveYAFace
	return h
}

// NewProcessID returns a random 8-character lowercase hex process identifier.
func NewProcessID() string {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b[:])
}

// ProcessID returns this handler's process identifier.
func (h *Handler) ProcessID() string {
	return h.processID
}

// SetReady updates readiness for /health/ready and /watch-api/health.
func (h *Handler) SetReady(ready bool) {
	h.ready.Store(ready)
}

// NextRequestID returns "<processID>-<8-char hex seq>".
func (h *Handler) NextRequestID() string {
	return fmt.Sprintf("%s-%08x", h.processID, h.seq.Add(1))
}

// ServeHTTP dispatches routes case-insensitively for /watch-api/v2/YAFace aliases.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if isYAFacePath(path) {
		h.serveInstrumented(w, r, "/watch-api/v2/YAFace", func(rw http.ResponseWriter, req *http.Request) {
			if req.Method != http.MethodGet {
				rw.Header().Set("Allow", http.MethodGet)
				rw.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			h.serveWithRecovery(rw, req, "/watch-api/v2/YAFace", h.handleYAFace)
		})
		return
	}

	// Exclude internal kubelet probes from HTTP request/duration metrics.
	if r.Method == http.MethodGet && (path == "/health/live" || path == "/health/ready") {
		if path == "/health/live" {
			writePlain(w, http.StatusOK, "Healthy")
			return
		}
		if h.ready.Load() {
			h.writeJSON(w, http.StatusOK, readyResponse{Status: "Healthy", ServerVersion: h.version})
		} else {
			h.writeJSON(w, http.StatusServiceUnavailable, readyResponse{Status: "Unhealthy", ServerVersion: h.version})
		}
		return
	}

	if r.Method == http.MethodGet && path == "/watch-api/health" {
		h.serveInstrumented(w, r, "/watch-api/health", func(rw http.ResponseWriter, _ *http.Request) {
			if h.ready.Load() {
				writePlain(rw, http.StatusOK, "ok")
			} else {
				writePlain(rw, http.StatusServiceUnavailable, "unhealthy")
			}
		})
		return
	}

	h.serveInstrumented(w, r, "other", http.NotFound)
}

func (h *Handler) serveInstrumented(w http.ResponseWriter, r *http.Request, route string, fn http.HandlerFunc) {
	start := time.Now()
	h.telemetry.IncHTTPInflight(r.Context(), 1)
	rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
	defer func() {
		h.telemetry.IncHTTPInflight(r.Context(), -1)
		h.telemetry.RecordHTTPRequest(r.Context(), route, strconv.Itoa(rec.code), time.Since(start))
	}()
	fn(rec, r)
}

func (h *Handler) serveWithRecovery(
	w http.ResponseWriter,
	r *http.Request,
	route string,
	fn func(http.ResponseWriter, *http.Request, string, time.Time, **events.WatchUsageEvent),
) {
	start := time.Now()
	requestID := h.NextRequestID()
	statusCode := http.StatusOK
	rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
	var ev *events.WatchUsageEvent

	defer func() {
		panicked := false
		if v := recover(); v != nil {
			if v == http.ErrAbortHandler {
				panic(v)
			}
			panicked = true
			statusCode = http.StatusInternalServerError
			h.logger.Error("panic recovered",
				"request_id", requestID,
				"route", route,
				"error", fmt.Sprint(v),
				"stack", string(debug.Stack()),
			)
			if !rec.wroteHeader {
				h.writeError(w, http.StatusInternalServerError, "Server Error: temporarily unable to process request", requestID)
			}
		}

		dur := time.Since(start)
		durMS := dur.Milliseconds()
		if !panicked && rec.wroteHeader {
			statusCode = rec.code
		}
		if ev != nil && (statusCode == http.StatusOK || statusCode == http.StatusInternalServerError || statusCode == http.StatusServiceUnavailable) {
			ev.HTTPStatus = statusCode
			ev.DurationMS = durMS
			h.eventSink.Enqueue(*ev)
		}
		switch {
		case statusCode >= 500:
			if !panicked {
				h.logger.Warn("request failed",
					"request_id", requestID,
					"route", route,
					"status", statusCode,
					"duration_ms", durMS,
				)
			}
		case dur > slowRequestThresh:
			h.logger.Warn("slow request",
				"request_id", requestID,
				"route", route,
				"status", statusCode,
				"duration_ms", durMS,
			)
		default:
			h.logger.Debug("request completed",
				"request_id", requestID,
				"route", route,
				"status", statusCode,
				"duration_ms", durMS,
			)
		}
	}()

	fn(rec, r, requestID, start, &ev)
}

func (h *Handler) serveYAFace(w http.ResponseWriter, r *http.Request, requestID string, start time.Time, evSlot **events.WatchUsageEvent) {
	q, errDesc := parseWatchQuery(r.URL.RawQuery)
	if errDesc != "" {
		if errDesc == errMissingDID {
			h.telemetry.RecordRateLimitRejected(r.Context(), "missing_device_id")
		}
		h.writeError(w, http.StatusBadRequest, errDesc, requestID)
		return
	}

	if h.rateLimiter != nil {
		if res := h.rateLimiter.Allow(q.deviceID); !res.Allowed {
			h.telemetry.RecordRateLimitRejected(r.Context(), string(res.Reason))
			w.Header().Set("Retry-After", strconv.Itoa(res.RetryAfter))
			h.writeError(w, http.StatusTooManyRequests, fmt.Sprintf("Too many requests, retry after %d", res.RetryAfter), requestID)
			return
		}
	}

	ev := buildBaseEvent(q, requestID, start)
	*evSlot = ev

	reqCtx, cancel := context.WithTimeout(r.Context(), requestDeadline)
	defer cancel()

	notImplemented := "Not Implemented"
	stubStatus := RequestStatus{
		StatusCode:       -1,
		ErrorDescription: &notImplemented,
		ErrorCode:        http.StatusNotImplemented,
	}

	var (
		locSection         LocationSection
		weatherSection     WeatherSection
		exchangeSection    ExchangeSection
		requestedUpstreams int
		succeededUpstreams int
	)

	var (
		wg          sync.WaitGroup
		locRes      location.Result
		hasLocRes   bool
		weatherRes  weather.Result
		hasWeathRes bool
		exchRes     exchange.Result
		hasExchRes  bool
	)

	if q.hasCoords {
		requestedUpstreams++
		if h.location != nil {
			hasLocRes = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				locRes = h.location.Resolve(reqCtx, q.lat, q.lon)
			}()
		}

		if q.weatherErr == "" && q.weatherProvider != "" {
			requestedUpstreams++
			if h.weather != nil {
				hasWeathRes = true
				wg.Add(1)
				go func() {
					defer wg.Done()
					weatherRes = h.weather.Resolve(reqCtx, q.weatherProvider, q.lat, q.lon)
				}()
			}
		}
	}

	if q.exchangeErr == "" && q.hasExchange {
		requestedUpstreams++
		if h.exchange != nil {
			hasExchRes = true
			wg.Add(1)
			go func() {
				defer wg.Done()
				exchRes = h.exchange.Resolve(reqCtx, q.baseCurrency, q.targetCurrency)
			}()
		}
	}

	wg.Wait()

	if q.hasCoords {
		if hasLocRes {
			ev.LocationSource = locRes.Source
			switch locRes.Source {
			case events.SourceCache, events.SourceRemote, events.SourceStale:
				succeededUpstreams++
				locSection = LocationSection{
					CityName:     locRes.Location.DisplayName,
					LocalityName: locRes.Location.LocalityName,
					CountryName:  locRes.Location.CountryName,
					CountryCode:  locRes.Location.CountryCode,
					Status:       sectionSuccessStatus(locRes.Source, locRes.CacheAge, locRes.ErrorCode, locRes.ErrorReason),
				}
				applyLocationEvent(ev, locRes.Location)
			default:
				ev.LocationSource = events.SourceError
				desc := locRes.ErrorReason
				locSection = LocationSection{
					Status: RequestStatus{
						StatusCode:       -1,
						ErrorDescription: &desc,
						ErrorCode:        locRes.ErrorCode,
					},
				}
				h.logger.Warn("location section failed",
					"request_id", requestID,
					"error", locRes.ErrorReason,
					"error_code", locRes.ErrorCode,
				)
			}
		} else {
			locSection = LocationSection{Status: stubStatus}
			ev.LocationSource = events.SourceError
		}

		if q.weatherErr != "" {
			desc := q.weatherErr
			weatherSection.Status = RequestStatus{
				StatusCode:       -1,
				ErrorDescription: &desc,
				ErrorCode:        http.StatusBadRequest,
			}
			ev.WeatherSource = events.SourceError
		} else if q.weatherProvider != "" {
			if hasWeathRes {
				ev.WeatherSource = weatherRes.Source
				switch weatherRes.Source {
				case events.SourceCache, events.SourceRemote, events.SourceStale:
					succeededUpstreams++
					prov := weatherRes.Weather.Provider
					var precip float64
					if weatherRes.Weather.PrecipProbability != nil {
						precip = *weatherRes.Weather.PrecipProbability
					}
					weatherSection = WeatherSection{
						WeatherProvider:   &prov,
						Icon:              weatherRes.Weather.Icon,
						PrecipProbability: precip,
						Temperature:       weatherRes.Weather.Temperature,
						TemperatureHigh:   weatherRes.Weather.TemperatureHigh,
						TemperatureLow:    weatherRes.Weather.TemperatureLow,
						WindSpeed:         weatherRes.Weather.WindSpeed,
						Humidity:          weatherRes.Weather.Humidity,
						Pressure:          weatherRes.Weather.Pressure,
						Status:            sectionSuccessStatus(weatherRes.Source, weatherRes.CacheAge, weatherRes.ErrorCode, weatherRes.ErrorReason),
					}
					applyWeatherEvent(ev, weatherRes.Weather)
				default:
					ev.WeatherSource = events.SourceError
					desc := weatherRes.ErrorReason
					weatherSection = WeatherSection{
						Status: RequestStatus{
							StatusCode:       -1,
							ErrorDescription: &desc,
							ErrorCode:        weatherRes.ErrorCode,
						},
					}
					h.logger.Warn("weather section failed",
						"request_id", requestID,
						"error", weatherRes.ErrorReason,
						"error_code", weatherRes.ErrorCode,
					)
				}
			} else {
				weatherSection.Status = stubStatus
				ev.WeatherSource = events.SourceError
			}
		}
	}

	if q.exchangeErr != "" {
		desc := q.exchangeErr
		exchangeSection.Status = RequestStatus{
			StatusCode:       -1,
			ErrorDescription: &desc,
			ErrorCode:        http.StatusBadRequest,
		}
		ev.ExchangeSource = events.SourceError
	} else if q.hasExchange {
		if hasExchRes {
			ev.ExchangeSource = exchRes.Source
			switch exchRes.Source {
			case events.SourceCache, events.SourceRemote, events.SourceStale:
				succeededUpstreams++
				exchangeSection = ExchangeSection{
					ExchangeRate: exchRes.Exchange.Rate,
					Status:       sectionSuccessStatus(exchRes.Source, exchRes.CacheAge, exchRes.ErrorCode, exchRes.ErrorReason),
				}
				applyExchangeEvent(ev, exchRes.Exchange)
			default:
				ev.ExchangeSource = events.SourceError
				desc := exchRes.ErrorReason
				exchangeSection = ExchangeSection{
					Status: RequestStatus{
						StatusCode:       -1,
						ErrorDescription: &desc,
						ErrorCode:        exchRes.ErrorCode,
					},
				}
				h.logger.Warn("exchange section failed",
					"request_id", requestID,
					"error", exchRes.ErrorReason,
					"error_code", exchRes.ErrorCode,
				)
			}
		} else {
			exchangeSection.Status = stubStatus
			ev.ExchangeSource = events.SourceError
		}
	}

	h.telemetry.RecordSectionRequest(r.Context(), "location", ev.LocationSource)
	h.telemetry.RecordSectionRequest(r.Context(), "weather", ev.WeatherSource)
	h.telemetry.RecordSectionRequest(r.Context(), "exchange", ev.ExchangeSource)

	if requestedUpstreams > 0 && succeededUpstreams == 0 {
		h.writeError(w, http.StatusServiceUnavailable, "Server Error: temporarily unable to process request", requestID)
		return
	}

	resp := WatchResponse{
		RequestID:     requestID,
		ServerVersion: h.version,
		RefInterval:   h.refInterval,
		Location:      locSection,
		Weather:       weatherSection,
		Exchange:      exchangeSection,
	}
	h.writeJSON(w, http.StatusOK, resp)
}

func sectionSuccessStatus(source string, cacheAge time.Duration, errCode int, errReason string) RequestStatus {
	status := RequestStatus{StatusCode: 1}
	if source == events.SourceStale {
		desc := "stale cache: " + errReason
		ageSec := int(cacheAge / time.Second)
		if ageSec < 0 {
			ageSec = 0
		}
		status.ErrorDescription = &desc
		status.ErrorCode = errCode
		status.Stale = true
		status.CacheAgeSeconds = &ageSec
	}
	return status
}

func applyLocationEvent(ev *events.WatchUsageEvent, loc location.Location) {
	if loc.DisplayName != nil {
		ev.LocationDisplayName = events.StringPtr(*loc.DisplayName)
	}
	ev.LocalityName = events.StringPtr(loc.LocalityName)
	ev.CountryName = events.StringPtr(loc.CountryName)
	ev.CountryCode = events.StringPtr(loc.CountryCode)
}

func applyWeatherEvent(ev *events.WatchUsageEvent, w weather.Weather) {
	ev.WeatherProvider = events.StringPtr(w.Provider)
	if w.Icon != nil {
		ev.Icon = events.StringPtr(*w.Icon)
	}
	ev.Temperature = events.Float64Ptr(w.Temperature)
	ev.TemperatureHigh = w.TemperatureHigh
	ev.TemperatureLow = w.TemperatureLow
	ev.WindSpeed = events.Float64Ptr(w.WindSpeed)
	ev.PrecipProbability = w.PrecipProbability
	ev.Humidity = events.Float64Ptr(w.Humidity)
	ev.Pressure = events.Float64Ptr(w.Pressure)
}

func applyExchangeEvent(ev *events.WatchUsageEvent, ex exchange.Exchange) {
	ev.ExchangeRate = events.Float64Ptr(ex.Rate)
	ev.ExchangeProvider = events.StringPtr(ex.Provider)
}

func buildBaseEvent(q watchQuery, requestID string, start time.Time) *events.WatchUsageEvent {
	ev := &events.WatchUsageEvent{
		RequestID:                requestID,
		RequestTime:              events.FormatRequestTime(start),
		DeviceID:                 q.deviceID,
		AppName:                  events.StringPtr(q.appName),
		DeviceName:               events.StringPtr(q.deviceName),
		FaceVersion:              events.StringPtr(q.faceVersion),
		FrameworkVersion:         events.StringPtr(q.frameworkVersion),
		CIQVersion:               events.StringPtr(q.ciqVersion),
		WeatherProviderRequested: events.StringPtr(q.weatherProviderRequested),
		BaseCurrency:             events.StringPtr(q.baseCurrencyRaw),
		TargetCurrency:           events.StringPtr(q.targetCurrencyRaw),
		LocationSource:           events.SourceSkipped,
		WeatherSource:            events.SourceSkipped,
		ExchangeSource:           events.SourceSkipped,
	}
	if q.hasCoords {
		ev.Lat = events.Float64Ptr(events.RoundCoord(q.lat))
		ev.Lon = events.Float64Ptr(events.RoundCoord(q.lon))
	}
	if q.baseCurrencyRaw != "" && q.targetCurrencyRaw != "" && q.exchangeErr == "" {
		ev.BaseCurrency = events.StringPtr(strings.ToUpper(q.baseCurrencyRaw))
		ev.TargetCurrency = events.StringPtr(strings.ToUpper(q.targetCurrencyRaw))
	}
	return ev
}

func isYAFacePath(path string) bool {
	p := strings.TrimSuffix(strings.ToLower(path), "/")
	return p == "/watch-api/v2/yaface" || p == "/watch-api/v2.0/yaface"
}

func writePlain(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func (h *Handler) writeError(w http.ResponseWriter, status int, desc, requestID string) {
	msg := http.StatusText(status)
	h.writeJSON(w, status, ErrorResponse{
		StatusCode:    status,
		StatusMessage: &msg,
		Description:   &desc,
		TraceID:       &requestID,
		ServerVersion: h.version,
	})
}

func (h *Handler) writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		h.logger.Error("json marshal failed", "error", err)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = fmt.Fprintf(w, `{"statusCode":500,"statusMessage":"Internal Server Error","description":"Server Error: temporarily unable to process request","traceId":null,"serverVersion":%q}`, h.version)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

type statusRecorder struct {
	http.ResponseWriter
	code        int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	r.code = code
	r.wroteHeader = true
	r.ResponseWriter.WriteHeader(code)
}
