package otelx

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/gob"
	"fmt"
	"io"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/docker/docker/api/types/plugins/logdriver"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	olog "go.opentelemetry.io/otel/log"
	logsdk "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	"google.golang.org/protobuf/encoding/protowire"
)

// Zero cannot begin a Gob stream (its first message has a nonzero length).
// 0 | source digest | observed Unix nanos | original Docker protobuf bytes.
const rawHeader = 1 + sha256.Size + 8
const maxDockerFrameBytes = 1_000_000

type dockerSnapshot struct {
	Attributes, Resource []diskAttribute
	Schema, Scope        string
}

type DockerSource struct {
	delivery       *deliveryProcessor
	id             [sha256.Size]byte
	metadata       []byte
	containerID    string
	attrs          []attribute.KeyValue
	exportOverhead int64
	mu             sync.Mutex
	logger         olog.Logger
	capture        recordCapture
	stdout         logsdk.Record // immutable templates with the source's SDK attributes
	stderr         logsdk.Record
	wire           *wireTemplates
	requests       []commitRequest // reused by the single FIFO consumer after commit
	pausedAt       <-chan struct{} // last exporter progress generation this FIFO waited on
	stalledAt      <-chan struct{} // quota wait timed out; drop on overflow until progress resumes
}

func (p *Provider) NewDockerSource(attrs []attribute.KeyValue) (*DockerSource, error) {
	if p.delivery.commits == nil {
		return nil, nil
	}
	var buf bytes.Buffer
	snapshot := dockerSnapshot{packAttributes(attrs), packAttributes(p.resource.Attributes()), p.resource.SchemaURL(), "otel-docker-logging-driver"}
	if err := gob.NewEncoder(&buf).Encode(snapshot); err != nil {
		return nil, err
	}
	s := newDockerSource(buf.Bytes(), attrs, p.resource, snapshot.Scope)
	s.delivery = p.delivery
	return s, nil
}

func newDockerSource(metadata []byte, attrs []attribute.KeyValue, res *resource.Resource, scope string) *DockerSource {
	s := &DockerSource{id: sha256.Sum256(metadata), metadata: metadata, attrs: attrs, containerID: attrs[0].Value.AsString()}
	if s.containerID == "" {
		s.containerID = "unknown"
	}
	// Raw frames omit attributes repeated on every OTLP record. Estimate
	// the common Docker string attributes once, outside the export hot path.
	s.exportOverhead = 32 // Stream and protobuf framing not in the raw frame.
	for _, attr := range attrs {
		if attr.Value.Type() == attribute.STRING {
			s.exportOverhead += int64(len(attr.Key) + len(attr.Value.AsString()) + 12)
		}
	}
	s.logger = logsdk.NewLoggerProvider(logsdk.WithProcessor(&s.capture), logsdk.WithResource(res)).Logger(scope)
	s.logger.Emit(context.Background(), DockerRecord(&logdriver.LogEntry{Source: "stdout"}, attrs))
	s.stdout = s.capture.record
	s.logger.Emit(context.Background(), DockerRecord(&logdriver.LogEntry{Source: "stderr"}, attrs))
	s.stderr = s.capture.record
	s.wire = newWireTemplates(s)
	return s
}

func loadDockerSource(metadata []byte, id [sha256.Size]byte) (*DockerSource, error) {
	var snapshot dockerSnapshot
	if sha256.Sum256(metadata) != id {
		return nil, fmt.Errorf("missing or invalid Docker source snapshot")
	}
	if err := gob.NewDecoder(bytes.NewReader(metadata)).Decode(&snapshot); err != nil {
		return nil, err
	}
	attrs, err := unpackAttributes(snapshot.Attributes)
	if err != nil {
		return nil, err
	}
	if len(attrs) < 3 {
		return nil, fmt.Errorf("invalid Docker source attributes")
	}
	res, err := unpackAttributes(snapshot.Resource)
	if err != nil {
		return nil, err
	}
	return newDockerSource(bytes.Clone(metadata), attrs, resource.NewWithAttributes(snapshot.Schema, res...), snapshot.Scope), nil
}

// ReadAndPersist waits for one frame and commits it together with any complete
// frames already in the FIFO reader's buffer. It never waits to fill a batch.
func (s *DockerSource) ReadAndPersist(in *bufio.Reader) error {
	s.waitForExport()
	data, err := s.readFrame(in)
	if err != nil {
		return err
	}
	s.requests = append(s.requests[:0], commitRequest{raw: s, data: data})
	for i := 1; i < 1024 && in.Buffered() >= 4; i++ {
		header, _ := in.Peek(4)
		if n := binary.BigEndian.Uint32(header); n > uint32(in.Buffered()-4) || n > maxDockerFrameBytes {
			break
		}
		data, err = s.readFrame(in)
		if err != nil {
			break // Commit the valid prefix before reporting the bad frame.
		}
		s.requests = append(s.requests, commitRequest{raw: s, data: data})
	}
	defer clear(s.requests)
	done := make(chan error, 1)
	pending := s.requests
	for {
		pending[0].done, pending[0].tail = done, pending[1:]
		if submitErr := s.delivery.submitCommit(&pending[0]); submitErr != nil {
			otel.Handle(submitErr)
		}
		n := 0
		for n < len(pending) && pending[n].retry == nil {
			if n > 0 && pending[n].err != nil {
				otel.Handle(pending[n].err)
			}
			n++
		}
		if n == len(pending) {
			return err
		}
		pending = pending[n:]
		progress := pending[0].retry
		for i := range pending {
			pending[i].retry = nil
		}
		select {
		case <-progress:
		case <-time.After(time.Second):
			s.stalledAt = progress
		case <-s.delivery.ctx.Done():
			return s.delivery.ctx.Err()
		}
	}
}

