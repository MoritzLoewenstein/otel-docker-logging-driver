package config

import (
	"os"
	"testing"
	"time"
)

func TestNormalizeProtocol(t *testing.T) {
	cases := map[string]string{
		"":               "",
		"grpc":           "grpc",
		"GRPC":           "grpc",
		"http":           "http",
		"HTTP/PROTOBUF":  "http",
		"http-protobuf":  "http",
		"http_proto":     "http",
		"something-else": "something-else",
	}
	for in, want := range cases {
		if got := normalizeProtocol(in); got != want {
			t.Fatalf("normalizeProtocol(%q)=%q want %q", in, got, want)
		}
	}
}

func TestParseHeaders(t *testing.T) {
	m, err := parseHeaders("")
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 0 {
		t.Fatalf("expected empty map, got %v", m)
	}

	m, err = parseHeaders("a=b, c=d ,e=f=g")
	if err != nil {
		t.Fatal(err)
	}
	if m["a"] != "b" || m["c"] != "d" || m["e"] != "f=g" {
		t.Fatalf("unexpected headers parse: %v", m)
	}
}

func TestFromEnv(t *testing.T) {
	// Save and restore env
	save := func(k string) (string, func()) {
		old := os.Getenv(k)
		return old, func() { _ = os.Setenv(k, old) }
	}

	restores := []func(){}
	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT",
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL",
		"OTEL_EXPORTER_OTLP_PROTOCOL",
		"OTEL_EXPORTER_OTLP_LOGS_INSECURE",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_LOGS_HEADERS",
		"OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_LOGS_COMPRESSION",
		"OTEL_DOCKER_OTLP_MAX_REQUEST_BYTES",
		"OTEL_DOCKER_DELIVERY_MODE",
		"OTEL_DOCKER_SPOOL_DIR",
		"OTEL_DOCKER_METRICS_ADDR",
		"OTEL_DOCKER_SPOOL_MAX_BYTES",
		"OTEL_DOCKER_MAX_RECORD_BYTES",
		"OTEL_DOCKER_CONTAINER_MAX_BYTES",
		"OTEL_DOCKER_QUEUE_MAX_BYTES",
		"OTEL_DOCKER_RETRY_INTERVAL",
	} {
		_, r := save(k)
		restores = append(restores, r)
		_ = os.Unsetenv(k)
	}
	defer func() {
		for _, r := range restores {
			r()
		}
	}()

	// Defaults
	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint == "" || cfg.Endpoint == "http://" {
		t.Fatalf("unexpected default endpoint: %q", cfg.Endpoint)
	}
	if cfg.MaxRequestBytes != 4<<20 {
		t.Fatalf("default request limit=%d, want 4 MiB", cfg.MaxRequestBytes)
	}
	want := Delivery{Mode: "durable", SpoolDir: "/var/lib/otel-logs", MaxSpoolBytes: 64 << 20,
		MaxRecordBytes: 64 << 10, ContainerMaxBytes: 8 << 20, RetryInterval: time.Second}
	if cfg.Delivery != want {
		t.Fatalf("default delivery=%+v want %+v", cfg.Delivery, want)
	}
	t.Setenv("OTEL_DOCKER_DELIVERY_MODE", "memory")
	memory, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	want.Mode, want.SpoolDir, want.MaxSpoolBytes, want.RetryInterval = "memory", "", 0, 0
	want.MaxQueueBytes = 64 << 20
	if memory.Delivery != want {
		t.Fatalf("memory opt-out=%+v want %+v", memory.Delivery, want)
	}
	for _, c := range []Config{cfg, memory} {
		normalized, err := c.Normalize()
		if err != nil || normalized.Delivery != c.Delivery {
			t.Fatalf("normalization not idempotent: %+v %v", normalized.Delivery, err)
		}
	}
	t.Setenv("OTEL_DOCKER_DELIVERY_MODE", "")

	// Explicit LOGS_* override
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "https://collector:4318")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "http/protobuf")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_INSECURE", "true")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "k=v,x=y")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", "gzip")
	if _, err := FromEnv(); err == nil {
		t.Fatal("accepted insecure=true with HTTPS")
	}
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_INSECURE", "false")
	cfg, err = FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != "https://collector:4318" {
		t.Fatalf("endpoint=%q", cfg.Endpoint)
	}
	if cfg.Protocol != "http" {
		t.Fatalf("protocol=%q", cfg.Protocol)
	}
	if cfg.Insecure {
		t.Fatalf("insecure expected false")
	}
	if len(cfg.Headers) != 2 || cfg.Headers["k"] != "v" || cfg.Headers["x"] != "y" {
		t.Fatalf("headers=%v", cfg.Headers)
	}
	if cfg.Compression != "gzip" {
		t.Fatalf("compression=%q", cfg.Compression)
	}

	// Fallback to generic vars
	_ = os.Unsetenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "collector:4317")
	_ = os.Unsetenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "grpc")
	_ = os.Unsetenv("OTEL_EXPORTER_OTLP_LOGS_INSECURE")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "TRUE")
	_ = os.Unsetenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "a=b")
	cfg, err = FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Endpoint != "http://collector:4317" {
		t.Fatalf("endpoint=%q", cfg.Endpoint)
	}
	if cfg.Protocol != "grpc" {
		t.Fatalf("protocol=%q", cfg.Protocol)
	}
	if !cfg.Insecure {
		t.Fatalf("insecure expected true")
	}
	if cfg.Headers["a"] != "b" {
		t.Fatalf("headers=%v", cfg.Headers)
	}
}

