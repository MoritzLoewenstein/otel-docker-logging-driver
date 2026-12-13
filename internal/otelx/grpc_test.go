package otelx

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/docker/docker/api/types/plugins/logdriver"
	"go.opentelemetry.io/otel/attribute"
	logsdk "go.opentelemetry.io/otel/sdk/log"
	collector "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

func TestDockerGRPCMatchesSDK(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	requests := make(chan *collector.ExportLogsServiceRequest, 2)
	collector.RegisterLogsServiceServer(server, batchGRPCReceiver{receive: func(req *collector.ExportLogsServiceRequest) { requests <- req }})
	go func() { _ = server.Serve(l) }()
	t.Cleanup(server.Stop)
	p := startBatchProvider(t, "http://"+l.Addr().String(), "grpc", "gzip", config.Delivery{SpoolDir: t.TempDir()}, 0)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var items []queuedRecord
	var records []logsdk.Record
	for i, body := range [][]byte{nil, {0xff, 0, 1}, bytes.Repeat([]byte("a"), 127), bytes.Repeat([]byte("b"), 128), bytes.Repeat([]byte("c"), 16384)} {
		stream := []string{"stdout", "stderr"}[i%2]
		s, err := p.NewDockerSource([]attribute.KeyValue{attribute.String("docker.container.id", stream), attribute.String("docker.container.name", "container"), attribute.String("docker.image.name", "image"), attribute.String("docker.label.test", "ä")})
		if err != nil {
			t.Fatal(err)
		}
		entry := logdriver.LogEntry{Source: stream, Line: body, TimeNano: int64(i) - 1}
		payload, err := entry.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(payload))), payload...)
		data, err := s.readFrame(bytes.NewReader(frame))
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, queuedRecord{raw: s, data: data, bytes: int64(len(data))})
		r, err := s.record(data)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, r)
	}
	if err := p.delivery.exporter.Export(ctx, records); err != nil {
		t.Fatal(err)
	}
	want := <-requests
	data := encodeDockerBatch(items)
	if data == nil {
		t.Fatal("ordinary Docker frames bypassed fast path")
	}
	defer data.Free()
	exp := p.delivery.exporter.(*grpcExporter)
	if err := exp.send(ctx, data, data.Len()-1); err == nil || !exportSizeError(err, data.Len()-1) {
		t.Fatalf("expected size rejection before compression: %v", err)
	}
	if err := exp.send(ctx, data, data.Len()); err != nil {
		t.Fatal(err)
	}
	if got := <-requests; !proto.Equal(got, want) {
		t.Fatal("Docker wire encoding differs from the SDK export")
	}
	items[1].data = append(items[1].data, 0x20, 1) // partial line
	if encodeDockerBatch(items) != nil {
		t.Fatal("partial records require SDK mapping")
	}
}

func TestLiveReaderDrainsDockerBurstAfterAck(t *testing.T) {
	server := batchHTTPReceiver(t, func(int, []string) int { return 200 })
	p := startBatchProvider(t, server.URL, "http", "none", config.Delivery{SpoolDir: t.TempDir()}, 0)
	s, err := p.NewDockerSource([]attribute.KeyValue{attribute.String("docker.container.id", "burst"), attribute.String("docker.container.name", "name"), attribute.String("docker.image.name", "image")})
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Subscribe("burst", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var input []byte
	const total = 2049
	for i := range total {
		entry := logdriver.LogEntry{Source: "stderr", TimeNano: int64(i + 1), Line: []byte{byte(i)}}
		data, err := entry.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		input = binary.BigEndian.AppendUint32(input, uint32(len(data)))
		input = append(input, data...)
	}
	in := bufio.NewReaderSize(bytes.NewReader(input), len(input))
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	check := func(i int) {
		t.Helper()
		entry, more, err := r.Next(ctx)
		if err != nil || more != (i < total-1) || entry.TimeNano != int64(i+1) || !bytes.Equal(entry.Line, []byte{byte(i)}) {
			t.Fatalf("record %d: %+v, more=%t, error=%v", i, entry, more, err)
		}
	}
	// Leave a pending suffix when the next burst reuses the reader's storage.
	if err := s.ReadAndPersist(in); err != nil {
		t.Fatal(err)
	}
	for i := range 768 {
		check(i)
	}
	for {
		if err := s.ReadAndPersist(in); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if err := p.ForceFlush(ctx); err != nil {
		t.Fatal(err)
	}
	r.Close()
	for i := 768; i < total; i++ {
		check(i)
	}
}
