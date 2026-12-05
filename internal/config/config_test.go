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
		"something-else": "",
	}
	for in, want := range cases {
		if got := normalizeProtocol(in); got != want {
			t.Fatalf("normalizeProtocol(%q)=%q want %q", in, got, want)
		}
	}
}

func TestParseHeaders(t *testing.T) {
	m := parseHeaders("")
	if len(m) != 0 {
		t.Fatalf("expected empty map, got %v", m)
	}

	m = parseHeaders("a=b, c=d ,e=f=g")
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
		"OTEL_DOCKER_SPOOL_DIR",
		"OTEL_DOCKER_METRICS_ADDR",
		"OTEL_DOCKER_SPOOL_MAX_BYTES",
		"OTEL_DOCKER_QUEUE_SIZE",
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
	if cfg.Delivery != (Delivery{}) {
		t.Fatalf("delivery must be opt-in: %+v", cfg.Delivery)
	}

	// Explicit LOGS_* override
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "https://collector:4318")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_PROTOCOL", "http/protobuf")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_INSECURE", "true")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_HEADERS", "k=v,x=y")
	_ = os.Setenv("OTEL_EXPORTER_OTLP_LOGS_COMPRESSION", "gzip")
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
	if !cfg.Insecure {
		t.Fatalf("insecure expected true")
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
	if cfg.Endpoint != "collector:4317" {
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
	for name, value := range map[string]string{
		"OTEL_DOCKER_SPOOL_DIR": "/var/lib/otel-logs", "OTEL_DOCKER_METRICS_ADDR": "127.0.0.1:9090",
		"OTEL_DOCKER_SPOOL_MAX_BYTES": "12345", "OTEL_DOCKER_QUEUE_SIZE": "17", "OTEL_DOCKER_RETRY_INTERVAL": "250ms",
	} {
		t.Setenv(name, value)
	}
	cfg, err := FromEnv()
	if err != nil {
		t.Fatal(err)
	}
	want := Delivery{SpoolDir: "/var/lib/otel-logs", MetricsAddr: "127.0.0.1:9090", MaxSpoolBytes: 12345, QueueSize: 17, RetryInterval: 250 * time.Millisecond}
	if cfg.Delivery != want {
		t.Fatalf("delivery=%+v want %+v", cfg.Delivery, want)
	}
	for _, name := range []string{"OTEL_DOCKER_SPOOL_MAX_BYTES", "OTEL_DOCKER_QUEUE_SIZE", "OTEL_DOCKER_RETRY_INTERVAL"} {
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
