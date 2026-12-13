package otelx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/plugins/logdriver"
	"go.opentelemetry.io/otel/attribute"
	olog "go.opentelemetry.io/otel/log"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

func TestOTLPBatchByteBudget(t *testing.T) {
	for _, tc := range []struct {
		name            string
		count           int
		attrBytes       int
		maxRequestBytes int
		batches         int
	}{
		{"small-logs", 8200, 0, 0, 1},
		{"repeated-attributes", 720, 8 << 10, 0, 2},
		{"larger-budget-fits", 720, 8 << 10, 10 << 20, 1},
		{"larger-budget-splits", 720, 16 << 10, 10 << 20, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := make([]string, tc.count)
			for i := range bodies {
				bodies[i] = fmt.Sprintf("%04d-%s", i, strings.Repeat("x", i%41))
			}
			options := seedExportBacklog(t, bodies, tc.attrBytes)
			var received []string
			batches := 0
			var mu sync.Mutex
			limit := tc.maxRequestBytes
			if limit == 0 {
				limit = 4 << 20
			}
			s := batchHTTPReceiver(t, func(size int, body []string) int {
				mu.Lock()
				defer mu.Unlock()
				batches++
				received = append(received, body...)
				if size > limit {
					t.Errorf("sent %d bytes over the local %d byte limit", size, limit)
				}
				return http.StatusOK
			})
			p := startBatchProvider(t, s.URL, "http", "none", options, tc.maxRequestBytes)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := p.ForceFlush(ctx); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			if batches != tc.batches || !slices.Equal(received, bodies) {
				t.Fatalf("got %d batches and %d records, want %d batches with all %d records in FIFO order", batches, len(received), tc.batches, tc.count)
			}
		})
	}
}

func TestOTLPHTTPSizeSplitAcknowledgesOnlySuccessfulPrefix(t *testing.T) {
	bodies := []string{strings.Repeat("a", 900), strings.Repeat("b", 1100), strings.Repeat("c", 1200), strings.Repeat("d", 700), strings.Repeat("e", 800)}
	options := seedExportBacklog(t, bodies, 0)
	attempts := make(chan []string, 8)
	var recovered atomic.Bool
	s := batchHTTPReceiver(t, func(size int, body []string) int {
		attempts <- body
		if !recovered.Load() {
			if size > 4096 {
				return http.StatusRequestEntityTooLarge
			}
			if len(body) == 0 || body[0] != bodies[0] {
				return http.StatusBadRequest
			}
		}
		return http.StatusOK
	})
	p := startBatchProvider(t, s.URL, "http", "none", options, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, want := range [][]string{bodies, bodies[:2], bodies[2:]} {
		select {
		case got := <-attempts:
			if !slices.Equal(got, want) {
				t.Fatalf("request contained %d unexpected records, wanted %d in FIFO order", len(got), len(want))
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for split request")
		}
	}
	stop, stopCancel := context.WithTimeout(ctx, 30*time.Millisecond)
	err := p.Shutdown(stop)
	stopCancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown during suffix failure: %v", err)
	}
	recovered.Store(true)
	p = startBatchProvider(t, s.URL, "http", "none", options, 0)
	if err := p.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-attempts:
		if !slices.Equal(got, bodies[2:]) || len(attempts) != 0 {
			t.Fatalf("restart did not replay only the unacknowledged suffix; got %d records", len(got))
		}
	default:
		t.Fatal("flush completed without replaying the unacknowledged suffix")
	}
}

func TestOTLPGRPCSizeSplit(t *testing.T) {
	bodies := make([]string, 7)
	for i := range bodies {
		bodies[i] = fmt.Sprint(i) + strings.Repeat("x", 1900+i*13)
	}
	options := seedExportBacklog(t, bodies, 0)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := grpc.NewServer(grpc.MaxRecvMsgSize(5 << 10))
	var mu sync.Mutex
	var got []string
	collectorlogs.RegisterLogsServiceServer(s, batchGRPCReceiver{receive: func(req *collectorlogs.ExportLogsServiceRequest) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, batchBodies(req)...)
	}})
	go func() { _ = s.Serve(l) }()
	t.Cleanup(s.Stop)
	p := startBatchProvider(t, "http://"+l.Addr().String(), "grpc", "gzip", options, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, bodies) {
		t.Fatalf("got %d records, want all %d in FIFO order", len(got), len(bodies))
	}
}

