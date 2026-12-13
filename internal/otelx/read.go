package otelx

import (
	"context"
	"fmt"
	"io"
	"slices"

	"github.com/docker/docker/api/types/plugins/logdriver"
	"go.opentelemetry.io/otel/attribute"
)

// RecordReader provides an atomic queued snapshot/live handoff, not history.
// Snapshot records are read-only and remain valid after export acknowledgement.
// A slow live consumer is disconnected rather than blocking log shipping.
type RecordReader struct {
	Snapshot []logdriver.LogEntry
	p        *deliveryProcessor
	id       string
	follow   bool
	records  []queuedRecord
	head     int
	bytes    int64
	wake     chan struct{}
	closed   bool
	err      error
}

// Docker frames already contain the stream, timestamp and partial metadata.
// Only SDK-originated records need the reverse attribute mapping.
func (item queuedRecord) dockerEntry() (logdriver.LogEntry, error) {
	if item.raw != nil {
		data := item.data[rawHeader:]
		if entry, ok := plainDockerEntry(data); ok {
			return entry, nil
		}
		var entry logdriver.LogEntry
		err := entry.Unmarshal(data)
		return entry, err
	}
	r := item.record
	entry := logdriver.LogEntry{TimeNano: r.Timestamp().UnixNano()}
	if body := r.Body(); body.Type() == attribute.BYTESLICE {
		entry.Line = body.AsByteSlice()
	} else {
		entry.Line = []byte(body.AsString())
	}
	r.WalkAttributes(func(a attribute.KeyValue) bool {
		switch a.Key {
		case "docker.stream":
			entry.Source = a.Value.AsString()
		case "docker.partial":
			entry.Partial = a.Value.AsBool()
		case "docker.partial.id", "docker.partial.ordinal", "docker.partial.last":
			if entry.PartialLogMetadata == nil {
				entry.PartialLogMetadata = &logdriver.PartialLogEntryMetadata{}
			}
			switch a.Key {
			case "docker.partial.id":
				entry.PartialLogMetadata.Id = a.Value.AsString()
			case "docker.partial.ordinal":
				entry.PartialLogMetadata.Ordinal = int32(a.Value.AsInt64())
			case "docker.partial.last":
				entry.PartialLogMetadata.Last = a.Value.AsBool()
			}
		}
		return true
	})
	return entry, nil
}

func (p *Provider) Subscribe(containerID string, follow bool) (*RecordReader, error) {
	d := p.delivery
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, fmt.Errorf("log provider is shutting down")
	}
	if len(d.readers) >= 16 {
		return nil, fmt.Errorf("too many log readers (maximum 16)")
	}
	r := &RecordReader{p: d, id: containerID, follow: follow, wake: make(chan struct{}, 1)}
	for _, item := range d.queue {
		if item.containerID == containerID {
			record, err := item.dockerEntry()
			if err != nil {
				return nil, err
			}
			r.Snapshot = append(r.Snapshot, record)
		}
	}
	d.readers[r] = struct{}{}
	return r, nil
}

// Next reports whether another record is ready so callers can flush before blocking.
func (r *RecordReader) Next(ctx context.Context) (logdriver.LogEntry, bool, error) {
	for {
		if err := ctx.Err(); err != nil {
			return logdriver.LogEntry{}, false, err
		}
		r.p.mu.Lock()
		if len(r.records) > 0 {
			item := r.records[r.head]
			r.bytes -= item.bytes
			r.records[r.head] = queuedRecord{}
			r.head++
			more := r.head < len(r.records)
			if !more {
				r.records = r.records[:0]
				r.head = 0
			}
			r.p.mu.Unlock()
			record, err := item.dockerEntry()
			return record, more, err
		}
		closed, err := r.closed || !r.follow, r.err
		r.p.mu.Unlock()
		if closed {
			if err != nil {
				return logdriver.LogEntry{}, false, err
			}
			return logdriver.LogEntry{}, false, io.EOF
		}
		select {
		case <-ctx.Done():
			return logdriver.LogEntry{}, false, ctx.Err()
		case <-r.wake:
		}
	}
}

func (r *RecordReader) Close() {
	r.p.mu.Lock()
	defer r.p.mu.Unlock()
	r.close(nil)
}

// All methods below are called with the processor lock held.
func (r *RecordReader) close(err error) {
	if r.closed {
		return
	}
	r.closed, r.err = true, err
	delete(r.p.readers, r)
	if err != nil {
		clear(r.records)
		r.records = nil
		r.bytes = 0
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (p *deliveryProcessor) publish(item queuedRecord) {
	for reader := range p.readers {
		if !reader.follow || reader.id != item.containerID {
			continue
		}
		if item.bytes == 0 {
			data, err := encodeRecord(item.record)
			if err != nil {
				reader.close(fmt.Errorf("encode live record: %w", err))
				continue
			}
			item.bytes = int64(len(data))
		}
		// Immutable Docker frames are shared with the queue. Allow a burst
		// larger than a single FIFO commit without cloning full SDK records.
		limit, budget := 128, int64(1<<20)
		if item.raw != nil {
			limit, budget = 32768, 16<<20
		}
		if len(reader.records)-reader.head >= limit || item.bytes > budget-reader.bytes {
			reader.close(fmt.Errorf("live log reader exceeded %d records or %d bytes; reconnect", limit, budget))
			continue
		}
		if item.record != nil {
			clone := item.record.Clone()
			item.record = &clone
		}
		if len(reader.records) == cap(reader.records) && reader.head > len(reader.records)/2 {
			reader.records = slices.Delete(reader.records, 0, reader.head)
			reader.head = 0
		}
		reader.records = append(reader.records, item)
		reader.bytes += item.bytes
		if len(reader.records) == 1 {
			select {
			case reader.wake <- struct{}{}:
			default:
			}
		}
	}
}
