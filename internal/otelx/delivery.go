package otelx

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	logsdk "go.opentelemetry.io/otel/sdk/log"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
)

// Skip the coalescing delay at this backlog; it does not limit the request size.
const exportWakeBytes = 640 << 10

type queuedRecord struct {
	id          uint64
	record      *logsdk.Record // raw Docker frames don't carry an SDK Record
	bytes       int64
	containerID string
	raw         *DockerSource
	data        []byte
}

func (item *queuedRecord) estimatedOTLPBytes() int64 {
	if item.raw != nil {
		return item.bytes + item.raw.exportOverhead
	}
	return item.bytes
}

// deliveryProcessor owns both the queue and exporter. With a spool enabled,
// OnEmit deliberately waits for fsync; acknowledging a RAM-only enqueue would
// falsely promise durability. Capacity includes the in-flight export batch.
type deliveryProcessor struct {
	mu              sync.Mutex
	admitMu         sync.RWMutex // flush/shutdown wait for synchronous admissions
	commits         chan *commitRequest
	writerDone      chan struct{}
	exporter        Exporter
	options         config.Delivery
	maxRequestBytes int
	wal             *spoolWAL
	sourceRefs      map[[sha256.Size]byte]int // durable references, mutated only by the commit writer
	queue           []queuedRecord
	bytes           int64
	otlpBytes       int64 // Estimated OTLP size of the pending queue, including in-flight exports.
	containerBytes  map[string]int64
	readers         map[*RecordReader]struct{}
	next, completed uint64
	closed          bool
	progress        chan struct{}
	wake            chan struct{}
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	server          *http.Server

	accepted, recovered, exported, exportErrors, storageErrors prometheus.Counter
	dropped, containerDropped                                  *prometheus.CounterVec
	queued, queuedBytes                                        prometheus.Gauge
}

func newDeliveryProcessor(exp Exporter, options config.Delivery, maxRequestBytes int) (*deliveryProcessor, error) {
	// SetupProvider passes normalized delivery settings from config.
	ctx, cancel := context.WithCancel(context.Background())
	p := &deliveryProcessor{exporter: exp, options: options, maxRequestBytes: maxRequestBytes, progress: make(chan struct{}),
		wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel, done: make(chan struct{}), containerBytes: make(map[string]int64), readers: make(map[*RecordReader]struct{})}
	p.sourceRefs = make(map[[sha256.Size]byte]int)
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
	p.containerDropped = prometheus.NewCounterVec(prometheus.CounterOpts{Namespace: "otel_docker", Name: "container_dropped_records_total", Help: "Locally discarded records by Docker container ID and reason."}, []string{"container_id", "reason"})
	p.queued = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: "otel_docker", Name: "queued_records", Help: "Queued records including in-flight exports."})
	p.queuedBytes = prometheus.NewGauge(prometheus.GaugeOpts{Namespace: "otel_docker", Name: "spool_bytes", Help: "Logical encoded bytes queued on disk, not database file size."})
	registry.MustRegister(p.dropped, p.containerDropped, p.queued, p.queuedBytes)
	for _, reason := range []string{"queue_full", "spool_full", "oversized", "container_full", "storage", "export", "shutdown"} {
		p.dropped.WithLabelValues(reason)
	}
	cleanup := func(err error) (*deliveryProcessor, error) {
		cancel()
		if p.wal != nil {
			_ = p.wal.close()
		}
		return nil, err
	}
	if options.SpoolDir != "" {
		if err := os.MkdirAll(options.SpoolDir, 0700); err != nil {
			return cleanup(err)
		}
		w, err := openWAL(options.SpoolDir, p.replay)
		if err != nil {
			return cleanup(err)
		}
		p.wal, p.next, p.completed = w, w.next, w.ack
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
	if p.wal != nil {
		// This buffers writer submissions for group commit. Producers wait if
		// it fills; the delivery queue itself is bounded only by bytes.
		p.commits = make(chan *commitRequest, commitBatchLimit)
		p.writerDone = make(chan struct{})
		go p.commitLoop()
	}
	go p.run()
	return p, nil
}

