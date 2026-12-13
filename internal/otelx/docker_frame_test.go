package otelx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/docker/docker/api/types/plugins/logdriver"
	"go.opentelemetry.io/otel/attribute"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

func TestDockerFIFOBackpressureBudget(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name         string
		budget       int
		pending, wal int64
		wait         bool
	}{
		{"just-below", 4 * mib, 4*mib - 1, 2 * mib, false},
		{"one-default-request", 4 * mib, 4 * mib, 2 * mib, true},
		{"same-backlog-with-larger-budget", 10 * mib, 4 * mib, 2 * mib, false},
		{"one-larger-request", 10 * mib, 10 * mib, 5 * mib, true},
		{"spool-near-quota", 10 * mib, 8 * mib, 7 * mib, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &deliveryProcessor{maxRequestBytes: tc.budget, otlpBytes: tc.pending, bytes: tc.wal,
					options: config.Delivery{MaxSpoolBytes: 8 * mib}, ctx: t.Context(), progress: make(chan struct{})}
				s := &DockerSource{delivery: p}
				in := bufio.NewReader(strings.NewReader(""))
				for _, wait := range []bool{tc.wait, false} { // Only once until the exporter makes progress.
					start := time.Now()
					if err := s.ReadAndPersist(in); err != io.EOF {
						t.Fatal(err)
					}
					if elapsed := time.Since(start); (elapsed > 0) != wait || elapsed > 50*time.Millisecond {
						t.Fatalf("waited %v, want pause=%v (at most 50 ms)", elapsed, wait)
					}
				}
			})
		})
	}
}

