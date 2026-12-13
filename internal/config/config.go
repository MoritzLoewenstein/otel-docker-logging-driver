package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/http/httpguts"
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
	Compression                                 string
	MaxRequestBytes                             int // Serialized OTLP protobuf before compression.
	CACertificate, ClientCertificate, ClientKey string
	Delivery                                    Delivery
}

// Zero values select bounded durable delivery. Memory mode must be explicit.
type Delivery struct {
	Mode              string
	SpoolDir          string
	MaxSpoolBytes     int64
	MaxQueueBytes     int64
	MaxRecordBytes    int64
	ContainerMaxBytes int64
	RetryInterval     time.Duration
	MetricsAddr       string
}

func FromEnv() (Config, error) {
	c := Config{
		Endpoint:          getenvDefault("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")),
		Protocol:          normalizeProtocol(getenvDefault("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", os.Getenv("OTEL_EXPORTER_OTLP_PROTOCOL"))),
		Compression:       getenvDefault("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", os.Getenv("OTEL_EXPORTER_OTLP_COMPRESSION")),
		CACertificate:     getenvDefault("OTEL_EXPORTER_OTLP_LOGS_CERTIFICATE", os.Getenv("OTEL_EXPORTER_OTLP_CERTIFICATE")),
		ClientCertificate: getenvDefault("OTEL_EXPORTER_OTLP_LOGS_CLIENT_CERTIFICATE", os.Getenv("OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE")),
		ClientKey:         getenvDefault("OTEL_EXPORTER_OTLP_LOGS_CLIENT_KEY", os.Getenv("OTEL_EXPORTER_OTLP_CLIENT_KEY")),
	}
	if value := getenvDefault("OTEL_EXPORTER_OTLP_LOGS_INSECURE", os.Getenv("OTEL_EXPORTER_OTLP_INSECURE")); value != "" {
		var err error
		c.Insecure, err = strconv.ParseBool(value)
		if err != nil {
			return Config{}, fmt.Errorf("OTLP insecure setting must be a boolean")
		}
	}
	if value := os.Getenv("OTEL_DOCKER_OTLP_MAX_REQUEST_BYTES"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n <= 0 {
			return Config{}, fmt.Errorf("OTEL_DOCKER_OTLP_MAX_REQUEST_BYTES must be a positive integer")
		}
		c.MaxRequestBytes = n
	}
	var err error
	c.Headers, err = parseHeaders(getenvDefault("OTEL_EXPORTER_OTLP_LOGS_HEADERS", os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")))
	if err != nil {
		return Config{}, err
	}
	c.Delivery.Mode = os.Getenv("OTEL_DOCKER_DELIVERY_MODE")
	c.Delivery.SpoolDir = os.Getenv("OTEL_DOCKER_SPOOL_DIR")
	c.Delivery.MetricsAddr = os.Getenv("OTEL_DOCKER_METRICS_ADDR")
	for name, dst := range map[string]*int64{
		"OTEL_DOCKER_SPOOL_MAX_BYTES":     &c.Delivery.MaxSpoolBytes,
		"OTEL_DOCKER_QUEUE_MAX_BYTES":     &c.Delivery.MaxQueueBytes,
		"OTEL_DOCKER_MAX_RECORD_BYTES":    &c.Delivery.MaxRecordBytes,
		"OTEL_DOCKER_CONTAINER_MAX_BYTES": &c.Delivery.ContainerMaxBytes,
	} {
		if value := os.Getenv(name); value != "" {
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n <= 0 {
				return Config{}, fmt.Errorf("%s must be a positive integer", name)
			}
			*dst = n
		}
	}
	if value := os.Getenv("OTEL_DOCKER_RETRY_INTERVAL"); value != "" {
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("OTEL_DOCKER_RETRY_INTERVAL must be a positive duration")
		}
		c.Delivery.RetryInterval = d
	}
	return c.Normalize()
}

