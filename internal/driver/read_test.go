package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/docker/docker/api/types/plugins/logdriver"
	"github.com/docker/docker/daemon/logger"
	protoio "github.com/gogo/protobuf/io"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/otelx"
)

func TestQueueAndLiveReadLogs(t *testing.T) {
	var available atomic.Bool
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	defer receiver.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cfg := config.Config{Delivery: config.Delivery{SpoolDir: t.TempDir()}}
	_, p, err := otelx.SetupProvider(ctx, config.Config{Protocol: "http", Endpoint: receiver.URL,
		Delivery: config.Delivery{SpoolDir: cfg.Delivery.SpoolDir, RetryInterval: time.Millisecond}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Shutdown(ctx) }()
	d, err := New(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Shutdown(ctx) }()
	path := filepath.Join(t.TempDir(), "logs.fifo")
	if err := syscall.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	writer, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Close() }()
	info := logger.Info{ContainerID: "read-container", ContainerName: "/test", ContainerImageName: "test:image"}
	if err := d.StartLogging(path, info); err != nil {
		t.Fatal(err)
	}
	var starts sync.WaitGroup
	for range 8 {
		starts.Go(func() {
			if err := d.StartLogging(path, info); err != nil {
				t.Errorf("duplicate attachment must be idempotent: %v", err)
			}
		})
	}
	starts.Wait()
	encoder := protoio.NewUint32DelimitedWriter(writer, binary.BigEndian)
	emit := func(body []byte, ts int64) {
		t.Helper()
		if err := encoder.WriteMsg(&logdriver.LogEntry{Source: "stderr", TimeNano: ts, Line: body}); err != nil {
			t.Fatal(err)
		}
	}
	emit([]byte("first"), 100)
	emit([]byte("second"), 200)
	emit([]byte{0xff, 0}, 300)
	for {
		r, err := p.Subscribe(info.ContainerID, false)
		if err != nil {
			t.Fatal(err)
		}
		n := len(r.Snapshot)
		r.Close()
		if n == 3 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("FIFO records not queued")
		case <-time.After(time.Millisecond):
		}
	}
	// Docker keeps this writer open across plugin restarts, without another
	// StartLogging RPC. The new instance must restore the active attachment.
	if err := d.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	d, err = New(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(d.readLogs))
	defer server.Close()
	read := func(cfg logger.ReadConfig) io.ReadCloser {
		t.Helper()
		data, _ := json.Marshal(ReadLogsRequest{Info: info, Config: cfg})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, bytes.NewReader(data))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("read status=%s", resp.Status)
		}
		return resp.Body
	}
	tail := read(logger.ReadConfig{Tail: 1, Since: time.Unix(0, 100), Until: time.Unix(0, 250)})
	var entry logdriver.LogEntry
	decoder := protoio.NewUint32DelimitedReader(tail, binary.BigEndian, 1e6)
	if err := decoder.ReadMsg(&entry); err != nil || string(entry.Line) != "second\n" || entry.TimeNano != 200 || entry.Source != "stderr" {
		t.Fatalf("filtered tail=%v err=%v", entry, err)
	}
	if err := decoder.ReadMsg(&entry); err != io.EOF {
		t.Fatalf("expected tail EOF, got %v", err)
	}
	_ = tail.Close()
	follow := read(logger.ReadConfig{Tail: -1, Follow: true})
	defer func() { _ = follow.Close() }()
	decoder = protoio.NewUint32DelimitedReader(follow, binary.BigEndian, 1e6)
	for _, want := range [][]byte{[]byte("first\n"), []byte("second\n"), []byte("\ufffd\x00\n")} {
		if err := decoder.ReadMsg(&entry); err != nil || !bytes.Equal(entry.Line, want) {
			t.Fatalf("snapshot body=%q want=%q err=%v", entry.Line, want, err)
		}
	}
	available.Store(true)
	if err := p.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	empty := read(logger.ReadConfig{Tail: -1})
	if data, err := io.ReadAll(empty); err != nil || len(data) != 0 {
		t.Fatalf("acknowledged records must not remain as history: %x %v", data, err)
	}
	_ = empty.Close()
	large := bytes.Repeat([]byte("x"), 64<<10)
	emit(large, 350)
	emit([]byte("live\xff\x80\x00雪"), 400)
	if err := decoder.ReadMsg(&entry); err != nil || !bytes.Equal(entry.Line, append(large, '\n')) {
		t.Fatalf("oversized live frame: length=%d err=%v", len(entry.Line), err)
	}
	if err := decoder.ReadMsg(&entry); err != nil || string(entry.Line) != "live\ufffd\ufffd\x00雪\n" {
		t.Fatalf("live=%v err=%v", entry, err)
	}
	// Docker still holds its writer open until StopLogging returns.
	if err := d.StopLogging(path); err != nil {
		t.Fatal(err)
	}
	// An explicitly stopped FIFO must not be reattached on the next restart.
	// Its writer is deliberately still open, as it is during Docker's RPC.
	if err := d.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	d, err = New(cfg, p)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.StartLogging(path, logger.Info{ContainerID: "replacement"}); err != nil {
		t.Fatalf("stopped FIFO registration survived: %v", err)
	}
	if err := decoder.ReadMsg(&entry); err != io.EOF {
		t.Fatalf("follow must end when logging stops: %v", err)
	}
	if err := d.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.StartLogging(path, info); err == nil {
		t.Fatal("accepted input after shutdown")
	}
}