type batchGRPCReceiver struct {
	collectorlogs.UnimplementedLogsServiceServer
	receive func(*collectorlogs.ExportLogsServiceRequest)
}

func (s batchGRPCReceiver) Export(_ context.Context, req *collectorlogs.ExportLogsServiceRequest) (*collectorlogs.ExportLogsServiceResponse, error) {
	s.receive(req)
	return &collectorlogs.ExportLogsServiceResponse{}, nil
}

func batchBodies(req *collectorlogs.ExportLogsServiceRequest) []string {
	var bodies []string
	for _, rl := range req.ResourceLogs {
		for _, sl := range rl.ScopeLogs {
			for _, rec := range sl.LogRecords {
				bodies = append(bodies, rec.Body.GetStringValue())
			}
		}
	}
	return bodies
}

func batchHTTPReceiver(t *testing.T, receive func(int, []string) int) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		var req collectorlogs.ExportLogsServiceRequest
		if err == nil {
			err = proto.Unmarshal(data, &req)
		}
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		code := receive(len(data), batchBodies(&req))
		if code == http.StatusBadRequest {
			// The status, not a phrase in the body, determines splitting.
			http.Error(w, "proxy said: 413 Request Entity Too Large", code)
			return
		}
		w.WriteHeader(code)
	}))
	t.Cleanup(s.Close)
	return s
}

func startBatchProvider(t *testing.T, endpoint, protocol, compression string, options config.Delivery, maxRequestBytes int) *Provider {
	t.Helper()
	_, p, err := SetupProvider(context.Background(), config.Config{Endpoint: endpoint, Protocol: protocol, Compression: compression,
		Delivery: options, MaxRequestBytes: maxRequestBytes})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = p.Shutdown(ctx)
	})
	return p
}

