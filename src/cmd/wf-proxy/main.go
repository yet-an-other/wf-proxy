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
	"github.com/yet-an-other/wf-proxy/internal/httpapi"
	"github.com/yet-an-other/wf-proxy/internal/telemetry"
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

	handler := httpapi.New(httpapi.Config{
		Version:     version,
		ProcessID:   processID,
		RefInterval: cfg.RefInterval,
		Logger:      logger,
		Telemetry:   tel,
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
			telCtx, telCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = tel.Shutdown(telCtx)
			telCancel()
			os.Exit(1)
		}
	case <-ctx.Done():
		logger.Info("shutdown signal received, draining")
		handler.SetReady(false)

		shutdownCtx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		err := srv.Shutdown(shutdownCtx)
		cancel()
		if err != nil {
			logger.Error("http server shutdown failed", "error", err)
		}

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