func TestRawDockerFrameCrashReplay(t *testing.T) {
	body := []byte{0xff, 0, 'x'}
	entry := &logdriver.LogEntry{Source: "stderr", TimeNano: 700123, Line: body, Partial: true,
		PartialLogMetadata: &logdriver.PartialLogEntryMetadata{Id: "fragment", Ordinal: 7, Last: true}}
	payload, err := entry.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	payload = append(payload, 0x78, 0x03) // Unknown varint field in the original Docker payload.
	text := &logdriver.LogEntry{Source: "stdout", TimeNano: 800456, Line: []byte("next line")}
	textPayload, err := text.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	open := func(dir string, srv *httptest.Server) *Provider {
		t.Helper()
		_, p, err := SetupProvider(context.Background(), config.Config{Protocol: "http", Endpoint: srv.URL,
			Delivery: config.Delivery{SpoolDir: dir, RetryInterval: 5 * time.Millisecond}})
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if dir := os.Getenv("OTEL_RAW_FRAME_CRASH_DIR"); dir != "" {
		var down atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if down.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
		}))
		p := open(dir, srv)
		s, err := p.NewDockerSource([]attribute.KeyValue{attribute.String("docker.container.id", "keep-id"),
			attribute.String("docker.container.name", "before"), attribute.String("docker.image.name", "image:v1"), attribute.String("docker.label.tag", "old")})
		if err != nil || s == nil {
			t.Fatalf("raw source: %v", err)
		}
		emit := func(values ...[]byte) {
			t.Helper()
			var input []byte
			for _, value := range values {
				input = binary.BigEndian.AppendUint32(input, uint32(len(value)))
				input = append(input, value...)
			}
			if err := s.ReadAndPersist(bufio.NewReader(bytes.NewReader(input))); err != nil {
				t.Fatal(err)
			}
		}
		emit(nil) // Valid empty protobuf. Flush and ensure it never reappears.
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := p.ForceFlush(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
		down.Store(true)
		emit(payload, textPayload)
		segments := p.delivery.wal.segments
		data, err := os.ReadFile(segments[len(segments)-1].path)
		if err != nil || !bytes.Contains(data, payload) {
			t.Fatalf("WAL missing original pending Docker payload: %v", err)
		}
		os.Exit(29)
	}

	dir := t.TempDir()
	before := time.Now()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRawDockerFrameCrashReplay$")
	cmd.Env = append(os.Environ(), "OTEL_RAW_FRAME_CRASH_DIR="+dir, "OTEL_RESOURCE_ATTRIBUTES=test.origin=before-crash")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 29 {
		t.Fatalf("crash helper: %v\n%s", err, output)
	}
	after := time.Now()
	var received atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		data, err := io.ReadAll(req.Body)
		var rr collectorlogs.ExportLogsServiceRequest
		if err != nil || proto.Unmarshal(data, &rr) != nil {
			t.Error("invalid OTLP request")
			w.WriteHeader(400)
			return
		}
		for _, rl := range rr.ResourceLogs {
			found := false
			for _, a := range rl.Resource.Attributes {
				found = found || (a.Key == "test.origin" && a.Value.GetStringValue() == "before-crash")
			}
			if !found {
				t.Error("lost original resource")
			}
			for _, sl := range rl.ScopeLogs {
				if sl.Scope.Name != "otel-docker-logging-driver" {
					t.Error("lost original scope")
				}
				for _, r := range sl.LogRecords {
					ordinalInReplay := received.Add(1)
					if r.ObservedTimeUnixNano < uint64(before.UnixNano()) || r.ObservedTimeUnixNano > uint64(after.UnixNano()) {
						t.Errorf("lost observed timestamp: %v", r)
					}
					attrs := make(map[string]string)
					var ordinal int64
					var partial, last bool
					for _, a := range r.Attributes {
						attrs[a.Key] = a.Value.GetStringValue()
						switch a.Key {
						case "docker.partial.ordinal":
							ordinal = a.Value.GetIntValue()
						case "docker.partial":
							partial = a.Value.GetBoolValue()
						case "docker.partial.last":
							last = a.Value.GetBoolValue()
						}
					}
					if attrs["docker.label.tag"] != "old" || attrs["docker.container.id"] != "keep-id" || attrs["docker.container.name"] != "before" || attrs["docker.image.name"] != "image:v1" {
						t.Errorf("lost Docker metadata: %v", r.Attributes)
					}
					switch ordinalInReplay {
					case 1:
						if !bytes.Equal(r.Body.GetBytesValue(), body) || r.TimeUnixNano != 700123 || attrs["docker.stream"] != "stderr" || attrs["docker.partial.id"] != "fragment" || ordinal != 7 || !partial || !last {
							t.Errorf("incorrect first replay: %v", r)
						}
					case 2:
						if r.Body.GetStringValue() != string(text.Line) || r.TimeUnixNano != uint64(text.TimeNano) || attrs["docker.stream"] != "stdout" || len(attrs) != 5 {
							t.Errorf("incorrect second replay: %v", r)
						}
					default:
						t.Errorf("unexpected replay: %v", r)
					}
				}
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// A quota that fits the frame but not its snapshot must not silently
	// discard it on startup, regardless of the storage backend.
	_, limited, err := SetupProvider(ctx, config.Config{Protocol: "http", Endpoint: srv.URL,
		Delivery: config.Delivery{SpoolDir: dir, MaxSpoolBytes: int64(rawHeader + len(payload))}})
	if err == nil {
		_ = limited.Shutdown(ctx)
		t.Fatal("recovery did not charge the snapshot")
	}
	if !strings.Contains(err.Error(), "existing spool exceeds") {
		t.Fatalf("wrong quota error: %v", err)
	}
	for range 2 {
		p := open(dir, srv)
		if err := p.ForceFlush(ctx); err != nil {
			t.Fatal(err)
		}
		if err := p.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if received.Load() != 2 {
		t.Fatalf("expected exactly two replays, got %d", received.Load())
	}
}

func TestDockerFIFOResumesAtFirstBlockedFrame(t *testing.T) {
	for _, limit := range []string{"container", "spool"} {
		t.Run(limit, func(t *testing.T) {
			options := config.Delivery{SpoolDir: t.TempDir()}
			if limit == "container" {
				options.ContainerMaxBytes = 16 << 10
			} else {
				options.MaxSpoolBytes = 16 << 10
			}
			want := []string{strings.Repeat("a", 10000), strings.Repeat("b", 10000), "small", strings.Repeat("c", 10000)}
			received := make(chan string, 16)
			srv := batchHTTPReceiver(t, func(_ int, bodies []string) int {
				time.Sleep(75 * time.Millisecond) // Longer than the soft backlog pause.
				for _, body := range bodies {
					received <- body
				}
				return http.StatusOK
			})
			p := startBatchProvider(t, srv.URL, "http", "none", options, 0)
			s, err := p.NewDockerSource([]attribute.KeyValue{attribute.String("docker.container.id", "limited"),
				attribute.String("docker.container.name", "name"), attribute.String("docker.image.name", "image")})
			if err != nil {
				t.Fatal(err)
			}
			r, err := p.Subscribe("limited", true)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			var frames []byte
			for _, body := range want {
				data, err := (&logdriver.LogEntry{Source: "stdout", TimeNano: 123, Line: []byte(body)}).Marshal()
				if err != nil {
					t.Fatal(err)
				}
				frames = binary.BigEndian.AppendUint32(frames, uint32(len(data)))
				frames = append(frames, data...)
			}
			if err := s.ReadAndPersist(bufio.NewReaderSize(bytes.NewReader(frames), len(frames))); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			if err := p.ForceFlush(ctx); err != nil {
				t.Fatal(err)
			}
			if len(received) != len(want) {
				t.Fatalf("exported %d of %d frames", len(received), len(want))
			}
			r.Close()
			for i, body := range want {
				entry, more, err := r.Next(ctx)
				if <-received != body || err != nil || string(entry.Line) != body || more != (i+1 < len(want)) {
					t.Fatalf("export or live stream out of order at frame %d: %v", i, err)
				}
			}
		})
	}
}

func TestRawSnapshotChargedOnce(t *testing.T) {
	var available atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !available.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer srv.Close()
	dir := t.TempDir()
	cfg := config.Config{Protocol: "http", Endpoint: srv.URL,
		Delivery: config.Delivery{SpoolDir: dir, RetryInterval: 5 * time.Millisecond, MetricsAddr: metricsAddress(t)}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	attrs := []attribute.KeyValue{attribute.String("docker.container.id", "quota-id"), attribute.String("docker.container.name", "name"), attribute.String("docker.image.name", "image")}
	open := func() (*Provider, *DockerSource) {
		t.Helper()
		_, p, err := SetupProvider(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		s, err := p.NewDockerSource(attrs)
		if err != nil || s == nil {
			t.Fatalf("raw source: %v", err)
		}
		return p, s
	}
	p, sample := open()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	entry := logdriver.LogEntry{Source: "stdout", TimeNano: 100, Line: []byte("quota")}
	data, err := entry.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	frameSize := int64(rawHeader + len(data))
	cfg.Delivery.ContainerMaxBytes = 2*frameSize + sample.bytes()
	p, source := open()
	defer func() { _ = p.Shutdown(ctx) }()
	if source.bytes() != sample.bytes() {
		t.Fatal("source size changed across providers")
	}
	frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(data))), data...)
	input := bytes.Repeat(frame, 3)
	// A malformed fourth frame terminates the stream but must not discard its valid prefix.
	input = append(input, 0, 0, 0, 1, 0x80)
	if err := source.ReadAndPersist(bufio.NewReader(bytes.NewReader(input))); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("invalid frame after valid prefix: %v", err)
	}
	requireMetrics(t, cfg.Delivery.MetricsAddr, "otel_docker_queued_records 2",
		fmt.Sprintf("otel_docker_spool_bytes %d", cfg.Delivery.ContainerMaxBytes), `otel_docker_dropped_records_total{reason="container_full"} 1`)
	available.Store(true)
	if err := p.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	requireMetrics(t, cfg.Delivery.MetricsAddr, "otel_docker_spool_bytes 0", "otel_docker_exported_records_total 2")
}
