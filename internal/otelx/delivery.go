package otelx

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	bolt "go.etcd.io/bbolt"
	logsdk "go.opentelemetry.io/otel/sdk/log"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

var recordsBucket = []byte("records-v1")

type queuedRecord struct {
	id     uint64
	record logsdk.Record
	bytes  int64
}

// deliveryProcessor owns both the queue and exporter. With a spool enabled,
// OnEmit deliberately waits for fsync; acknowledging a RAM-only enqueue would
// falsely promise durability. Capacity includes the in-flight export batch.
type deliveryProcessor struct {
	mu              sync.Mutex
	exporter        Exporter
	options         config.Delivery
	db              *bolt.DB
	queue           []queuedRecord
	bytes           int64
	next, completed uint64
	closed          bool
	progress        chan struct{}
	wake            chan struct{}
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	server          *http.Server

	accepted, recovered, exported, exportErrors, storageErrors prometheus.Counter
	dropped                                                    *prometheus.CounterVec
	queued, queuedBytes                                        prometheus.Gauge
}

func newDeliveryProcessor(exp Exporter, options config.Delivery) (*deliveryProcessor, error) {
	if options.SpoolDir == "" && (options.MaxSpoolBytes != 0 || options.RetryInterval != 0) {
		return nil, fmt.Errorf("spool byte limit and retry interval require OTEL_DOCKER_SPOOL_DIR")
	}
	if options.QueueSize == 0 {
		options.QueueSize = 2048
	}
	if options.MaxSpoolBytes == 0 {
		options.MaxSpoolBytes = 64 << 20
	}
	if options.RetryInterval == 0 {
		options.RetryInterval = time.Second
	}
	if options.QueueSize < 0 || options.MaxSpoolBytes < 0 || options.RetryInterval < 0 {
		return nil, fmt.Errorf("delivery limits and retry interval must be positive")
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &deliveryProcessor{exporter: exp, options: options, progress: make(chan struct{}),
		wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel, done: make(chan struct{})}
	registry := prometheus.NewRegistry()
	counter := func(name, help string) prometheus.Counter {
		c := prometheus.NewCounter(prometheus.CounterOpts{Namespace: "otel_docker", Name: name, Help: help})
		registry.MustRegister(c)
		return c
	}
	p.accepted = counter("accepted_records_total", "New records accepted by this process.")
	p.recovered = counter("recovered_records_total", "Records recovered from the spool at startup.")
	p.exported = counter("exported_records_total", "Records exported and removed from the queue; not unique receiver records.")
	p.exportErrors = counter("export_errors_total", "Failed export calls, after exporter-internal retries.")
	p.storageErrors = counter("storage_errors_total", "Failed spool writes or acknowledgements.")
	p.dropped = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "otel_docker", Name: "dropped_records_total", Help: "Locally discarded records by reason."}, []string{"reason"})
	p.queued = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: "otel_docker", Name: "queued_records", Help: "Queued records including in-flight exports."})
	p.queuedBytes = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: "otel_docker", Name: "spool_bytes", Help: "Logical encoded bytes queued on disk, not database file size."})
	registry.MustRegister(p.dropped, p.queued, p.queuedBytes)
	for _, reason := range []string{"queue_full", "spool_full", "storage", "export", "shutdown"} {
		p.dropped.WithLabelValues(reason)
	}
	cleanup := func(err error) (*deliveryProcessor, error) {
		cancel()
		if p.db != nil {
			_ = p.db.Close()
		}
		return nil, err
	}
	if options.SpoolDir != "" {
		if err := os.MkdirAll(options.SpoolDir, 0700); err != nil {
			return cleanup(err)
		}
		db, err := bolt.Open(filepath.Join(options.SpoolDir, "logs.db"), 0600, &bolt.Options{Timeout: time.Second})
		if err != nil {
			return cleanup(fmt.Errorf("open spool: %w", err))
		}
		p.db = db
		err = db.Update(func(tx *bolt.Tx) error {
			b, err := tx.CreateBucketIfNotExists(recordsBucket)
			if err != nil {
				return err
			}
			p.next = b.Sequence()
			return b.ForEach(func(k, v []byte) error {
				if len(k) != 8 || v == nil {
					return fmt.Errorf("invalid spool entry")
				}
				// Check before decoding to bound startup memory too. Never discard
				// records if an operator lowers limits below the existing backlog.
				if len(p.queue) >= options.QueueSize || int64(len(v)) > options.MaxSpoolBytes-p.bytes {
					return fmt.Errorf("existing spool exceeds configured limits; raise limits to replay it")
				}
				r, err := decodeRecord(v)
				if err != nil {
					return fmt.Errorf("decode spool: %w", err)
				}
				p.queue = append(p.queue, queuedRecord{binary.BigEndian.Uint64(k), r, int64(len(v))})
				p.bytes += int64(len(v))
				return nil
			})
		})
		if err != nil {
			return cleanup(err)
		}
		p.recovered.Add(float64(len(p.queue)))
	}
	p.queued.Set(float64(len(p.queue)))
	p.queuedBytes.Set(float64(p.bytes))
	if options.MetricsAddr != "" {
		listener, err := net.Listen("tcp", options.MetricsAddr)
		if err != nil {
			return cleanup(fmt.Errorf("metrics listener: %w", err))
		}
		mux := http.NewServeMux()
		mux.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
		p.server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() { _ = p.server.Serve(listener) }()
	}
	go p.run()
	return p, nil
}