// Normalize validates before exporters can silently substitute defaults. An
// explicit URL scheme determines transport security; INSECURE is for host:port.
func (c Config) Normalize() (Config, error) {
	c.Protocol = normalizeProtocol(c.Protocol)
	if c.Protocol == "" {
		c.Protocol = "grpc"
	}
	if c.Protocol != "grpc" && c.Protocol != "http" {
		return Config{}, fmt.Errorf("unsupported OTLP logs protocol")
	}
	c.Compression = strings.ToLower(c.Compression)
	if c.Compression != "" && c.Compression != "none" && c.Compression != "gzip" {
		return Config{}, fmt.Errorf("OTLP compression must be none or gzip")
	}
	if c.MaxRequestBytes < 0 {
		return Config{}, fmt.Errorf("OTLP request byte limit must be positive")
	}
	if c.MaxRequestBytes == 0 {
		c.MaxRequestBytes = 4 << 20
	}
	if c.Endpoint == "" {
		c.Endpoint = "http://localhost:4317"
		if c.Protocol == "http" {
			c.Endpoint = "http://localhost:4318"
		}
	}
	if !strings.Contains(c.Endpoint, "://") {
		if _, _, err := net.SplitHostPort(c.Endpoint); err != nil {
			return Config{}, fmt.Errorf("OTLP endpoint must be an http(s) URL or host:port")
		}
		scheme := "https://"
		if c.Insecure {
			scheme = "http://"
		}
		c.Endpoint = scheme + c.Endpoint
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(u.Host, " \t\r\n") {
		return Config{}, fmt.Errorf("invalid OTLP endpoint (use http(s), no credentials, query or fragment)")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return Config{}, fmt.Errorf("OTLP endpoint port must be between 1 and 65535")
		}
	}
	if c.Protocol == "grpc" && u.Path != "" && u.Path != "/" {
		return Config{}, fmt.Errorf("gRPC endpoint must not contain a path")
	}
	if u.Scheme == "https" && c.Insecure {
		return Config{}, fmt.Errorf("HTTPS endpoint conflicts with insecure=true")
	}
	if (c.ClientCertificate == "") != (c.ClientKey == "") {
		return Config{}, fmt.Errorf("OTLP client certificate and key must be configured together")
	}
	if u.Scheme == "http" && (c.CACertificate != "" || c.ClientCertificate != "") {
		return Config{}, fmt.Errorf("OTLP certificates require an HTTPS endpoint")
	}
	for name, value := range c.Headers {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return Config{}, fmt.Errorf("invalid OTLP headers")
		}
	}
	d := &c.Delivery
	if d.Mode == "" {
		d.Mode = "durable"
	}
	switch d.Mode {
	case "durable":
		if d.MaxQueueBytes != 0 {
			return Config{}, fmt.Errorf("OTEL_DOCKER_QUEUE_MAX_BYTES is for memory delivery; use OTEL_DOCKER_SPOOL_MAX_BYTES in durable mode")
		}
		if d.SpoolDir == "" {
			d.SpoolDir = "/var/lib/otel-logs"
		}
		if !filepath.IsAbs(d.SpoolDir) {
			return Config{}, fmt.Errorf("OTEL_DOCKER_SPOOL_DIR must be absolute")
		}
		if d.MaxSpoolBytes == 0 {
			d.MaxSpoolBytes = 64 << 20
		}
		if d.RetryInterval == 0 {
			d.RetryInterval = time.Second
		}
	case "memory":
		if d.SpoolDir != "" || d.MaxSpoolBytes != 0 || d.RetryInterval != 0 {
			return Config{}, fmt.Errorf("memory delivery conflicts with spool directory, spool byte limit or retry interval; clear them explicitly")
		}
		if d.MaxQueueBytes == 0 {
			d.MaxQueueBytes = 64 << 20
		}
	default:
		return Config{}, fmt.Errorf("OTEL_DOCKER_DELIVERY_MODE must be durable or memory")
	}
	if d.MaxRecordBytes == 0 {
		d.MaxRecordBytes = 64 << 10
	}
	if d.ContainerMaxBytes == 0 {
		d.ContainerMaxBytes = 8 << 20
	}
	if d.MaxQueueBytes < 0 || d.MaxSpoolBytes < 0 || d.MaxRecordBytes < 0 || d.ContainerMaxBytes < 0 || d.RetryInterval < 0 {
		return Config{}, fmt.Errorf("delivery limits and retry interval must be positive")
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
		return p // Preserve invalid values so Normalize can reject them.
	}
}

func parseHeaders(s string) (map[string]string, error) {
	m := map[string]string{}
	if s == "" {
		return m, nil
	}
	parts := strings.Split(s, ",")
	for _, p := range parts {
		kv := strings.SplitN(strings.TrimSpace(p), "=", 2)
		if len(kv) != 2 {
			return nil, fmt.Errorf("invalid OTLP headers")
		}
		value, err := url.PathUnescape(strings.TrimSpace(kv[1]))
		if err != nil {
			return nil, fmt.Errorf("invalid OTLP headers")
		}
		m[strings.TrimSpace(kv[0])] = value
	}
	return m, nil
}

func getenvDefault(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
