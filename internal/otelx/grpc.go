package otelx

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlplog/otlploggrpc"
	logsdk "go.opentelemetry.io/otel/sdk/log"
	collector "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	common "go.opentelemetry.io/proto/otlp/common/v1"
	logs "go.opentelemetry.io/proto/otlp/logs/v1"
	resource "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	grpcgzip "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/mem"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

func init() {
	// gRPC shares its gzip writer pool process-wide. SetLevel is only safe at init.
	if err := grpcgzip.SetLevel(gzip.BestSpeed); err != nil {
		panic(err)
	}
}

// Share one connection with the SDK exporter, which handles non-Docker
// records, partial lines and resources outside the common string-only case.
type grpcExporter struct {
	Exporter
	conn    *grpc.ClientConn
	headers metadata.MD
}

func newGRPCExporter(ctx context.Context, cfg config.Config, u *url.URL, tc *tls.Config) (*grpcExporter, error) {
	creds := credentials.NewTLS(tc)
	if u.Scheme == "http" {
		creds = insecure.NewCredentials()
	}
	opts := []grpc.DialOption{grpc.WithTransportCredentials(creds)}
	if cfg.Compression == grpcgzip.Name {
		opts = append(opts, grpc.WithDefaultCallOptions(grpc.UseCompressor(grpcgzip.Name)))
	}
	conn, err := grpc.NewClient(u.Host, opts...)
	if err != nil {
		return nil, err
	}
	sdk, err := otlploggrpc.New(ctx, otlploggrpc.WithGRPCConn(conn), otlploggrpc.WithHeaders(cfg.Headers), otlploggrpc.WithMaxRequestSize(cfg.MaxRequestBytes))
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &grpcExporter{sdk, conn, metadata.New(cfg.Headers)}, nil
}

func (e *grpcExporter) Shutdown(ctx context.Context) error {
	return errors.Join(e.Exporter.Shutdown(ctx), e.conn.Close())
}

// This codec applies only to the pre-encoded Export call. The transport still
// handles TLS, framing and compression, and the response uses normal protobuf.
type encodedLogs struct{}

func (encodedLogs) Name() string { return "proto" }
func (encodedLogs) Marshal(v any) (mem.BufferSlice, error) {
	// gRPC may retain the request beyond Invoke (e.g. on cancellation).
	buf := v.(mem.Buffer)
	buf.Ref()
	return mem.BufferSlice{buf}, nil
}
func (encodedLogs) Unmarshal(b mem.BufferSlice, v any) error {
	return proto.Unmarshal(b.Materialize(), v.(*collector.ExportLogsServiceResponse))
}

func (e *grpcExporter) send(ctx context.Context, data mem.Buffer, limit int) error {
	if data.Len() > limit {
		return fmt.Errorf("request message too large: exceeded %d bytes", limit)
	}
	ctx = metadata.NewOutgoingContext(ctx, e.headers)
	var resp collector.ExportLogsServiceResponse
	if err := e.conn.Invoke(ctx, collector.LogsService_Export_FullMethodName, data, &resp, grpc.ForceCodecV2(encodedLogs{})); err != nil {
		return err
	}
	if ps := resp.PartialSuccess; ps != nil && (ps.RejectedLogRecords != 0 || ps.ErrorMessage != "") {
		return fmt.Errorf("OTLP partial success: %d rejected: %s", ps.RejectedLogRecords, ps.ErrorMessage)
	}
	return nil
}

type wireTemplates struct{ resource, scope, stdout, stderr []byte }