// Give a healthy exporter time to free capacity once a request's worth of data
// is pending or the spool is nearly full. Wait once per progress generation so
// an unavailable exporter does not prevent the normal quota/drop policy.
func (s *DockerSource) waitForExport() {
	p := s.delivery
	p.mu.Lock()
	var progress <-chan struct{}
	if p.otlpBytes >= int64(p.maxRequestBytes) || p.bytes >= p.options.MaxSpoolBytes-p.options.MaxSpoolBytes/8 {
		progress = p.progress
	}
	p.mu.Unlock()
	if progress == nil || progress == s.pausedAt {
		return
	}
	s.pausedAt = progress
	timer := time.NewTimer(50 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-progress:
	case <-timer.C:
	case <-p.ctx.Done():
	}
}

func (s *DockerSource) readFrame(in io.Reader) ([]byte, error) {
	var length [4]byte
	if _, err := io.ReadFull(in, length[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(length[:])
	if n > maxDockerFrameBytes {
		return nil, io.ErrShortBuffer
	}
	data := make([]byte, rawHeader+int(n))
	if _, err := io.ReadFull(in, data[rawHeader:]); err != nil {
		return nil, err
	}
	// Validate without copying the log body on the common path. All other
	// frames still go through Docker's decoder before admission.
	if _, ok := plainDockerEntry(data[rawHeader:]); !ok {
		var entry logdriver.LogEntry
		if err := entry.Unmarshal(data[rawHeader:]); err != nil {
			return nil, err
		}
	}
	copy(data[1:], s.id[:])
	binary.BigEndian.PutUint64(data[1+sha256.Size:], uint64(time.Now().UnixNano()))
	return data, nil
}

func (s *DockerSource) bytes() int64 { return int64(len(s.id) + len(s.metadata)) }

func (s *DockerSource) record(data []byte) (logsdk.Record, error) {
	observed := time.Unix(0, int64(binary.BigEndian.Uint64(data[1+sha256.Size:rawHeader])))
	if entry, ok := plainDockerEntry(data[rawHeader:]); ok {
		r := s.stdout
		if entry.Source == "stderr" {
			r = s.stderr
		}
		r.SetTimestamp(time.Unix(0, entry.TimeNano))
		r.SetObservedTimestamp(observed)
		if utf8.Valid(entry.Line) {
			r.SetBody(attribute.StringValue(string(entry.Line)))
		} else {
			r.SetBody(attribute.ByteSliceValue(entry.Line))
		}
		return r, nil
	}
	var entry logdriver.LogEntry
	if err := entry.Unmarshal(data[rawHeader:]); err != nil {
		return logsdk.Record{}, err
	}
	r := DockerRecord(&entry, s.attrs)
	r.SetObservedTimestamp(observed)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logger.Emit(context.Background(), r)
	return s.capture.record, nil
}

// Recognize Docker's ordinary generated field order without copying the body.
// Fall back to Docker's decoder for partial messages, unknown fields, or any
// other encoding, including malformed input with the same initial tags.
func plainDockerEntry(data []byte) (r logdriver.LogEntry, ok bool) {
	const sourceTag, timeTag, lineTag = byte(1<<3 | protowire.BytesType), byte(2<<3 | protowire.VarintType), byte(3<<3 | protowire.BytesType)
	if len(data) == 0 || data[0] != sourceTag {
		return r, false
	}
	stream, n := protowire.ConsumeBytes(data[1:])
	if n < 0 {
		return r, false
	}
	switch string(stream) {
	case "stdout":
		r.Source = "stdout"
	case "stderr":
		r.Source = "stderr"
	default:
		return r, false
	}
	data = data[1+n:]
	if len(data) > 0 && data[0] == timeTag {
		stamp, n := protowire.ConsumeVarint(data[1:])
		if n < 0 {
			return r, false
		}
		r.TimeNano = int64(stamp)
		data = data[1+n:]
	}
	if len(data) > 0 && data[0] == lineTag {
		line, n := protowire.ConsumeBytes(data[1:])
		if n < 0 {
			return r, false
		}
		r.Line = line
		data = data[1+n:]
	}
	return r, len(data) == 0
}

// Shared with the regular ingress path so attributes and binary bodies map identically.
func DockerRecord(entry *logdriver.LogEntry, attrs []attribute.KeyValue) olog.Record {
	r := BuildRecord(time.Unix(0, entry.TimeNano), string(entry.Line), olog.SeverityUndefined, attrs[:3]...)
	r.AddAttributes(attribute.String("docker.stream", entry.Source))
	if entry.Partial || entry.PartialLogMetadata != nil {
		r.AddAttributes(attribute.Bool("docker.partial", entry.Partial))
		if m := entry.PartialLogMetadata; m != nil {
			r.AddAttributes(attribute.String("docker.partial.id", m.Id), attribute.Int("docker.partial.ordinal", int(m.Ordinal)), attribute.Bool("docker.partial.last", m.Last))
		}
	}
	r.AddAttributes(attrs[3:]...)
	return r
}

func (q queuedRecord) exportRecord() (logsdk.Record, error) {
	if q.raw != nil {
		return q.raw.record(q.data)
	}
	return q.record.Clone(), nil
}
