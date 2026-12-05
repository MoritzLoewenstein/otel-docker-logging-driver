package driver

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/docker/docker/api/types/plugins/logdriver"
	protoio "github.com/gogo/protobuf/io"
	"go.opentelemetry.io/otel/attribute"
	logsdk "go.opentelemetry.io/otel/sdk/log"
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
	encoder := protoio.NewUint32DelimitedWriter(w, binary.BigEndian)
	write := func(record logsdk.Record) error {
		ts := record.Timestamp()
		if (!req.Config.Since.IsZero() && ts.Before(req.Config.Since)) || (!req.Config.Until.IsZero() && ts.After(req.Config.Until)) {
			return nil
		}
		entry := &logdriver.LogEntry{TimeNano: ts.UnixNano()}
		if record.Body().Type() == attribute.BYTESLICE {
			entry.Line = record.Body().AsByteSlice()
		} else {
			entry.Line = []byte(record.Body().AsString())
		}
		record.WalkAttributes(func(a attribute.KeyValue) bool {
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
		// Docker strips line delimiters before Log(), but ReadLogs consumers
		// expect them restored. Do not insert separators inside partial lines.
		if !entry.Partial || (entry.PartialLogMetadata != nil && entry.PartialLogMetadata.Last) {
			entry.Line = append(append([]byte(nil), entry.Line...), '\n')
		}
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if err := encoder.WriteMsg(entry); err != nil {
			return err
		}
		return controller.Flush()
	}
	// Apply tail after the time filter; a future-dated record must not hide
	// eligible older records. Preserve FIFO order rather than sorting clocks.
	snapshot := reader.Snapshot[:0]
	for _, record := range reader.Snapshot {
		if (req.Config.Since.IsZero() || !record.Timestamp().Before(req.Config.Since)) && (req.Config.Until.IsZero() || !record.Timestamp().After(req.Config.Until)) {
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
		record, err := reader.Next(ctx)
		if err != nil {
			if !errors.Is(err, io.EOF) && ctx.Err() == nil {
				fmt.Printf("log reader terminated: container=%s error=%v\n", req.Info.ContainerID, err)
				panic(http.ErrAbortHandler) // Do not disguise a slow-reader gap as EOF.
			}
			return
		}
		if err := write(record); err != nil {
			panic(http.ErrAbortHandler)
		}
	}
}