func TestDeliveryEnvironment(t *testing.T) {
	t.Run("memory", func(t *testing.T) {
		t.Setenv("OTEL_DOCKER_DELIVERY_MODE", "memory")
		t.Setenv("OTEL_DOCKER_QUEUE_MAX_BYTES", "12345")
		cfg, err := FromEnv()
		if err != nil || cfg.Delivery.MaxQueueBytes != 12345 {
			t.Fatalf("memory queue limit=%d, err=%v", cfg.Delivery.MaxQueueBytes, err)
		}
	})
	for name, value := range map[string]string{
		"OTEL_DOCKER_SPOOL_DIR": "/var/lib/otel-logs", "OTEL_DOCKER_METRICS_ADDR": "127.0.0.1:9090",
		"OTEL_DOCKER_SPOOL_MAX_BYTES": "12345", "OTEL_DOCKER_RETRY_INTERVAL": "250ms",
		"OTEL_DOCKER_MAX_RECORD_BYTES": "4096", "OTEL_DOCKER_CONTAINER_MAX_BYTES": "8192",
		"OTEL_DOCKER_OTLP_MAX_REQUEST_BYTES": "10485760",
	} {
		t.Setenv(name, value)
	}
	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	want := Delivery{Mode: "durable", SpoolDir: "/var/lib/otel-logs", MetricsAddr: "127.0.0.1:9090", MaxSpoolBytes: 12345,
		MaxRecordBytes: 4096, ContainerMaxBytes: 8192, RetryInterval: 250 * time.Millisecond}
	if cfg.Delivery != want {
		t.Fatalf("delivery=%+v want %+v", cfg.Delivery, want)
	}
	if cfg.MaxRequestBytes != 10<<20 {
		t.Fatalf("request limit=%d, want 10 MiB", cfg.MaxRequestBytes)
	}
	for _, name := range []string{"OTEL_DOCKER_SPOOL_MAX_BYTES", "OTEL_DOCKER_MAX_RECORD_BYTES", "OTEL_DOCKER_CONTAINER_MAX_BYTES", "OTEL_DOCKER_QUEUE_MAX_BYTES", "OTEL_DOCKER_RETRY_INTERVAL", "OTEL_DOCKER_OTLP_MAX_REQUEST_BYTES"} {
		for _, value := range []string{"0", "-1", "invalid", "999999999999999999999999999999999"} {
			t.Run(name+"="+value, func(t *testing.T) {
				t.Setenv(name, value)
				if _, err := FromEnv(); err == nil {
					t.Fatal("accepted invalid delivery option")
				}
			})
		}
	}
}

func TestTransportValidation(t *testing.T) {
	for _, cfg := range []Config{
		{Delivery: Delivery{Mode: "typo"}}, {Delivery: Delivery{SpoolDir: "relative"}},
		{Delivery: Delivery{Mode: "memory", SpoolDir: "/var/lib/otel-logs"}},
		{Delivery: Delivery{Mode: "memory", MaxSpoolBytes: 1024}},
		{Delivery: Delivery{Mode: "durable", MaxQueueBytes: 1024}},
		{Delivery: Delivery{Mode: "memory", RetryInterval: time.Second}},
		{Protocol: "typo"}, {Compression: "zip"}, {Endpoint: "collector"},
		{Endpoint: "ftp://collector:4317"}, {Endpoint: "https://user:secret@collector"},
		{Endpoint: "https://collector:0"}, {Endpoint: "https://collector:65536"},
		{Endpoint: "https://collector/?secret=value"}, {Endpoint: "https://collector/#fragment"},
		{Endpoint: "https://collector/path"}, {Endpoint: "https://collector", Insecure: true},
		{ClientCertificate: "client.pem"}, {ClientKey: "key.pem"},
		{Endpoint: "http://collector", CACertificate: "ca.pem"},
		{Headers: map[string]string{"Authorization": "secret\r\ninjected: value"}},
	} {
		if _, err := cfg.Normalize(); err == nil {
			t.Fatalf("accepted invalid configuration: %+v", cfg)
		}
	}
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "collector:4317")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_INSECURE", "false")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "Authorization=Bearer%20test%2Ctoken")
	cfg, err := FromEnv()
	if err != nil || cfg.Endpoint != "https://collector:4317" || cfg.Headers["Authorization"] != "Bearer test,token" {
		t.Fatalf("logs overrides/encoded headers: %+v %v", cfg, err)
	}
	for name, value := range map[string]string{"OTEL_EXPORTER_OTLP_LOGS_INSECURE": "typo", "OTEL_EXPORTER_OTLP_LOGS_HEADERS": "malformed"} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(name, value)
			if _, err := FromEnv(); err == nil {
				t.Fatal("accepted malformed environment setting")
			}
		})
	}
}
