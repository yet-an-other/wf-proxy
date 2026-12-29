package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/yet-an-other/wf-proxy/internal/config"
	"github.com/yet-an-other/wf-proxy/internal/events"
	"github.com/yet-an-other/wf-proxy/internal/exchange"
	"github.com/yet-an-other/wf-proxy/internal/httpapi"
	"github.com/yet-an-other/wf-proxy/internal/location"
	"github.com/yet-an-other/wf-proxy/internal/ratelimit"
	"github.com/yet-an-other/wf-proxy/internal/telemetry"
	"github.com/yet-an-other/wf-proxy/internal/weather"
)

var version = "dev"

func main() {
	bootLogger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load()
	if err != nil {
		bootLogger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	processID := httpapi.NewProcessID()
	tel, err := telemetry.New(context.Background(), telemetry.Config{
		Env:          cfg.Env,
		Version:      version,
		PodName:      cfg.PodName,
		ProcessID:    processID,
		LogLevel:     cfg.SlogLevel(),
		OTELEndpoint: cfg.OTELEndpoint,
		OTELHeaders:  cfg.OTELHeaders,
		OTLPEnabled:  cfg.OTLPEnabled(),
	})
	if err != nil {
		bootLogger.Error("telemetry initialization failed", "error", err)
		os.Exit(1)
	}
	logger := tel.Logger
	slog.SetDefault(logger)

	if !cfg.OTLPEnabled() {
		logger.Warn("OTLP telemetry disabled", "env_var", "OTEL_EXPORTER_OTLP_ENDPOINT", "value", config.NoneSentinel)
	}
	if !cfg.GeoapifyEnabled() {
		logger.Warn("Geoapify location provider disabled", "env_var", "GEOAPIFY_API_KEY", "value", config.NoneSentinel)
	}
	if !cfg.AppleWeatherKitEnabled() {
		logger.Warn("Apple WeatherKit weather provider disabled", "env_var", "APPLE_WEATHERKIT_TOKEN", "value", config.NoneSentinel)
	} else {
		cfg.LogWeatherKitTokenExpiry(logger, time.Now())
	}
	if !cfg.OpenWeatherEnabled() {
		logger.Warn("OpenWeather weather provider disabled", "env_var", "OPENWEATHER_API_KEY", "value", config.NoneSentinel)
	}
	if !cfg.TwelveDataEnabled() {
		logger.Warn("TwelveData exchange provider disabled", "env_var", "TWELVEDATA_API_KEY", "value", config.NoneSentinel)
	}

	drainCtx, drainCancel := context.WithCancel(context.Background())
	outboundClient := httpapi.NewOutboundClient(version)

	locResolver := location.New(location.Config{
		APIKey:   cfg.GeoapifyAPIKey,
		Enabled:  cfg.GeoapifyEnabled(),
		Client:   outboundClient,
		DrainCtx: drainCtx,
		Metrics:  tel,
	})
	tel.SetCacheEntriesSource("location", locResolver.Len)

	weatherResolver := weather.New(weather.Config{
		OpenWeatherAPIKey:      cfg.OpenWeatherAPIKey,
		OpenWeatherEnabled:     cfg.OpenWeatherEnabled(),
		AppleWeatherKitToken:   cfg.AppleWeatherKitToken,
		AppleWeatherKitEnabled: cfg.AppleWeatherKitEnabled(),
		Client:                 outboundClient,
		DrainCtx:               drainCtx,
		Metrics:                tel,
	})
	tel.SetCacheEntriesSource("weather", weatherResolver.Len)

	exchangeResolver := exchange.New(exchange.Config{
		TwelveDataAPIKey:  cfg.TwelveDataAPIKey,
		TwelveDataEnabled: cfg.TwelveDataEnabled(),
		Client:            outboundClient,
		DrainCtx:          drainCtx,
		Metrics:           tel,
	})
	tel.SetCacheEntriesSource("exchange", exchangeResolver.PositiveLen)
	tel.SetCacheEntriesSource("exchange_negative", exchangeResolver.NegativeLen)
	tel.SetFXCircuitBreakerSource(exchange.ProviderTwelveData, exchangeResolver.CircuitBreakerOpen)

	var putter events.ObjectPutter
	if cfg.S3Enabled() {
		putter = events.NewS3Putter(events.S3Config{
			Bucket:          cfg.S3Bucket,
			Region:          cfg.AWSRegion,
			AccessKeyID:     cfg.AWSAccessKeyID,
			SecretAccessKey: cfg.AWSSecretAccessKey,
			Endpoint:        cfg.S3Endpoint,
		})
	} else {
		logger.Warn("S3 event sink disabled", "env_var", "S3_BUCKET", "value", config.NoneSentinel)
		putter = events.NewNoopPutter(logger)
	}

	sink := events.NewSink(events.SinkConfig{
		Putter:    putter,
		ProcessID: processID,
		Logger:    logger,
		Metrics:   tel,
	})
	tel.SetS3PendingEventsSource(sink.PendingEvents)
	sink.Start()

	limiter := ratelimit.New(ratelimit.Config{})
	tel.SetCacheEntriesSource("rate_limit", limiter.Len)

	handler := httpapi.New(httpapi.Config{
		Version:     version,
		ProcessID:   processID,
		RefInterval: cfg.RefInterval,
		Logger:      logger,
		Telemetry:   tel,
		EventSink:   sink,
		RateLimiter: limiter,
		Location:    locResolver,
		Weather:     weatherResolver,
		Exchange:    exchangeResolver,
	})

	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("wf-proxy starting",
			"addr", cfg.ListenAddr,
			"env", cfg.Env,
			"version", version,
			"process_id", handler.ProcessID(),
			"ref_interval", cfg.RefInterval,
		)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		if err != nil {
			logger.Error("http server failed", "error", err)
			drainCancel()
			sinkCtx, sinkCancel := context.WithTimeout(context.Background(), 10*time.Second)
			sink.Shutdown(sinkCtx)
			sinkCancel()
			telCtx, telCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = tel.Shutdown(telCtx)
			telCancel()
			os.Exit(1)
		}
		drainCancel()
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining")
		handler.SetReady(false)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		err := srv.Shutdown(shutdownCtx)
		cancel()
		drainCancel()
		if err != nil {
			logger.Error("http server shutdown failed", "error", err)
		}

		sinkCtx, sinkCancel := context.WithTimeout(context.Background(), 10*time.Second)
		sink.Shutdown(sinkCtx)
		sinkCancel()

		telCtx, telCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if telErr := tel.Shutdown(telCtx); telErr != nil {
			logger.Error("telemetry shutdown failed", "error", telErr)
		}
		telCancel()

		if err != nil {
			os.Exit(1)
		}
		logger.Info("wf-proxy stopped")
	}
}