func (p *deliveryProcessor) replay(id uint64, data []byte, source *DockerSource) error {
	item := queuedRecord{id: id, bytes: int64(len(data))}
	charge := item.bytes
	if source != nil && p.sourceRefs[source.id] == 0 {
		charge += source.bytes()
	}
	if charge > p.options.MaxSpoolBytes-p.bytes {
		return fmt.Errorf("existing spool exceeds configured limits; raise limits to replay it")
	}
	if source != nil {
		item.raw, item.data, item.containerID = source, bytes.Clone(data), source.containerID
		p.sourceRefs[source.id]++
	} else {
		r, err := decodeRecord(data)
		if err != nil {
			return fmt.Errorf("decode spool: %w", err)
		}
		item.record, item.containerID = &r, recordContainerID(&r)
	}
	p.queue = append(p.queue, item)
	p.bytes += charge
	p.otlpBytes += item.estimatedOTLPBytes()
	if p.options.ContainerMaxBytes > 0 {
		p.containerBytes[item.containerID] += charge
	}
	return nil
}

func (*deliveryProcessor) Enabled(context.Context, logsdk.EnabledParameters) bool { return true }

func recordContainerID(r *logsdk.Record) string {
	id := "unknown"
	r.WalkAttributes(func(a attribute.KeyValue) bool {
		if a.Key == "docker.container.id" && a.Value.Type() == attribute.STRING && a.Value.AsString() != "" {
			id = a.Value.AsString()
			return false
		}
		return true
	})
	return id
}

func (p *deliveryProcessor) recordDrop(reason, containerID string) {
	p.dropped.WithLabelValues(reason).Inc()
	p.containerDropped.WithLabelValues(containerID, reason).Inc()
}

func (p *deliveryProcessor) submitCommit(req *commitRequest) error {
	p.admitMu.RLock()
	defer p.admitMu.RUnlock()
	p.mu.Lock()
	closed := p.closed
	p.mu.Unlock()
	if closed {
		return nil
	}
	p.commits <- req
	return <-req.done
}