func seedExportBacklog(t *testing.T, bodies []string, attrBytes int) config.Delivery {
	t.Helper()
	options := config.Delivery{SpoolDir: t.TempDir(), MetricsAddr: metricsAddress(t), RetryInterval: time.Hour}
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer down.Close()
	p := startBatchProvider(t, down.URL, "http", "none", options, 0)
	s, err := p.NewDockerSource([]attribute.KeyValue{
		attribute.String("docker.container.id", "batch-test"), attribute.String("docker.container.name", "test"),
		attribute.String("docker.image.name", "test:v1"),
		// Nested values are not estimated by the raw Docker fast path.
		{Key: "test.metadata", Value: attribute.MapValue(attribute.String("value", strings.Repeat("x", attrBytes)))},
	})
	if err != nil {
		t.Fatal(err)
	}
	var frames []byte
	for _, body := range bodies {
		data, err := (&logdriver.LogEntry{Source: "stdout", TimeNano: 123, Line: []byte(body)}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		frames = binary.BigEndian.AppendUint32(frames, uint32(len(data)))
		frames = append(frames, data...)
	}
	in := bufio.NewReaderSize(bytes.NewReader(frames), len(frames))
	for {
		if err := s.ReadAndPersist(in); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
			break
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := p.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown during outage: %v", err)
	}
	return options
}

func metricsAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func scrape(t *testing.T, addr string) string {
	t.Helper()
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get("http://" + addr + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("metrics status %s", resp.Status)
	}
	return string(data)
}

func requireMetrics(t *testing.T, addr string, lines ...string) {
	t.Helper()
	metrics := scrape(t, addr)
	for _, line := range lines {
		if !strings.Contains(metrics, "\n"+line+"\n") {
			t.Fatalf("missing metric %q:\n%s", line, metrics)
		}
	}
}

// A receiver rejects the first batch, then recovers. This exercises the real
// HTTP exporter and the public provider, not a mocked Export method.
func TestDurableOutageCapacityAndMetrics(t *testing.T) {
	var healthy atomic.Bool
	var failures atomic.Int32
	var mu sync.Mutex
	var bodies []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			failures.Add(1)
			w.WriteHeader(400)
			return
		}
		data, _ := io.ReadAll(r.Body)
		var req collectorlogs.ExportLogsServiceRequest
		if err := proto.Unmarshal(data, &req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		for _, rl := range req.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, rec := range sl.LogRecords {
					bodies = append(bodies, rec.Body.GetStringValue())
				}
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	addr := metricsAddress(t)
	_, provider, err := SetupProvider(context.Background(), config.Config{Endpoint: server.URL, Protocol: "http",
		Delivery: config.Delivery{SpoolDir: t.TempDir(), MaxSpoolBytes: 8 << 10, RetryInterval: time.Millisecond, MetricsAddr: addr}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = provider.Shutdown(ctx)
	})
	for _, body := range []string{"first", "second", strings.Repeat("overflow", 1024)} {
		provider.Logger("test").Emit(context.Background(), BuildRecord(time.Unix(123, 456), body, olog.SeverityInfo, attribute.String("docker.container.id", "noisy")))
	}
	requireMetrics(t, addr, "otel_docker_accepted_records_total 2", "otel_docker_queued_records 2", `otel_docker_dropped_records_total{reason="spool_full"} 1`,
		`otel_docker_container_dropped_records_total{container_id="noisy",reason="spool_full"} 1`)
	deadline := time.Now().Add(2 * time.Second)
	for failures.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if failures.Load() == 0 {
		t.Fatal("receiver outage not exercised")
	}
	flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
	if err := provider.ForceFlush(flushCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("flush during outage: %v", err)
	}
	flushCancel()
	healthy.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := provider.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	requireMetrics(t, addr, "otel_docker_exported_records_total 2", "otel_docker_queued_records 0", "otel_docker_spool_bytes 0", `otel_docker_dropped_records_total{reason="export"} 0`)
	mu.Lock()
	defer mu.Unlock()
	if fmt.Sprint(bodies) != "[first second]" {
		t.Fatalf("delivered %v", bodies)
	}
}

func TestDeliveryMemoryAndByteLimitDrops(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprint("durable=", durable), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400) }))
			defer server.Close()
			addr := metricsAddress(t)
			options := config.Delivery{MetricsAddr: addr}
			if durable {
				options.SpoolDir = t.TempDir()
				options.MaxSpoolBytes = 1
			} else {
				options.Mode = "memory"
				options.MaxQueueBytes = 4096
				options.ContainerMaxBytes = 4096
			}
			_, provider, err := SetupProvider(context.Background(), config.Config{Endpoint: server.URL, Protocol: "http", Delivery: options})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			defer func() { _ = provider.Shutdown(ctx) }()
			provider.Logger("test").Emit(ctx, BuildRecord(time.Now(), strings.Repeat("x", 2000), olog.SeverityInfo))
			if err := provider.ForceFlush(ctx); err != nil {
				t.Fatal(err)
			}
			if durable {
				requireMetrics(t, addr, "otel_docker_accepted_records_total 0", `otel_docker_dropped_records_total{reason="spool_full"} 1`,
					`otel_docker_container_dropped_records_total{container_id="unknown",reason="spool_full"} 1`)
			} else {
				// Discarding a failed memory export must release both byte quotas.
				provider.Logger("test").Emit(ctx, BuildRecord(time.Now(), strings.Repeat("x", 2000), olog.SeverityInfo))
				if err := provider.ForceFlush(ctx); err != nil {
					t.Fatal(err)
				}
				requireMetrics(t, addr, "otel_docker_accepted_records_total 2", "otel_docker_export_errors_total 2", `otel_docker_dropped_records_total{reason="export"} 2`,
					`otel_docker_container_dropped_records_total{container_id="unknown",reason="export"} 2`, `otel_docker_dropped_records_total{reason="container_full"} 0`)
			}
			requireMetrics(t, addr, "otel_docker_queued_records 0", "otel_docker_exported_records_total 0")
		})
	}
}

