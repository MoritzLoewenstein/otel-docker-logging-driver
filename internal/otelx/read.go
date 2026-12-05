package otelx

import (
	"context"
	"fmt"
	"io"

	logsdk "go.opentelemetry.io/otel/sdk/log"
)

// RecordReader provides an atomic queued snapshot/live handoff, not history.
// Snapshot records are read-only and remain valid after export acknowledgement.
// A slow live consumer is disconnected rather than blocking log shipping.
type RecordReader struct {
	Snapshot []logsdk.Record
	p        *deliveryProcessor
	id       string
	follow   bool
	records  []queuedRecord
	bytes    int64
	wake     chan struct{}
	closed   bool
	err      error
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
			r.Snapshot = append(r.Snapshot, item.record.Clone())
		}
	}
	d.readers[r] = struct{}{}
	return r, nil
}

func (r *RecordReader) Next(ctx context.Context) (logsdk.Record, error) {
	for {
		if err := ctx.Err(); err != nil {
			return logsdk.Record{}, err
		}
		r.p.mu.Lock()
		if len(r.records) > 0 {
			item := r.records[0]
			r.bytes -= item.bytes
			r.records[0] = queuedRecord{}
			r.records = r.records[1:]
			r.p.mu.Unlock()
			return item.record, nil
		}
		closed, err := r.closed || !r.follow, r.err
		r.p.mu.Unlock()
		if closed {
			if err != nil {
				return logsdk.Record{}, err
			}
			return logsdk.Record{}, io.EOF
		}
		select {
		case <-ctx.Done():
			return logsdk.Record{}, ctx.Err()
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

func (p *deliveryProcessor) publish(r *logsdk.Record, containerID string, size int64) {
	for reader := range p.readers {
		if !reader.follow || reader.id != containerID {
			continue
		}
		if size == 0 {
			data, err := encodeRecord(r)
			if err != nil {
				reader.close(fmt.Errorf("encode live record: %w", err))
				continue
			}
			size = int64(len(data))
		}
		if len(reader.records) >= 128 || size > (1<<20)-reader.bytes {
			reader.close(fmt.Errorf("live log reader exceeded 128 records or 1 MiB; reconnect"))
			continue
		}
		reader.records = append(reader.records, queuedRecord{record: r.Clone(), bytes: size})
		reader.bytes += size
		select {
		case reader.wake <- struct{}{}:
		default:
		}
	}
}