func (*deliveryProcessor) Enabled(context.Context, logsdk.EnabledParameters) bool { return true }

func (p *deliveryProcessor) OnEmit(_ context.Context, r *logsdk.Record) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	if len(p.queue) >= p.options.QueueSize {
		p.dropped.WithLabelValues("queue_full").Inc()
		return nil
	}
	id := p.next + 1
	var size int64
	if p.db != nil {
		data, err := encodeRecord(r)
		if err == nil {
			size = int64(len(data))
			if size > p.options.MaxSpoolBytes-p.bytes {
				p.dropped.WithLabelValues("spool_full").Inc()
				return nil
			}
			err = p.db.Update(func(tx *bolt.Tx) error {
				b := tx.Bucket(recordsBucket)
				if err := b.SetSequence(id); err != nil {
					return err
				}
				return b.Put(binary.BigEndian.AppendUint64(nil, id), data)
			})
		}
		if err != nil {
			p.storageErrors.Inc()
			p.dropped.WithLabelValues("storage").Inc()
			return fmt.Errorf("persist log: %w", err)
		}
	}
	p.next = id
	p.queue = append(p.queue, queuedRecord{id, r.Clone(), size})
	p.bytes += size
	p.accepted.Inc()
	p.queued.Inc()
	p.queuedBytes.Set(float64(p.bytes))
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return nil
}

func (p *deliveryProcessor) run() {
	defer close(p.done)
	for {
		if p.ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		count := min(len(p.queue), 512)
		batch := make([]logsdk.Record, count)
		for i := range count {
			batch[i] = p.queue[i].record.Clone()
		}
		p.mu.Unlock()
		if count == 0 {
			select {
			case <-p.ctx.Done():
				return
			case <-p.wake:
				continue
			}
		}
		ctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
		err := p.exporter.Export(ctx, batch)
		cancel()
		if err != nil {
			p.exportErrors.Inc()
		}
		if p.ctx.Err() != nil {
			return
		}
		if err == nil || p.db == nil {
			p.mu.Lock()
			if p.db != nil {
				err = p.db.Update(func(tx *bolt.Tx) error {
					b := tx.Bucket(recordsBucket)
					for _, item := range p.queue[:count] {
						if err := b.Delete(binary.BigEndian.AppendUint64(nil, item.id)); err != nil {
							return err
						}
					}
					return nil
				})
				if err != nil {
					p.storageErrors.Inc()
				}
			}
			if err == nil || p.db == nil {
				if err != nil {
					p.dropped.WithLabelValues("export").Add(float64(count))
				} else {
					p.exported.Add(float64(count))
				}
				for _, item := range p.queue[:count] {
					p.bytes -= item.bytes
				}
				p.completed = p.queue[count-1].id
				clear(p.queue[:count])
				p.queue = p.queue[count:]
				p.queued.Set(float64(len(p.queue)))
				p.queuedBytes.Set(float64(p.bytes))
				close(p.progress)
				p.progress = make(chan struct{})
			}
			p.mu.Unlock()
		}
		if err != nil && p.db != nil {
			timer := time.NewTimer(p.options.RetryInterval)
			select {
			case <-p.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
		}
	}
}

func (p *deliveryProcessor) ForceFlush(ctx context.Context) error {
	p.mu.Lock()
	target := p.next
	for len(p.queue) > 0 && p.completed < target {
		progress := p.progress
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.done:
			return nil
		case <-progress:
		}
		p.mu.Lock()
	}
	p.mu.Unlock()
	return nil
}

func (p *deliveryProcessor) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.mu.Unlock()
	err := p.ForceFlush(ctx)
	p.cancel()
	<-p.done // Exporter.Export must honor its cancellation context.
	if p.db != nil {
		err = errors.Join(err, p.db.Close())
	} else {
		p.mu.Lock()
		p.dropped.WithLabelValues("shutdown").Add(float64(len(p.queue)))
		clear(p.queue)
		p.queue = nil
		p.queued.Set(0)
		p.mu.Unlock()
	}
	if p.server != nil {
		err = errors.Join(err, p.server.Close())
	}
	return errors.Join(err, p.exporter.Shutdown(ctx))
}