func TestDeliveryByteLimitBoundaries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400) }))
	defer server.Close()
	start := func(t *testing.T, options config.Delivery) (*Provider, string) {
		t.Helper()
		options.SpoolDir, options.MetricsAddr, options.RetryInterval = t.TempDir(), metricsAddress(t), time.Hour
		_, provider, err := SetupProvider(context.Background(), config.Config{Endpoint: server.URL, Protocol: "http", Delivery: options})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			_ = provider.Shutdown(ctx)
		})
		return provider, options.MetricsAddr
	}
	r := BuildRecord(time.Unix(123, 456), "identical encoded record", olog.SeverityInfo)
	r.SetObservedTimestamp(time.Unix(789, 123))
	provider, addr := start(t, config.Delivery{})
	provider.Logger("byte-boundary").Emit(context.Background(), r)
	// Calibrate through the public byte metric rather than depending on a fixed
	// serialization size. Identical retained records must have identical cost.
	var encoded float64
	for line := range strings.SplitSeq(scrape(t, addr), "\n") {
		if n, err := fmt.Sscanf(line, "otel_docker_spool_bytes %f", &encoded); err == nil && n == 1 {
			break
		}
	}
	size := int64(encoded)
	if size <= int64(len(r.Body().AsString())) {
		t.Fatalf("encoded size %d does not include metadata", size)
	}
	for _, tc := range []struct {
		name     string
		options  config.Delivery
		emits    int
		accepted int
		reason   string
	}{
		{"record-exact", config.Delivery{MaxRecordBytes: size}, 1, 1, "oversized"},
		{"record-over", config.Delivery{MaxRecordBytes: size - 1}, 1, 0, "oversized"},
		{"container-exact", config.Delivery{ContainerMaxBytes: 2 * size}, 3, 2, "container_full"},
		{"container-over", config.Delivery{ContainerMaxBytes: 2*size - 1}, 2, 1, "container_full"},
		{"concurrent-spool-exact", config.Delivery{MaxSpoolBytes: 3 * size}, 32, 3, "spool_full"},
		{"concurrent-spool-over", config.Delivery{MaxSpoolBytes: 3*size - 1}, 32, 2, "spool_full"},
		{"concurrent-container", config.Delivery{ContainerMaxBytes: 2*size - 1}, 32, 1, "container_full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, addr := start(t, tc.options)
			var writers sync.WaitGroup
			for range tc.emits {
				writers.Go(func() { provider.Logger("byte-boundary").Emit(context.Background(), r) })
			}
			writers.Wait()
			requireMetrics(t, addr, fmt.Sprint("otel_docker_accepted_records_total ", tc.accepted),
				fmt.Sprint("otel_docker_spool_bytes ", int64(tc.accepted)*size),
				fmt.Sprintf("otel_docker_dropped_records_total{reason=%q} %d", tc.reason, tc.emits-tc.accepted))
		})
	}
}

