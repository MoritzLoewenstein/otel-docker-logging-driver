package otelx

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	olog "go.opentelemetry.io/otel/log"
	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

func TestBuildRecord(t *testing.T) {
	ts := time.Unix(123, 456)
	rec := BuildRecord(ts, "hello", olog.SeverityInfo, attribute.String("a", "b"))

	if got := rec.Body().AsString(); got != "hello" {
		t.Fatalf("body=%q", got)
	}
	if got := rec.Severity(); got != olog.SeverityInfo {
		t.Fatalf("severity=%v", got)
	}
	if got := rec.Timestamp(); !got.Equal(ts) {
		t.Fatalf("timestamp=%v want %v", got, ts)
	}
	attrs := map[string]string{}
	rec.WalkAttributes(func(kv attribute.KeyValue) bool {
		if v := kv.Value.AsString(); v != "" {
			attrs[string(kv.Key)] = v
		}
		return true
	})
	if attrs["a"] != "b" {
		t.Fatalf("attrs=%v", attrs)
	}
}

func TestSetupProviderHTTPDelivery(t *testing.T) {
	for _, path := range []string{"", "/custom/logs"} {
		t.Run("path="+path, func(t *testing.T) {
			requests := make(chan *collectorlogs.ExportLogsServiceRequest, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				wantPath := path
				if wantPath == "" {
					wantPath = "/v1/logs"
				}
				if r.Method != http.MethodPost || r.URL.Path != wantPath || r.Header.Get("X-Test-Token") != "test-value" {
					t.Errorf("unexpected request: %s %s, token=%q", r.Method, r.URL.Path, r.Header.Get("X-Test-Token"))
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var req collectorlogs.ExportLogsServiceRequest
				if err := proto.Unmarshal(body, &req); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				requests <- &req
				w.Header().Set("Content-Type", "application/x-protobuf")
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, provider, err := SetupProvider(ctx, config.Config{
				Protocol: "http",
				Endpoint: server.URL + path,
				Headers:  map[string]string{"X-Test-Token": "test-value"},
				Delivery: config.Delivery{Mode: "memory"},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = provider.Shutdown(ctx) }()
			ts := time.Unix(123, 456)
			provider.Logger("delivery-test").Emit(ctx, BuildRecord(ts, "wire-body", olog.SeverityError, attribute.String("test.label", "demo")))
			if err := provider.ForceFlush(ctx); err != nil {
				t.Fatal(err)
			}
			select {
			case req := <-requests:
				if len(req.ResourceLogs) != 1 || len(req.ResourceLogs[0].ScopeLogs) != 1 || len(req.ResourceLogs[0].ScopeLogs[0].LogRecords) != 1 {
					t.Fatalf("unexpected batch: %v", req)
				}
				rec := req.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
				if rec.Body.GetStringValue() != "wire-body" || rec.TimeUnixNano != uint64(ts.UnixNano()) || int(rec.SeverityNumber) != 17 {
					t.Fatalf("unexpected wire record: %v", rec)
				}
				if len(rec.Attributes) != 1 || rec.Attributes[0].Key != "test.label" || rec.Attributes[0].Value.GetStringValue() != "demo" {
					t.Fatalf("unexpected attributes: %v", rec.Attributes)
				}
			case <-ctx.Done():
				t.Fatal("no OTLP request received")
			}
		})
	}
}
