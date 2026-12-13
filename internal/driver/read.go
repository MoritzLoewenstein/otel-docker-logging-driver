package driver

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/docker/docker/api/types/plugins/logdriver"
)

// readLogs exposes accepted, unacknowledged records followed by incoming logs.
// Export acknowledgements remove history; readers never delay acknowledgements.
func (d *Driver) readLogs(w http.ResponseWriter, r *http.Request) {
	var req ReadLogsRequest
	if err := decodeRequest(w, r, &req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Info.ContainerID == "" || req.Config.Tail < -1 || d.provider == nil {
		http.Error(w, "invalid container, tail, or unavailable provider", http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	var stopped <-chan struct{}
	for _, in := range d.logs {
		if in.info.ContainerID == req.Info.ContainerID {
			stopped = in.done
			break
		}
	}
	d.mu.Unlock()
	reader, err := d.provider.Subscribe(req.Info.ContainerID, req.Config.Follow && stopped != nil)
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	defer reader.Close()
	ctx, cancel := context.WithCancel(r.Context())
	if !req.Config.Until.IsZero() {
		cancel()
		ctx, cancel = context.WithDeadline(r.Context(), req.Config.Until)
	}
	defer cancel()
	controller := http.NewResponseController(w)
	w.Header().Set("Content-Type", "application/octet-stream")
	// Encode directly into the next socket write. Only set a deadline when
	// writing, not for each record accumulated in memory.
	const chunkSize = 64 << 10
	out := make([]byte, 0, chunkSize)
	flush := func() error {
		if len(out) == 0 {
			return nil
		}
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		_, err := w.Write(out)
		out = out[:0]
		return err
	}
	eligible := func(entry logdriver.LogEntry) bool {
		ts := time.Unix(0, entry.TimeNano)
		return (req.Config.Since.IsZero() || !ts.Before(req.Config.Since)) && (req.Config.Until.IsZero() || !ts.After(req.Config.Until))
	}
	var line []byte
	write := func(entry logdriver.LogEntry) error {
		if !utf8.Valid(entry.Line) {
			// json-file replaces each invalid UTF-8 byte on readback. Keep
			// the original bytes in the stored record and in OTLP exports.
			entry.Line = []byte(string(bytes.Runes(entry.Line)))
		}
		// Docker strips line delimiters before Log(), but ReadLogs consumers
		// expect them restored. Do not insert separators inside partial lines.
		if !entry.Partial || (entry.PartialLogMetadata != nil && entry.PartialLogMetadata.Last) {
			line = append(append(line[:0], entry.Line...), '\n')
			entry.Line = line
		}
		n := entry.Size()
		if len(out)+4+n > chunkSize {
			if err := flush(); err != nil {
				return err
			}
			if n+4 > cap(out) {
				out = make([]byte, 0, n+4)
			}
		}
		out = binary.BigEndian.AppendUint32(out, uint32(n))
		start := len(out)
		out = out[:start+n]
		_, err := entry.MarshalToSizedBuffer(out[start:])
		return err
	}
	// Apply tail after the time filter; a future-dated record must not hide
	// eligible older records. Preserve FIFO order rather than sorting clocks.
	snapshot := reader.Snapshot[:0]
	for _, record := range reader.Snapshot {
		if eligible(record) {
			snapshot = append(snapshot, record)
		}
	}
	if req.Config.Tail >= 0 && len(snapshot) > req.Config.Tail {
		snapshot = snapshot[len(snapshot)-req.Config.Tail:]
	}
	for _, record := range snapshot {
		if err := write(record); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
	reader.Snapshot = nil
	if flush() != nil {
		panic(http.ErrAbortHandler)
	}
	if !req.Config.Follow || stopped == nil {
		return
	}
	// Flush headers even when the queue is empty, so docker logs -f connects
	// before the next record. Interrupt Next when the container stops.
	if err := controller.Flush(); err != nil {
		panic(http.ErrAbortHandler)
	}
	go func() {
		select {
		case <-stopped:
			reader.Close() // Drain already published live records before EOF.
		case <-ctx.Done():
		}
	}()
	for {
		record, more, err := reader.Next(ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil {
				fmt.Printf("log reader terminated: container=%s error=%v\n", req.Info.ContainerID, err)
				panic(http.ErrAbortHandler) // Do not disguise a slow-reader gap as EOF.
			}
			return
		}
		if eligible(record) && write(record) != nil {
			panic(http.ErrAbortHandler)
		}
		if !more && (flush() != nil || controller.Flush() != nil) {
			panic(http.ErrAbortHandler)
		}
	}
}
