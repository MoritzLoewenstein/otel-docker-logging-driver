package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	// OTLP endpoint (collector): http(s)://host:port or host:port
	Endpoint string
	// Protocol: "grpc" or "http" (maps from OTEL "grpc" or "http/protobuf")
	Protocol string
	// If true, disable TLS when endpoint has no scheme (back-compat)
	Insecure bool
	// Optional headers: k=v,k2=v2
	Headers map[string]string
	// Compression: "gzip" or ""
	Compression string
	Delivery    Delivery
}

// Zero values preserve the existing SDK batch processor and disable metrics.
type Delivery struct {
	SpoolDir      string
	MaxSpoolBytes int64
	QueueSize     int
	RetryInterval time.Duration
	MetricsAddr   string
}

func FromEnv() (Config, error) {
	c := Config{
		Endpoint:    getenvDefault("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", getenvDefault("OTEL_EXPORTER_OTLP_ENDPOINT", "http://localhost:4317")),
		Protocol:    normalizeProtocol(getenvDefault("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))),
		Insecure:    strings.EqualFold(os.Getenv("OTEL_EXPORTER_OTLP_LOGS_INSECURE"), "true") || strings.EqualFold(os.Getenv("OTEL_EXPORTER_OTLP_INSECURE"), "true"),
		Headers:     parseHeaders(getenvDefault("OTEL_EXPORTER_OTLP_LOGS_HEADERS", os.Getenv("OTEL_EXPORTER_OTLP_HEADERS"))),
		Compression: os.Getenv("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION"),
	}
	c.Delivery.SpoolDir = os.Getenv("OTEL_DOCKER_SPOOL_DIR")
	c.Delivery.MetricsAddr = os.Getenv("OTEL_DOCKER_METRICS_ADDR")
	if value := os.Getenv("OTEL_DOCKER_SPOOL_MAX_BYTES"); value != "" {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("OTEL_DOCKER_SPOOL_MAX_BYTES must be a positive integer")
		}
		c.Delivery.MaxSpoolBytes = n
	}
	if value := os.Getenv("OTEL_DOCKER_QUEUE_SIZE"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("OTEL_DOCKER_QUEUE_SIZE must be a positive integer")
		}
		c.Delivery.QueueSize = n
	}
	if value := os.Getenv("OTEL_DOCKER_RETRY_INTERVAL"); value != "" {
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("OTEL_DOCKER_RETRY_INTERVAL must be a positive duration")
		}
		c.Delivery.RetryInterval = d
	}
	return c, nil
}

func normalizeProtocol(p string) string {
	p = strings.TrimSpace(strings.ToLower(p))
	switch p {
	case "grpc":
		return "grpc"
	case "http", "http/protobuf", "http_proto", "http-protobuf":
		return "http"
	default:
		return "" // auto-detect by endpoint scheme later
	}
}

func parseHeaders(s string) map[string]string {
	m := map[string]string{}
	if s == "" {
		return m
	}
	parts := strings.Split(s, ",")
	for _, p := range parts {
		kv := strings.SplitN(strings.TrimSpace(p), "=", 2)
		if len(kv) == 2 {
			m[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
		}
	}
	return m
}

func getenvDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
