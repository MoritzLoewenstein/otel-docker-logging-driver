package otelx

import (
	"crypto/sha256"
	"fmt"

	logsdk "go.opentelemetry.io/otel/sdk/log"
)

// Drain only submissions already waiting; do not add admission latency to fill a batch.
const commitBatchLimit = 512

type commitRequest struct {
	tail        []commitRequest // additional records from the same FIFO read
	ackCount    int
	record      *logsdk.Record // both record and raw nil means ACK-only
	raw         *DockerSource
	done        chan error
	containerID string
	data        []byte
	size        int64
	admit       bool
	retry       <-chan struct{} // FIFO suffix deferred until a durable ACK
	err         error
}

// commitLoop is the sole writer after startup. Requests retain their caller's
// record until completion; no caller returns before its transaction finishes.
func (p *deliveryProcessor) commitLoop() {
	defer close(p.writerDone)
	batch := make([]*commitRequest, 0, commitBatchLimit)
	containerBytes := make(map[string]int64)
	type sourceDelta struct {
		source *DockerSource
		count  int
	}
	sources := make(map[[sha256.Size]byte]sourceDelta)
	for first := range p.commits {
		batch = batch[:0]
		req := first
	gather:
		for {
			batch = append(batch, req)
			for i := range req.tail {
				batch = append(batch, &req.tail[i])
			}
			if len(batch) >= commitBatchLimit {
				break
			}
			var ok bool
			select {
			case req, ok = <-p.commits:
				if !ok {
					break gather
				}
			default:
				break gather
			}
		}
		clear(containerBytes)
		clear(sources)
		p.mu.Lock()
		count, bytes := 0, int64(0)
		var ackCount int
		var retry <-chan struct{}
		for _, req := range batch {
			if req.done != nil { // First request of a new submission.
				retry = nil
			} else if retry != nil {
				// A smaller frame must not overtake a blocked one.
				req.retry = retry
				continue
			}
			if req.record == nil && req.raw == nil {
				ackCount = req.ackCount
				continue
			}
			if req.raw != nil {
				req.containerID = req.raw.containerID
			} else {
				req.containerID = recordContainerID(req.record)
			}
			if req.raw == nil {
				req.data, req.err = encodeRecord(req.record)
			}
			if req.err != nil {
				p.storageErrors.Inc()
				p.recordDrop("storage", req.containerID)
				req.err = fmt.Errorf("persist log: %w", req.err)
				continue
			}
			req.size = int64(len(req.data))
			charge, recordSize := req.size, req.size
			if req.raw != nil {
				recordSize += req.raw.bytes()
				if p.sourceRefs[req.raw.id]+sources[req.raw.id].count == 0 {
					charge += req.raw.bytes()
				}
			}
			if p.options.MaxRecordBytes > 0 && recordSize > p.options.MaxRecordBytes {
				p.recordDrop("oversized", req.containerID)
				continue
			}
			limit := p.options.ContainerMaxBytes
			containerFull := limit > 0 && charge > limit-p.containerBytes[req.containerID]-containerBytes[req.containerID]
			if containerFull || charge > p.options.MaxSpoolBytes-p.bytes-bytes {
				// Never wait in the WAL writer: it must commit the ACK that frees space.
				if req.raw != nil && req.raw.stalledAt != p.progress && recordSize <= p.options.MaxSpoolBytes && (limit == 0 || recordSize <= limit) {
					retry = p.progress
					req.retry = retry
				} else if containerFull {
					p.recordDrop("container_full", req.containerID)
				} else {
					p.recordDrop("spool_full", req.containerID)
				}
				continue
			}
			req.admit = true
			count++
			bytes += charge
			if p.options.ContainerMaxBytes > 0 {
				containerBytes[req.containerID] += charge
			}
			if s := req.raw; s != nil {
				sources[s.id] = sourceDelta{s, sources[s.id].count + 1}
			}
		}
		next := p.next
		var ack uint64
		if ackCount > 0 {
			ack = p.queue[ackCount-1].id
		}
		for _, item := range p.queue[:ackCount] {
			if s := item.raw; s != nil {
				sources[s.id] = sourceDelta{s, sources[s.id].count - 1}
			}
		}
		// Only immutable inputs cross the unlocked storage call. The exporter
		// can release an earlier committed acknowledgement while we write.
		p.mu.Unlock()
		var err error
		if count > 0 || ackCount > 0 {
			err = p.wal.append(next, ack, batch)
		}
		p.mu.Lock()
		before, bytesBefore := len(p.queue), p.bytes
		if err == nil {
			for id, delta := range sources {
				previous := p.sourceRefs[id]
				remaining := previous + delta.count
				var charge int64
				if previous == 0 {
					charge = delta.source.bytes()
				}
				if remaining == 0 {
					delete(p.sourceRefs, id)
					charge = -delta.source.bytes()
				} else {
					p.sourceRefs[id] = remaining
				}
				p.bytes += charge
				if p.options.ContainerMaxBytes > 0 {
					p.containerBytes[delta.source.containerID] += charge
				}
			}
		}
		for _, req := range batch {
			if req.retry != nil {
				continue
			}
			if req.record == nil && req.raw == nil {
				req.err = err
				continue
			}
			if req.admit {
				if err != nil {
					p.storageErrors.Inc()
					p.recordDrop("storage", req.containerID)
					req.err = fmt.Errorf("persist log: %w", err)
				} else {
					p.next++
					item := queuedRecord{id: p.next, bytes: req.size, containerID: req.containerID}
					if req.raw != nil {
						item.raw, item.data = req.raw, req.data
					} else {
						clone := req.record.Clone()
						item.record = &clone
					}
					p.queue = append(p.queue, item)
					p.bytes += req.size
					p.otlpBytes += item.estimatedOTLPBytes()
					if p.options.ContainerMaxBytes > 0 {
						p.containerBytes[req.containerID] += req.size
					}
				}
			}
			// Live readers also see attempted records rejected by delivery limits.
			if len(p.readers) != 0 {
				p.publish(queuedRecord{raw: req.raw, data: req.data, record: req.record, containerID: req.containerID, bytes: req.size})
			}
		}
		if err == nil {
			p.accepted.Add(float64(count))
		}
		p.queued.Set(float64(len(p.queue)))
		p.queuedBytes.Set(float64(p.bytes))
		if before == 0 && len(p.queue) > 0 || bytesBefore < exportWakeBytes && p.bytes >= exportWakeBytes {
			select {
			case p.wake <- struct{}{}:
			default:
			}
		}
		p.mu.Unlock()
		// Signal the head last within each submission. Its consumer can
		// immediately reuse the entire slice once it receives the result.
		for i := len(batch) - 1; i >= 0; i-- {
			req := batch[i]
			if req.done != nil {
				req.done <- req.err
			}
		}
		clear(batch)
	}
}
