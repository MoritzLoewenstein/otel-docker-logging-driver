package otelx

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploghttp"
	olog "go.opentelemetry.io/otel/log"
	logsdk "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

type Exporter = logsdk.Exporter

func exportSizeError(err error, maxRequestBytes int) bool {
	// The SDK does not expose typed errors for its local budget or HTTP
	// status. Match its exact budget errors and the HTTP status, not the body.
	msg := err.Error()
	if msg == fmt.Sprintf("request body too large: exceeded %d bytes", maxRequestBytes) ||
		msg == fmt.Sprintf("request message too large: exceeded %d bytes", maxRequestBytes) {
		return true
	}
	if msg, ok := strings.CutPrefix(msg, "failed to send logs to "); ok {
		_, response, ok := strings.Cut(msg, ": ")
		return ok && strings.HasPrefix(response, "413 ")
	}
	var grpcErr interface{ GRPCStatus() *status.Status }
	if !errors.As(err, &grpcErr) || grpcErr.GRPCStatus().Code() != codes.ResourceExhausted {
		return false
	}
	msg = grpcErr.GRPCStatus().Message()
	return strings.HasPrefix(msg, "grpc: received message larger than max (") ||
		strings.HasPrefix(msg, "grpc: received message after decompression larger than max ") ||
		strings.HasPrefix(msg, "grpc: message after decompression larger than max (")
}

type Provider struct {
	*logsdk.LoggerProvider
	delivery *deliveryProcessor
	resource *resource.Resource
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
			otlploghttp.WithHeaders(cfg.Headers), otlploghttp.WithMaxRequestSize(cfg.MaxRequestBytes)}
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
		exp, err = newGRPCExporter(ctx, cfg, u, tlsConfig)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("create OTLP logs exporter: %w", err)
	}

	proc, err := newDeliveryProcessor(exp, cfg.Delivery, cfg.MaxRequestBytes)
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
	), delivery: proc, resource: res}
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
