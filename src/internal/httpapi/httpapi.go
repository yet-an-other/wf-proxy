package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"
)

const (
	defaultVersion     = "dev"
	defaultRefInterval = 15
	slowRequestThresh  = 2 * time.Second
)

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
	Version string
	Logger  *slog.Logger
}

// Handler serves watchface and health endpoints with panic recovery and structured logs.
type Handler struct {
	version      string
	processID    string
	logger       *slog.Logger
	ready        atomic.Bool
	seq          atomic.Uint64
	handleYAFace func(w http.ResponseWriter, r *http.Request, requestID string)
}

// New constructs a ready Handler.
func New(cfg Config) *Handler {
	version := cfg.Version
	if version == "" {
		version = defaultVersion
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	h := &Handler{
		version:   version,
		processID: newProcessID(),
		logger:    logger,
	}
	h.ready.Store(true)
	h.handleYAFace = h.serveYAFaceStub
	return h
}

func newProcessID() string {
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
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		h.serveWithRecovery(w, r, "/watch-api/v2/YAFace", h.handleYAFace)
		return
	}

	if r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	switch path {
	case "/watch-api/health":
		if h.ready.Load() {
			writePlain(w, http.StatusOK, "ok")
		} else {
			writePlain(w, http.StatusServiceUnavailable, "unhealthy")
		}
	case "/health/live":
		writePlain(w, http.StatusOK, "Healthy")
	case "/health/ready":
		if h.ready.Load() {
			h.writeJSON(w, http.StatusOK, readyResponse{Status: "Healthy", ServerVersion: h.version})
		} else {
			h.writeJSON(w, http.StatusServiceUnavailable, readyResponse{Status: "Unhealthy", ServerVersion: h.version})
		}
	default:
		http.NotFound(w, r)
	}
}

func (h *Handler) serveWithRecovery(
	w http.ResponseWriter,
	r *http.Request,
	route string,
	fn func(http.ResponseWriter, *http.Request, string),
) {
	start := time.Now()
	requestID := h.NextRequestID()
	statusCode := http.StatusOK
	rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}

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
				msg := "Internal Server Error"
				desc := "Server Error: temporarily unable to process request"
				h.writeJSON(w, http.StatusInternalServerError, ErrorResponse{
					StatusCode:    http.StatusInternalServerError,
					StatusMessage: &msg,
					Description:   &desc,
					TraceID:       &requestID,
					ServerVersion: h.version,
				})
			}
		}

		dur := time.Since(start)
		durMS := dur.Milliseconds()
		if !panicked && rec.wroteHeader {
			statusCode = rec.code
		}
		switch {
		case statusCode >= 500:
			// Panic already logged above at ERROR; avoid duplicate error noise for non-panic 5xx later.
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

	fn(rec, r, requestID)
}

func (h *Handler) serveYAFaceStub(w http.ResponseWriter, r *http.Request, requestID string) {
	q, errDesc := parseWatchQuery(r.URL.RawQuery)
	if errDesc != "" {
		msg := http.StatusText(http.StatusBadRequest)
		h.writeJSON(w, http.StatusBadRequest, ErrorResponse{
			StatusCode:    http.StatusBadRequest,
			StatusMessage: &msg,
			Description:   &errDesc,
			TraceID:       &requestID,
			ServerVersion: h.version,
		})
		return
	}

	notImplemented := "Not Implemented"
	stubStatus := RequestStatus{
		StatusCode:       -1,
		ErrorDescription: &notImplemented,
		ErrorCode:        http.StatusNotImplemented,
	}

	var locStatus, weatherStatus, exchangeStatus RequestStatus
	if q.hasCoords {
		locStatus = stubStatus
		if q.weatherErr != "" {
			desc := q.weatherErr
			weatherStatus = RequestStatus{
				StatusCode:       -1,
				ErrorDescription: &desc,
				ErrorCode:        http.StatusBadRequest,
			}
		} else if q.weatherProvider != "" {
			weatherStatus = stubStatus
		}
	}
	if q.exchangeErr != "" {
		desc := q.exchangeErr
		exchangeStatus = RequestStatus{
			StatusCode:       -1,
			ErrorDescription: &desc,
			ErrorCode:        http.StatusBadRequest,
		}
	} else if q.hasExchange {
		exchangeStatus = stubStatus
	}

	resp := WatchResponse{
		RequestID:     requestID,
		ServerVersion: h.version,
		RefInterval:   defaultRefInterval,
		Location:      LocationSection{Status: locStatus},
		Weather:       WeatherSection{Status: weatherStatus},
		Exchange:      ExchangeSection{Status: exchangeStatus},
	}
	h.writeJSON(w, http.StatusOK, resp)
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
