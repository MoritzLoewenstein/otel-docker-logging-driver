package integration

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	collectorlogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestEndToEnd_GRPC(t *testing.T) { runEndToEnd(t, "grpc") }
func TestEndToEnd_HTTP(t *testing.T) { runEndToEnd(t, "http") }

func runEndToEnd(t *testing.T, proto string) {
	if os.Getenv("DOCKER_INTEGRATION") != "1" {
		t.Skip("set DOCKER_INTEGRATION=1 to run")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	wd, _ := os.Getwd()
	stackDir := filepath.Clean(filepath.Join(wd))

	switch proto {
	case "grpc":
		_ = runCmd(ctx, "", true, "docker", "plugin", "disable", "-f", "moritzloewenstein/otel-docker-logging-driver:dev")
		mustRunCmd(ctx, t, "", true, "docker", "plugin", "set", "moritzloewenstein/otel-docker-logging-driver:dev",
			"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://localhost:4317",
			"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=grpc",
			"OTEL_EXPORTER_OTLP_LOGS_INSECURE=true",
		)
		mustRunCmd(ctx, t, "", true, "docker", "plugin", "enable", "moritzloewenstein/otel-docker-logging-driver:dev")
	case "http":
		_ = runCmd(ctx, "", true, "docker", "plugin", "disable", "-f", "moritzloewenstein/otel-docker-logging-driver:dev")
		mustRunCmd(ctx, t, "", true, "docker", "plugin", "set", "moritzloewenstein/otel-docker-logging-driver:dev",
			"OTEL_EXPORTER_OTLP_LOGS_ENDPOINT=http://localhost:4318",
			"OTEL_EXPORTER_OTLP_LOGS_PROTOCOL=http/protobuf",
		)
		mustRunCmd(ctx, t, "", true, "docker", "plugin", "enable", "moritzloewenstein/otel-docker-logging-driver:dev")
	default:
		t.Fatalf("unknown protocol: %s", proto)
	}

	// The test lives in test/integration; ensure we're there for compose
	// Remove old data file to avoid stale assertions
	dataFile := filepath.Join(stackDir, "data", "otel-logs.json")
	_ = os.Remove(dataFile)

	// Bring up collector + demo in background
	mustRunCmd(ctx, t, stackDir, false, "docker", "compose", "up", "-d")
	defer func() { _ = runCmd(context.Background(), stackDir, true, "docker", "compose", "down", "-v") }()

	// Wait for both streams with metadata on the same decoded OTLP record.
	deadline := time.Now().Add(45 * time.Second)
	foundOut, foundErr := false, false
	for {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for records in %s: stdout=%v stderr=%v", dataFile, foundOut, foundErr)
		}
		data, _ := os.ReadFile(dataFile)
		for _, line := range bytes.Split(data, []byte("\n")) {
			var batch collectorlogs.ExportLogsServiceRequest
			if err := protojson.Unmarshal(line, &batch); err != nil {
				continue // The collector may still be writing the last JSON line.
			}
			for _, resource := range batch.ResourceLogs {
				for _, scope := range resource.ScopeLogs {
					for _, record := range scope.LogRecords {
						attrs := map[string]string{}
						for _, attr := range record.Attributes {
							attrs[attr.Key] = attr.Value.GetStringValue()
						}
						if attrs["docker.label.test.label"] != "demo" || attrs["docker.container.id"] == "" || record.TimeUnixNano == 0 {
							continue
						}
						body := record.Body.GetStringValue()
						if strings.HasPrefix(body, "hello ") && attrs["docker.stream"] == "stdout" && int(record.SeverityNumber) == 0 {
							foundOut = true
						}
						if strings.HasPrefix(body, "error ") && attrs["docker.stream"] == "stderr" && int(record.SeverityNumber) == 0 {
							foundErr = true
						}
					}
				}
			}
		}
		if foundOut && foundErr {
			// Exercise native ReadLogs through Compose, not Docker's old cache.
			// Compose keeps watching container events after --until even with
			// json-file, so cancel this live viewer explicitly instead.
			readCtx, stop := context.WithTimeout(ctx, 2500*time.Millisecond)
			cmd := exec.CommandContext(readCtx, "docker", "compose", "logs", "--follow", "--tail=0", "--no-color", "--no-log-prefix", "demo")
			cmd.Dir = stackDir
			output, err := cmd.CombinedOutput()
			expired := readCtx.Err() == context.DeadlineExceeded
			stop()
			if !expired || err == nil || !bytes.Contains(output, []byte("hello ")) || !bytes.Contains(output, []byte("error ")) {
				t.Fatalf("Compose live stdout/stderr: %v\n%s", err, output)
			}
			idCmd := exec.CommandContext(ctx, "docker", "compose", "ps", "-q", "demo")
			idCmd.Dir = stackDir
			id, err := idCmd.Output()
			if err != nil {
				t.Fatal(err)
			}
			readCtx, stop = context.WithTimeout(ctx, 10*time.Second)
			cmd = exec.CommandContext(readCtx, "docker", "logs", "--follow", "--tail=0",
				"--until="+time.Now().Add(2500*time.Millisecond).UTC().Format(time.RFC3339Nano), strings.TrimSpace(string(id)))
			output, err = cmd.CombinedOutput()
			stop()
			if err != nil || !bytes.Contains(output, []byte("hello ")) || !bytes.Contains(output, []byte("error ")) {
				t.Fatalf("Docker live --until must complete: %v\n%s", err, output)
			}
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}