func TestDeliveryContainerIsolationAndRecordLimits(t *testing.T) {
	for _, durable := range []bool{false, true} {
		t.Run(fmt.Sprint("durable=", durable), func(t *testing.T) {
			gate := make(chan struct{})
			started := make(chan struct{}, 1)
			var mu sync.Mutex
			bodies := map[string]int{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(r.Body)
				var req collectorlogs.ExportLogsServiceRequest
				if err := proto.Unmarshal(data, &req); err != nil {
					t.Error(err)
					w.WriteHeader(400)
					return
				}
				select {
				case started <- struct{}{}:
				default:
				}
				select {
				case <-r.Context().Done():
					return
				case <-gate:
				}
				mu.Lock()
				defer mu.Unlock()
				for _, rl := range req.ResourceLogs {
					for _, sl := range rl.ScopeLogs {
						for _, rec := range sl.LogRecords {
							bodies[rec.Body.GetStringValue()]++
						}
					}
				}
				w.Header().Set("Content-Type", "application/x-protobuf")
			}))
			defer server.Close()
			defer func() {
				select {
				case <-gate:
				default:
					close(gate)
				}
			}()
			options := config.Delivery{MetricsAddr: metricsAddress(t), MaxRecordBytes: 8192, ContainerMaxBytes: 4096}
			if durable {
				options.SpoolDir = t.TempDir()
			} else {
				options.Mode = "memory"
				options.MaxQueueBytes = 6000
			}
			_, provider, err := SetupProvider(context.Background(), config.Config{Endpoint: server.URL, Protocol: "http", Delivery: options})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = provider.Shutdown(ctx)
			})
			emit := func(id, body string, attrs ...attribute.KeyValue) {
				attrs = append(attrs, attribute.String("docker.container.id", id))
				provider.Logger("quota-test").Emit(context.Background(), BuildRecord(time.Unix(123, 456), body, olog.SeverityInfo, attrs...))
			}
			a, b, c := "a"+strings.Repeat("x", 2000), "b"+strings.Repeat("x", 2000), "c"+strings.Repeat("x", 2000)
			emit("A", a)
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("first record never reached in-flight export")
			}
			emit("A", "rejected"+strings.Repeat("x", 2000))
			emit("B", b) // Another container must still have capacity.
			emit("A", strings.Repeat("x", 9000))
			emit("B", "small body, oversized metadata", attribute.String("large.label", strings.Repeat("x", 9000)))
			requireMetrics(t, options.MetricsAddr, "otel_docker_accepted_records_total 2", "otel_docker_queued_records 2",
				`otel_docker_dropped_records_total{reason="container_full"} 1`, `otel_docker_dropped_records_total{reason="oversized"} 2`,
				`otel_docker_container_dropped_records_total{container_id="A",reason="container_full"} 1`,
				`otel_docker_container_dropped_records_total{container_id="A",reason="oversized"} 1`,
				`otel_docker_container_dropped_records_total{container_id="B",reason="oversized"} 1`)
			wantAccepted, wantExported := 3, 3
			if durable {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
				if err := provider.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("shutdown while blocked: %v", err)
				}
				cancel()
				options.MetricsAddr = metricsAddress(t)
				_, provider, err = SetupProvider(context.Background(), config.Config{Endpoint: server.URL, Protocol: "http", Delivery: options})
				if err != nil {
					t.Fatal(err)
				}
				emit("A", "still rejected"+strings.Repeat("x", 2000))
				emit("C", c)
				requireMetrics(t, options.MetricsAddr, "otel_docker_recovered_records_total 2", "otel_docker_accepted_records_total 1", "otel_docker_queued_records 3",
					`otel_docker_container_dropped_records_total{container_id="A",reason="container_full"} 1`)
				wantAccepted, wantExported = 2, 4
			} else {
				emit("C", c) // The in-flight record still counts against the shared byte limit.
				requireMetrics(t, options.MetricsAddr, "otel_docker_spool_bytes 0", "otel_docker_queued_records 2",
					`otel_docker_container_dropped_records_total{container_id="C",reason="queue_full"} 1`)
			}
			close(gate)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := provider.ForceFlush(ctx); err != nil {
				t.Fatal(err)
			}
			emit("A", a) // Successful acknowledgement must release this container's quota.
			if err := provider.ForceFlush(ctx); err != nil {
				t.Fatal(err)
			}
			requireMetrics(t, options.MetricsAddr, fmt.Sprint("otel_docker_accepted_records_total ", wantAccepted),
				fmt.Sprint("otel_docker_exported_records_total ", wantExported), "otel_docker_queued_records 0", "otel_docker_spool_bytes 0")
			mu.Lock()
			defer mu.Unlock()
			if bodies[a] != 2 || bodies[b] != 1 || (!durable && len(bodies) != 2) || (durable && (len(bodies) != 3 || bodies[c] != 1)) {
				t.Fatalf("incorrect delivered bodies: %d distinct, A=%d B=%d C=%d", len(bodies), bodies[a], bodies[b], bodies[c])
			}
		})
	}
}

