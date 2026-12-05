package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/docker/go-plugins-helpers/sdk"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/driver"
	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/otelx"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	cfg, err := config.FromEnv()
	if err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	_, provider, err := otelx.SetupProvider(context.Background(), cfg)
	if err != nil {
		return fmt.Errorf("failed to setup otlp exporter: %w", err)
	}
	var drv *driver.Driver
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if drv != nil {
			if err := drv.Shutdown(ctx); err != nil {
				fmt.Fprintf(os.Stderr, "input shutdown: %v\n", err)
			}
		}
		if err := provider.Shutdown(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "log shutdown: %v\n", err)
		}
	}()
	drv, err = driver.New(cfg, provider)
	if err != nil {
		return err
	}

	h := sdk.NewHandler(`{"Implements": ["LoggingDriver"]}`)
	driver.RegisterHandlers(&h, drv)

	serverErr := make(chan error, 1)
	go func() {
		serverErr <- h.ServeUnix("otel-logs", 0)
	}()

	// Wait for SIGINT/SIGTERM to exit cleanly
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	select {
	case <-sigCh:
		return nil
	case err := <-serverErr:
		if err != nil && err != http.ErrServerClosed {
			return fmt.Errorf("serve error: %w", err)
		}
		return nil
	}
}
