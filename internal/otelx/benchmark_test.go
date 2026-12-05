package otelx

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	olog "go.opentelemetry.io/otel/log"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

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
				options := config.Delivery{QueueSize: 2048}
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