func (p *deliveryProcessor) OnEmit(_ context.Context, r *logsdk.Record) error {
	if p.commits != nil {
		return p.submitCommit(&commitRequest{record: r, done: make(chan error, 1)})
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	containerID := recordContainerID(r)
	var size int64
	defer func() { p.publish(queuedRecord{record: r, containerID: containerID, bytes: size}) }()
	data, err := encodeRecord(r)
	if err != nil {
		p.storageErrors.Inc()
		p.recordDrop("storage", containerID)
		return fmt.Errorf("encode queued log: %w", err)
	}
	size = int64(len(data))
	if size > p.options.MaxRecordBytes {
		p.recordDrop("oversized", containerID)
		return nil
	}
	if size > p.options.ContainerMaxBytes-p.containerBytes[containerID] {
		p.recordDrop("container_full", containerID)
		return nil
	}
	if size > p.options.MaxQueueBytes-p.bytes {
		p.recordDrop("queue_full", containerID)
		return nil
	}
	p.next++
	clone := r.Clone()
	p.queue = append(p.queue, queuedRecord{id: p.next, record: &clone, bytes: size, containerID: containerID})
	p.bytes += size
	p.otlpBytes += size
	p.containerBytes[containerID] += size
	p.accepted.Inc()
	p.queued.Inc()
	if len(p.queue) == 1 || p.bytes-size < exportWakeBytes && p.bytes >= exportWakeBytes {
		select {
		case p.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

func (p *deliveryProcessor) export(ctx context.Context, items []queuedRecord, buf *[]logsdk.Record) error {
	if exp, ok := p.exporter.(*grpcExporter); ok {
		if data := encodeDockerBatch(items); data != nil {
			defer data.Free()
			return exp.send(ctx, data, p.maxRequestBytes)
		}
	}
	batch := slices.Grow((*buf)[:0], len(items))[:len(items)]
	*buf = batch
	defer clear(batch)
	for i, item := range items {
		r, err := item.exportRecord()
		if err != nil {
			return err
		}
		batch[i] = r
	}
	return p.exporter.Export(ctx, batch)
}

func (p *deliveryProcessor) run() {
	defer close(p.done)
	var itemsBuf []queuedRecord
	var batchBuf []logsdk.Record
	// Pending split lengths, in reverse FIFO order. Keep the head until
	// it is durably ACKed (or dropped under the memory-only policy).
	var splits []int
	for {
		if p.ctx.Err() != nil {
			return
		}
		p.mu.Lock()
		count := len(p.queue)
		ready := p.bytes >= exportWakeBytes || len(splits) > 0
		if count > 0 {
			select {
			case <-p.wake:
			default:
			}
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
		if !ready {
			// Coalesce small arrivals instead of issuing an export and a durable
			// acknowledgement transaction per record. Admission has already
			// synced; this adds up to 5 ms before starting an export.
			timer := time.NewTimer(5 * time.Millisecond)
			select {
			case <-p.ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			case <-p.wake: // Enough backlog to export before the window expires.
				timer.Stop()
			}
		}
		p.mu.Lock()
		if n := len(splits); n != 0 {
			count = splits[n-1]
		} else {
			// Estimate the prefix cheaply; only the exporter knows its
			// exact serialized size.
			var size int64
			for count = 0; count < len(p.queue); count++ {
				size += p.queue[count].estimatedOTLPBytes()
				if count > 0 && size > int64(p.maxRequestBytes) {
					break
				}
			}
		}
		items := append(itemsBuf[:0], p.queue[:count]...)
		p.mu.Unlock()
		ctx, cancel := context.WithTimeout(p.ctx, 30*time.Second)
		var err error
		for {
			err = p.export(ctx, items[:count], &batchBuf)
			if err == nil || count == 1 || ctx.Err() != nil || !exportSizeError(err, p.maxRequestBytes) {
				break
			}
			p.exportErrors.Inc()
			if n := len(splits); n > 0 {
				splits = splits[:n-1]
			}
			// Do not send the second half until the first half goes
			// through the normal completion path below.
			left := count / 2
			splits = append(splits, count-left, left)
			count = left
		}
		cancel()
		clear(items)
		itemsBuf = items
		if err != nil {
			p.exportErrors.Inc()
			if p.ctx.Err() == nil {
				otel.Handle(fmt.Errorf("export %d Docker log records: %w", count, err))
			}
		}
		if p.ctx.Err() != nil {
			return
		}
		if err == nil && p.commits != nil {
			// Join waiting admissions without delaying an idle or backpressured FIFO.
			req := &commitRequest{ackCount: count, done: make(chan error, 1)}
			p.commits <- req
			err = <-req.done
			if err != nil {
				p.storageErrors.Inc()
				otel.Handle(fmt.Errorf("acknowledge Docker log records: %w", err))
			}
		}
		if err == nil || p.commits == nil {
			p.mu.Lock()
			if err == nil {
				p.exported.Add(float64(count))
			}
			for _, item := range p.queue[:count] {
				if err != nil {
					p.recordDrop("export", item.containerID)
				}
				p.bytes -= item.bytes
				p.otlpBytes -= item.estimatedOTLPBytes()
				if p.options.ContainerMaxBytes > 0 {
					p.containerBytes[item.containerID] -= item.bytes
					if p.containerBytes[item.containerID] == 0 {
						delete(p.containerBytes, item.containerID)
					}
				}
			}
			p.completed = p.queue[count-1].id
			// Reuse queue capacity when the exported prefix dominates. Avoid
			// moving a large backlog repeatedly on small split requests.
			if count >= len(p.queue)-count {
				p.queue = slices.Delete(p.queue, 0, count)
			} else {
				clear(p.queue[:count])
				p.queue = p.queue[count:]
			}
			if n := len(splits); n > 0 {
				splits = splits[:n-1]
			}
			p.queued.Set(float64(len(p.queue)))
			if p.commits != nil {
				p.queuedBytes.Set(float64(p.bytes))
			}
			close(p.progress)
			p.progress = make(chan struct{})
			p.mu.Unlock()
		}
		if err != nil && p.commits != nil {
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
	// Capture the frontier only after earlier admissions have finished their
	// commits. The state mutex alone no longer covers the storage operation.
	p.admitMu.Lock()
	p.mu.Lock()
	target := p.next
	p.admitMu.Unlock()
	for len(p.queue) > 0 && p.completed < target {
		progress := p.progress
		p.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-p.done:
			return fmt.Errorf("log delivery stopped before flush completed")
		case <-progress:
		}
		p.mu.Lock()
	}
	p.mu.Unlock()
	return nil
}

func (p *deliveryProcessor) Shutdown(ctx context.Context) error {
	p.admitMu.Lock()
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		p.admitMu.Unlock()
		return nil
	}
	p.closed = true
	for reader := range p.readers {
		reader.close(nil)
	}
	p.mu.Unlock()
	p.admitMu.Unlock()
	err := p.ForceFlush(ctx)
	p.cancel()
	<-p.done // Exporter.Export must honor its cancellation context.
	if p.commits != nil {
		close(p.commits)
		<-p.writerDone
		err = errors.Join(err, p.wal.close())
	} else {
		p.mu.Lock()
		for _, item := range p.queue {
			p.recordDrop("shutdown", item.containerID)
		}
		clear(p.queue)
		p.queue = nil
		clear(p.containerBytes)
		p.bytes = 0
		p.otlpBytes = 0
		p.queued.Set(0)
		p.mu.Unlock()
	}
	if p.server != nil {
		err = errors.Join(err, p.server.Close())
	}
	return errors.Join(err, p.exporter.Shutdown(ctx))
}
