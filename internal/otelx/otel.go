package otelx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/url"
	"os"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	olog "go.opentelemetry.io/otel/log"
	logsdk "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
	"google.golang.org/grpc/credentials"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

type Exporter = logsdk.Exporter

type Provider struct {
	*logsdk.LoggerProvider
	delivery *deliveryProcessor
}

func SetupProvider(ctx context.Context, cfg config.Config) (Exporter, *Provider, error) {
	var err error
	cfg, err = cfg.Normalize()
	if err != nil {
		return nil, nil, err
	}
	tlsConfig, err := loadTLSConfig(cfg.CACertificate, cfg.ClientCertificate, cfg.ClientKey)
	if err != nil {
		return nil, nil, fmt.Errorf("configure OTLP TLS: %w", err)
	}
	u, _ := url.Parse(cfg.Endpoint) // Normalize validated the URL.
	var exp Exporter
	switch cfg.Protocol {
	case "http":
		if u.Path == "" || u.Path == "/" {
			u.Path = "/v1/logs"
		}
		opts := []otlploghttp.Option{otlploghttp.WithEndpointURL(u.String()),
			otlploghttp.WithHeaders(cfg.Headers)}
		if u.Scheme == "http" {
			opts = append(opts, otlploghttp.WithInsecure())
		} else {
			opts = append(opts, otlploghttp.WithTLSClientConfig(tlsConfig))
		}
		compression := otlploghttp.NoCompression
		if cfg.Compression == "gzip" {
			compression = otlploghttp.GzipCompression
		}
		opts = append(opts, otlploghttp.WithCompression(compression))
		exp, err = otlploghttp.New(ctx, opts...)
	case "grpc":
		opts := []otlploggrpc.Option{otlploggrpc.WithEndpointURL(u.String()), otlploggrpc.WithHeaders(cfg.Headers)}
		if u.Scheme == "http" {
			opts = append(opts, otlploggrpc.WithInsecure())
		} else {
			opts = append(opts, otlploggrpc.WithTLSCredentials(credentials.NewTLS(tlsConfig)))
		}
		// Set an explicit compression value so environment configuration is
		// resolved and validated in config, not independently by each exporter.
		compressor := ""
		if cfg.Compression == "gzip" {
			compressor = "gzip"
		}
		opts = append(opts, otlploggrpc.WithCompressor(compressor))
		exp, err = otlploggrpc.New(ctx, opts...)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create OTLP logs exporter: %w", err)
	}

	proc, err := newDeliveryProcessor(exp, cfg.Delivery)
	if err != nil {
		_ = exp.Shutdown(ctx)
		return nil, nil, fmt.Errorf("configure log delivery: %w", err)
	}
	res, _ := resource.Merge(resource.Default(), resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName("otel-docker-logging-driver"),
		attribute.String("process.executable.name", os.Args[0]),
	))
	provider := &Provider{LoggerProvider: logsdk.NewLoggerProvider(
		logsdk.WithProcessor(proc),
		logsdk.WithResource(res),
	), delivery: proc}
	otel.SetLoggerProvider(provider)
	return exp, provider, nil
}

func loadTLSConfig(caFile, certFile, keyFile string) (*tls.Config, error) {
	c := &tls.Config{MinVersion: tls.VersionTLS12}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, err
		}
		c.RootCAs = x509.NewCertPool()
		if !c.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("invalid OTLP CA certificate")
		}
	}
	if certFile != "" && keyFile != "" {
		cert, err := tls.LoadX509KeyPair(certFile, keyFile)
		if err != nil {
			return nil, err
		}
		c.Certificates = []tls.Certificate{cert}
	}
	return c, nil
}

// BuildRecord constructs a log record with standard mapping.
func BuildRecord(ts time.Time, body string, severity olog.Severity, attrs ...attribute.KeyValue) olog.Record {
	var rec olog.Record
	rec.SetTimestamp(ts)
	rec.SetObservedTimestamp(time.Now())
	rec.SetSeverity(severity)
	if utf8.ValidString(body) {
		rec.SetBody(attribute.StringValue(body))
	} else {
		// OTLP strings require UTF-8. Preserve binary log data instead of
		// poisoning an entire batch with an invalid protobuf string.
		rec.SetBody(attribute.ByteSliceValue([]byte(body)))
	}
	rec.AddAttributes(attrs...)
	return rec
}