// The subprocess exits without shutting down the provider or closing the WAL.
// Restart/replay must therefore depend on committed disk state, not a graceful
// shutdown flushing a RAM queue to disk.
func TestDurableCrashReplay(t *testing.T) {
	if dir := os.Getenv("OTEL_TEST_CRASH_SPOOL"); dir != "" {
		var healthy atomic.Bool
		healthy.Store(true)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if !healthy.Load() {
				w.WriteHeader(400)
				return
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
		}))
		_, provider, err := SetupProvider(context.Background(), config.Config{Endpoint: server.URL, Protocol: "http", Delivery: config.Delivery{SpoolDir: dir}})
		if err != nil {
			t.Fatal(err)
		}
		// Exercise acknowledgement alongside continuing admissions, then idle
		// flush. These records must not reappear after the abrupt exit below.
		for i := range 128 {
			provider.Logger("before-outage").Emit(context.Background(), BuildRecord(time.Now(), fmt.Sprint("acknowledged-", i), olog.SeverityInfo))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := provider.ForceFlush(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
		healthy.Store(false)
		var writers sync.WaitGroup
		for i := range 32 {
			writers.Go(func() {
				r := BuildRecord(time.Unix(123, int64(456+i)), fmt.Sprint("crash-", i), olog.SeverityError,
					attribute.String("container.id", "before-restart"), attribute.Int64("integer", 9007199254740993),
					attribute.KeyValue{Key: "nested", Value: attribute.MapValue(attribute.KeyValue{Key: "items", Value: attribute.SliceValue(attribute.Int64Value(42), attribute.ByteSliceValue([]byte{0, 255}))})})
				r.SetObservedTimestamp(time.Unix(789, 123))
				provider.Logger("crash-test", olog.WithInstrumentationVersion("before")).Emit(context.Background(), r)
			})
		}
		writers.Wait()
		fmt.Println("committed 32 records")
		os.Exit(23)
	}
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDurableCrashReplay$")
	cmd.Env = append(os.Environ(), "OTEL_TEST_CRASH_SPOOL="+dir, "OTEL_RESOURCE_ATTRIBUTES=test.resource=before-restart")
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err == nil || !strings.Contains(string(output), "committed 32 records") {
		t.Fatalf("crash helper: %s %v", output, err)
	}
	if !errors.As(err, &exit) || exit.ExitCode() != 23 {
		t.Fatalf("unexpected helper exit: %v %s", err, output)
	}
	// A configuration mistake must not discard the previously committed backlog.
	_, invalidProvider, err := SetupProvider(context.Background(), config.Config{Protocol: "http", Delivery: config.Delivery{SpoolDir: dir, MaxSpoolBytes: 1}})
	if err == nil || invalidProvider != nil || !strings.Contains(err.Error(), "existing spool exceeds") {
		t.Fatalf("accepted limits below existing backlog: %v", err)
	}
	var mu sync.Mutex
	var records int
	seen := make(map[int]bool)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var req collectorlogs.ExportLogsServiceRequest
		if err := proto.Unmarshal(data, &req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, rl := range req.ResourceLogs {
			foundResource := false
			for _, a := range rl.Resource.Attributes {
				if a.Key == "test.resource" && a.Value.GetStringValue() == "before-restart" {
					foundResource = true
				}
			}
			if !foundResource {
				t.Error("lost original resource")
			}
			for _, sl := range rl.ScopeLogs {
				if sl.Scope.Name != "crash-test" || sl.Scope.Version != "before" {
					t.Errorf("lost scope: %v", sl.Scope)
				}
				for _, rec := range sl.LogRecords {
					var id int
					if n, err := fmt.Sscanf(rec.Body.GetStringValue(), "crash-%d", &id); err != nil || n != 1 || id < 0 || id >= 32 || seen[id] {
						t.Errorf("unexpected or duplicate replay: %v", rec.Body)
					}
					seen[id] = true
					if rec.TimeUnixNano != uint64(time.Unix(123, int64(456+id)).UnixNano()) || rec.ObservedTimeUnixNano != uint64(time.Unix(789, 123).UnixNano()) || int(rec.SeverityNumber) != 17 {
						t.Errorf("lost record data: %v", rec)
					}
					if len(rec.Attributes) != 3 || rec.Attributes[0].Value.GetStringValue() != "before-restart" || rec.Attributes[1].Value.GetIntValue() != 9007199254740993 {
						t.Errorf("lost attributes: %v", rec.Attributes)
					} else {
						items := rec.Attributes[2].Value.GetKvlistValue().Values[0].Value.GetArrayValue().Values
						if len(items) != 2 || items[0].GetIntValue() != 42 || string(items[1].GetBytesValue()) != string([]byte{0, 255}) {
							t.Errorf("lost nested attributes: %v", items)
						}
					}
					records++
				}
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	for restart := range 2 {
		addr := metricsAddress(t)
		// Newly enabled record/container caps must not prevent replay of accepted records.
		_, provider, err := SetupProvider(context.Background(), config.Config{Endpoint: server.URL, Protocol: "http",
			Delivery: config.Delivery{SpoolDir: dir, MetricsAddr: addr, MaxRecordBytes: 1, ContainerMaxBytes: 1}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if err := provider.ForceFlush(ctx); err != nil {
			t.Fatal(err)
		}
		wantRecovered := 32
		if restart == 1 {
			wantRecovered = 0
		}
		requireMetrics(t, addr, fmt.Sprint("otel_docker_recovered_records_total ", wantRecovered), "otel_docker_queued_records 0")
		if err := provider.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
	}
	mu.Lock()
	defer mu.Unlock()
	if records != 32 || len(seen) != 32 {
		t.Fatalf("delivered %d records (%d unique), want exactly 32", records, len(seen))
	}
}

func TestDurableShutdownAndStartupFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(400) }))
	defer server.Close()
	dir := t.TempDir()
	cfg := config.Config{Protocol: "http", Endpoint: server.URL, Delivery: config.Delivery{SpoolDir: dir}}
	_, provider, err := SetupProvider(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	provider.Logger("test").Emit(context.Background(), BuildRecord(time.Now(), "survive-shutdown", olog.SeverityInfo))
	// A second process/provider cannot concurrently own the same spool.
	if _, _, err := SetupProvider(context.Background(), cfg); err == nil {
		t.Fatal("opened an already locked spool")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := provider.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown during outage: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("shutdown did not honor deadline")
	}
	// Recovering with limits below even one saved record must fail, proving the
	// timed-out shutdown retained that record and released the database lock.
	cfg.Delivery.MaxSpoolBytes = 1
	if _, _, err := SetupProvider(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "existing spool exceeds") {
		t.Fatalf("lost shutdown backlog: %v", err)
	}
	corruptDir := t.TempDir()
	path := filepath.Join(corruptDir, "00000000000000000001"+walSuffix)
	if err := os.WriteFile(path, []byte("corrupt-spool"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg.Delivery = config.Delivery{SpoolDir: corruptDir}
	if _, _, err := SetupProvider(context.Background(), cfg); err == nil {
		t.Fatal("silently accepted a corrupt spool")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "corrupt-spool" {
		t.Fatalf("overwrote corrupt spool: %q %v", data, err)
	}
}

func TestDurableConcurrentDelivery(t *testing.T) {
	var mu sync.Mutex
	bodies := map[string]int{}
	next := make([]int, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		var req collectorlogs.ExportLogsServiceRequest
		if err := proto.Unmarshal(data, &req); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		mu.Lock()
		for _, rl := range req.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, rec := range sl.LogRecords {
					bodies[rec.Body.GetStringValue()]++
					var writer, sequence int
					if n, err := fmt.Sscanf(rec.Body.GetStringValue(), "writer-%d-record-%d", &writer, &sequence); err != nil || n != 2 || writer < 0 || writer >= len(next) {
						t.Errorf("unexpected record: %v", rec.Body)
					} else {
						if sequence != next[writer] {
							t.Errorf("writer %d: received sequence %d, want %d", writer, sequence, next[writer])
						}
						next[writer]++
					}
				}
			}
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	addr := metricsAddress(t)
	_, provider, err := SetupProvider(context.Background(), config.Config{Protocol: "http", Endpoint: server.URL,
		Delivery: config.Delivery{SpoolDir: t.TempDir(), MetricsAddr: addr}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	defer func() { _ = provider.Shutdown(ctx) }()
	var writers sync.WaitGroup
	for writer := range 8 {
		writers.Go(func() {
			for i := range 25 {
				provider.Logger("concurrent").Emit(ctx, BuildRecord(time.Now(), fmt.Sprintf("writer-%d-record-%d", writer, i), olog.SeverityInfo))
			}
		})
	}
	writers.Wait()
	if err := provider.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	requireMetrics(t, addr, "otel_docker_accepted_records_total 200", "otel_docker_exported_records_total 200", "otel_docker_queued_records 0", "otel_docker_spool_bytes 0", `otel_docker_dropped_records_total{reason="spool_full"} 0`)
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 200 {
		t.Fatalf("got %d unique bodies", len(bodies))
	}
	for writer := range 8 {
		for i := range 25 {
			if bodies[fmt.Sprintf("writer-%d-record-%d", writer, i)] != 1 {
				t.Fatalf("missing or duplicate record %d/%d", writer, i)
			}
		}
	}
}

func TestDurableConcurrentStorageFailure(t *testing.T) {
	dir := t.TempDir()
	_, p, err := SetupProvider(context.Background(), config.Config{Protocol: "http",
		Delivery: config.Delivery{SpoolDir: dir, MetricsAddr: metricsAddress(t)}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Shutdown(context.Background()) })
	if err := os.Mkdir(filepath.Join(dir, "00000000000000000001"+walSuffix+".prepare"), 0700); err != nil {
		t.Fatal(err)
	}
	var writers sync.WaitGroup
	for range 32 {
		writers.Go(func() {
			p.Logger("storage-failure").Emit(context.Background(), BuildRecord(time.Now(), "must-not-be-accepted", olog.SeverityInfo))
		})
	}
	writers.Wait()
	requireMetrics(t, p.delivery.options.MetricsAddr, "otel_docker_accepted_records_total 0", "otel_docker_queued_records 0",
		"otel_docker_storage_errors_total 32", `otel_docker_dropped_records_total{reason="storage"} 32`,
		`otel_docker_container_dropped_records_total{container_id="unknown",reason="storage"} 32`)
}

func TestDurableFailedAcknowledgementReplays(t *testing.T) {
	first := make(chan *Provider, 1)
	replay := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(replay) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case p := <-first:
			// Receipt has succeeded, but the subsequent checkpoint must fail.
			if err := p.delivery.wal.file.Close(); err != nil {
				t.Error(err)
			}
		default:
			select {
			case <-replay:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(server.Close)
	t.Cleanup(release)
	options := config.Delivery{SpoolDir: t.TempDir(), MetricsAddr: metricsAddress(t), RetryInterval: time.Hour}
	start := func() *Provider {
		_, p, err := SetupProvider(context.Background(), config.Config{Endpoint: server.URL, Protocol: "http", Delivery: options})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			release()
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_ = p.Shutdown(ctx)
		})
		return p
	}
	p := start()
	first <- p
	p.Logger("failed-ack").Emit(context.Background(), BuildRecord(time.Now(), "must-replay", olog.SeverityInfo))
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(scrape(t, options.MetricsAddr), "\notel_docker_storage_errors_total 1\n") {
		if time.Now().After(deadline) {
			t.Fatal("acknowledgement failure was not exercised")
		}
		time.Sleep(time.Millisecond)
	}
	requireMetrics(t, options.MetricsAddr, "otel_docker_accepted_records_total 1", "otel_docker_queued_records 1",
		"otel_docker_exported_records_total 0", `otel_docker_dropped_records_total{reason="storage"} 0`)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	if err := p.ForceFlush(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("flush succeeded without durable acknowledgement: %v", err)
	}
	cancel()
	ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
	_ = p.Shutdown(ctx)
	cancel()
	options.MetricsAddr = metricsAddress(t)
	recovered := start()
	reader, err := recovered.Subscribe("unknown", false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if len(reader.Snapshot) != 1 || string(reader.Snapshot[0].Line) != "must-replay" {
		t.Fatalf("lost record whose acknowledgement failed: %v", reader.Snapshot)
	}
	release()
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := recovered.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	requireMetrics(t, options.MetricsAddr, "otel_docker_recovered_records_total 1", "otel_docker_exported_records_total 1",
		"otel_docker_queued_records 0", "otel_docker_spool_bytes 0")
}

func TestReaderHandoffAndSlowConsumerIsolation(t *testing.T) {
	var healthy atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !healthy.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	addr := metricsAddress(t)
	_, p, err := SetupProvider(ctx, config.Config{Protocol: "http", Endpoint: server.URL,
		Delivery: config.Delivery{SpoolDir: t.TempDir(), MetricsAddr: addr, RetryInterval: time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Shutdown(ctx) }()
	emit := func(n int) {
		p.Logger("reader").Emit(ctx, BuildRecord(time.Now(), fmt.Sprint(n), olog.SeverityUndefined, attribute.String("docker.container.id", "reader")))
	}
	emit(0)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 1; i < 100; i++ {
			emit(i)
		}
	}()
	reader, err := p.Subscribe("reader", true)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	want := 0
	for _, record := range reader.Snapshot {
		if string(record.Line) != fmt.Sprint(want) {
			t.Fatal("snapshot out of order")
		}
		want++
	}
	for ; want < 100; want++ {
		record, _, err := reader.Next(ctx)
		if err != nil || string(record.Line) != fmt.Sprint(want) {
			t.Fatalf("handoff gap/duplicate at %d: %s %v", want, record.Line, err)
		}
	}
	<-done
	reader.Close()
	slow, err := p.Subscribe("reader", true)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	for i := 100; i < 229; i++ {
		emit(i)
	}
	if _, _, err := slow.Next(ctx); err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("slow-reader overflow must be explicit: %v", err)
	}
	healthy.Store(true)
	if err := p.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	requireMetrics(t, addr, "otel_docker_accepted_records_total 229", "otel_docker_exported_records_total 229", "otel_docker_queued_records 0")
}