// Marshal the invariant parts once per container, after SDK attribute limits.
func newWireTemplates(s *DockerSource) *wireTemplates {
	valid := true
	attr := func(a attribute.KeyValue) *common.KeyValue {
		if a.Value.Type() != attribute.STRING {
			valid = false
			return nil
		}
		return &common.KeyValue{Key: string(a.Key), Value: &common.AnyValue{Value: &common.AnyValue_StringValue{StringValue: a.Value.AsString()}}}
	}
	marshal := func(m proto.Message) []byte {
		b, err := proto.Marshal(m)
		if err != nil {
			valid = false
		}
		return b
	}
	stream := func(r *logsdk.Record) []byte {
		msg := &logs.LogRecord{DroppedAttributesCount: uint32(r.DroppedAttributes())}
		r.WalkAttributes(func(a attribute.KeyValue) bool { msg.Attributes = append(msg.Attributes, attr(a)); return valid })
		return marshal(msg)
	}
	res := s.stdout.Resource()
	rl := &logs.ResourceLogs{SchemaUrl: res.SchemaURL()}
	if res.Len() > 0 {
		rl.Resource = &resource.Resource{}
		for _, a := range res.Attributes() {
			rl.Resource.Attributes = append(rl.Resource.Attributes, attr(a))
		}
	}
	scope := &logs.ScopeLogs{Scope: &common.InstrumentationScope{Name: s.stdout.InstrumentationScope().Name}}
	t := &wireTemplates{marshal(rl), marshal(scope), stream(&s.stdout), stream(&s.stderr)}
	if !valid {
		return nil
	}
	return t
}

// Build ScopeLogs.log_records directly from immutable Docker frames. Reserve
// space for the outer messages so their lengths need no second body copy.
func encodeDockerBatch(items []queuedRecord) mem.Buffer {
	first := items[0].raw
	if first == nil || first.wire == nil {
		return nil
	}
	t := first.wire
	head := len(t.resource) + len(t.scope) + 22 // two tags and two maximum-length varints
	size := head
	for _, q := range items {
		if q.raw != first && (q.raw == nil || q.raw.wire == nil || !bytes.Equal(q.raw.wire.resource, t.resource) || !bytes.Equal(q.raw.wire.scope, t.scope)) {
			return nil
		}
		size += int(q.estimatedOTLPBytes())
	}
	pool := mem.DefaultBufferPool()
	buf := pool.Get(size)
	b := (*buf)[:head]
	for _, q := range items {
		entry, ok := plainDockerEntry(q.data[rawHeader:])
		if !ok {
			pool.Put(buf)
			return nil
		}
		attrs := q.raw.wire.stdout
		if entry.Source == "stderr" {
			attrs = q.raw.wire.stderr
		}
		// LogRecord: fixed64 timestamps (1,11), body (5), cached attributes.
		bodyLen := 1 + protowire.SizeBytes(len(entry.Line))
		recordLen := 18 + 1 + protowire.SizeBytes(bodyLen) + len(attrs)
		b = protowire.AppendVarint(append(b, 0x12), uint64(recordLen))
		b = protowire.AppendFixed64(append(b, 0x09), uint64(max(0, entry.TimeNano)))
		b = protowire.AppendFixed64(append(b, 0x59), binary.BigEndian.Uint64(q.data[rawHeader-8:]))
		b = protowire.AppendVarint(append(b, 0x2a), uint64(bodyLen))
		tag := byte(0x0a) // AnyValue.string_value
		if !utf8.Valid(entry.Line) {
			tag = 0x3a // AnyValue.bytes_value
		}
		b = protowire.AppendBytes(append(b, tag), entry.Line)
		b = append(b, attrs...)
	}
	scopeSize := len(t.scope) + len(b) - head
	resSize := len(t.resource) + 1 + protowire.SizeBytes(scopeSize)
	start := len(b) - 1 - protowire.SizeBytes(resSize)
	h := protowire.AppendVarint(append(b[start:start], 0x0a), uint64(resSize)) // ExportLogsServiceRequest.resource_logs
	h = append(h, t.resource...)
	h = protowire.AppendVarint(append(h, 0x12), uint64(scopeSize)) // ResourceLogs.scope_logs
	copy(b[start+len(h):], t.scope)
	if len(b) > cap(*buf) {
		pool.Put(buf)
		return mem.SliceBuffer(b[start:])
	}
	*buf = b
	root := mem.NewBuffer(buf, pool)
	defer root.Free()
	return root.Slice(start, len(b))
}
