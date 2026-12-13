package otelx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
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

// Exercise complete buffered FIFO reads, WAL sync, gRPC and durable ACKs.
func BenchmarkDockerDelivery(b *testing.B) {
	for _, size := range []int{256, 4096} {
		b.Run(fmt.Sprintf("body=%d", size), func(b *testing.B) {
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				b.Fatal(err)
			}
			server := grpc.NewServer()
			var received atomic.Int64
			collectorlogs.RegisterLogsServiceServer(server, batchGRPCReceiver{receive: func(r *collectorlogs.ExportLogsServiceRequest) {
				for _, res := range r.ResourceLogs {
					for _, scope := range res.ScopeLogs {
						received.Add(int64(len(scope.LogRecords)))
					}
				}
			}})
			go func() { _ = server.Serve(l) }()
			defer server.Stop()
			ctx := b.Context()
			_, p, err := SetupProvider(ctx, config.Config{Endpoint: "http://" + l.Addr().String(), Delivery: config.Delivery{SpoolDir: b.TempDir()}})
			if err != nil {
				b.Fatal(err)
			}
			defer func() { _ = p.Shutdown(ctx) }()
			s, err := p.NewDockerSource([]attribute.KeyValue{attribute.String("docker.container.id", strings.Repeat("a", 64)), attribute.String("docker.container.name", "bench"), attribute.String("docker.image.name", "image")})
			if err != nil {
				b.Fatal(err)
			}
			entry := logdriver.LogEntry{Source: "stdout", TimeNano: time.Now().UnixNano(), Line: bytes.Repeat([]byte("x"), size)}
			payload, err := entry.Marshal()
			if err != nil {
				b.Fatal(err)
			}
			frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(payload))), payload...)
			n := min(256, (256<<10)/len(frame))
			data := bytes.Repeat(frame, n)
			src := bytes.NewReader(data)
			in := bufio.NewReaderSize(src, len(data))
			b.SetBytes(int64(n * size))
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				src.Reset(data)
				in.Reset(src)
				if err := s.ReadAndPersist(in); err != nil {
					b.Fatal(err)
				}
			}
			if err := p.ForceFlush(ctx); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			if got, want := received.Load(), int64(n*b.N); got != want {
				b.Fatalf("received %d of %d", got, want)
			}
		})
	}
}

// Include encoding, queueing, HTTP export and acknowledgement. Flush every 512
// records so a fast producer cannot appear faster by overflowing the queue.
func BenchmarkDelivery(b *testing.B) {
	for _, durable := range []bool{false, true} {
		for _, size := range []int{256, 4096} {
			b.Run(fmt.Sprintf("durable=%t/body=%d", durable, size), func(b *testing.B) {
				var received atomic.Int64
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					data, _ := io.ReadAll(r.Body)
					var req collectorlogs.ExportLogsServiceRequest
					if err := proto.Unmarshal(data, &req); err != nil {
						b.Error(err)
						w.WriteHeader(400)
						return
					}
					for _, resource := range req.ResourceLogs {
						for _, scope := range resource.ScopeLogs {
							received.Add(int64(len(scope.LogRecords)))
						}
					}
					w.Header().Set("Content-Type", "application/x-protobuf")
				}))
				defer server.Close()
				var options config.Delivery
				if durable {
					options.SpoolDir = b.TempDir()
				} else {
					options.Mode = "memory"
				}
				_, provider, err := SetupProvider(context.Background(), config.Config{Protocol: "http", Endpoint: server.URL, Delivery: options})
				if err != nil {
					b.Fatal(err)
				}
				defer func() { _ = provider.Shutdown(context.Background()) }()
				logger := provider.Logger("benchmark")
				r := BuildRecord(time.Unix(123, 456), strings.Repeat("x", size), olog.SeverityUndefined,
					attribute.String("docker.container.id", strings.Repeat("a", 64)), attribute.String("docker.stream", "stdout"))
				ctx := context.Background()
				b.ReportAllocs()
				b.SetBytes(int64(size))
				b.ResetTimer()
				for i := range b.N {
					logger.Emit(ctx, r)
					if i%512 == 511 {
						if err := provider.ForceFlush(ctx); err != nil {
							b.Fatal(err)
						}
					}
				}
				if err := provider.ForceFlush(ctx); err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				if received.Load() != int64(b.N) {
					b.Fatalf("received %d of %d; benchmark must not drop records", received.Load(), b.N)
				}
			})
		}
	}
}
