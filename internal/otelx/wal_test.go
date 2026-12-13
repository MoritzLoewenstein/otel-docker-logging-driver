package otelx

import (
	"bytes"
	"encoding/gob"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/resource"
)

func TestWALRefusesLegacySpool(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "logs.db")
	if err := os.WriteFile(path, []byte("pending"), 0600); err != nil {
		t.Fatal(err)
	}
	if w, err := openWAL(dir, nil); err == nil {
		_ = w.close()
		t.Fatal("silently ignored legacy backlog")
	} else if !strings.Contains(err.Error(), "logs.db") {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "pending" {
		t.Fatalf("legacy spool changed: %q, %v", data, err)
	}
}

func TestWALRejectsCorruptFrame(t *testing.T) {
	dir := t.TempDir()
	replay := func(uint64, []byte, *DockerSource) error { return nil }
	w, err := openWAL(dir, replay)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.append(0, 0, []*commitRequest{{admit: true, data: []byte("committed")}}); err != nil {
		t.Fatal(err)
	}
	path := w.segments[0].path
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte{255}, 28); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := openWAL(dir, replay); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("expected rejection for complete corrupt frame, got %v", err)
	}
}

func TestWALFailedWritePreservesCheckpoint(t *testing.T) {
	dir := t.TempDir()
	var replayed []string
	replay := func(_ uint64, data []byte, _ *DockerSource) error {
		replayed = append(replayed, string(data))
		return nil
	}
	w, err := openWAL(dir, replay)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := openWAL(dir, replay); err == nil {
		_ = second.close()
		t.Fatal("opened an already locked WAL")
	}
	if err := w.append(0, 0, []*commitRequest{{admit: true, data: []byte("retained")}}); err != nil {
		t.Fatal(err)
	}
	if err := w.file.Close(); err != nil {
		t.Fatal(err)
	}
	err = w.append(1, 1, nil)
	if err == nil || w.ack != 0 || w.next != 1 {
		t.Fatalf("failed write advanced checkpoint: %v (%d/%d)", err, w.ack, w.next)
	}
	if nextErr := w.append(1, 0, []*commitRequest{{admit: true, data: []byte("must not commit")}}); nextErr != err {
		t.Fatalf("writer did not stop on uncertain state: %v", nextErr)
	}
	_ = w.close()
	w, err = openWAL(dir, replay)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.close() }()
	if w.ack != 0 || w.next != 1 || !slices.Equal(replayed, []string{"retained"}) {
		t.Fatalf("unexpected replay after failed write: %v (%d/%d)", replayed, w.ack, w.next)
	}
}

func TestWALCopiesSourceAcrossRotation(t *testing.T) {
	dir := t.TempDir()
	attrs := []attribute.KeyValue{attribute.String("docker.container.id", "retained"), attribute.String("docker.container.name", "name"), attribute.String("docker.image.name", "image")}
	var metadata bytes.Buffer
	if err := gob.NewEncoder(&metadata).Encode(dockerSnapshot{Attributes: packAttributes(attrs), Scope: "scope"}); err != nil {
		t.Fatal(err)
	}
	source := newDockerSource(metadata.Bytes(), attrs, resource.Empty(), "scope")
	var ids []uint64
	replay := func(id uint64, data []byte, recovered *DockerSource) error {
		ids = append(ids, id)
		if recovered == nil || recovered.containerID != "retained" || data[len(data)-1] != byte(id) {
			t.Fatalf("invalid recovered source or data for %d", id)
		}
		return nil
	}
	w, err := openWAL(dir, replay)
	if err != nil {
		t.Fatal(err)
	}
	for id := uint64(1); id < 3; id++ {
		data := make([]byte, walSegmentBytes*3/5)
		copy(data[1:], source.id[:])
		data[len(data)-1] = byte(id)
		if err := w.append(id-1, id-1, []*commitRequest{{admit: true, raw: source, data: data}}); err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.wal4"))
	if err != nil || len(files) != 1 || !strings.HasSuffix(files[0], "2.wal4") {
		t.Fatalf("old source segment not reclaimed: %v (%v)", files, err)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	w, err = openWAL(dir, replay)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.close() }()
	if !slices.Equal(ids, []uint64{2}) {
		t.Fatalf("expected only record 2, got %v", ids)
	}
}

func TestWALRotationENOSPC(t *testing.T) {
	dir := os.Getenv("WAL_ENOSPC_DIR")
	if dir == "" {
		t.Skip("requires the dedicated 6-MiB filesystem")
	}
	var ids []uint64
	replay := func(id uint64, value []byte, _ *DockerSource) error {
		ids = append(ids, id)
		if len(value) != walSegmentBytes*3/4 || value[0] != 'x' {
			t.Fatal("lost first committed WAL frame")
		}
		return nil
	}
	w, err := openWAL(dir, replay)
	if err != nil {
		t.Fatal(err)
	}
	first := []*commitRequest{{admit: true, data: bytes.Repeat([]byte{'x'}, walSegmentBytes*3/4)}}
	if err := w.append(0, 0, first); err != nil {
		t.Fatal(err)
	}
	second := []*commitRequest{{admit: true, data: bytes.Repeat([]byte{'y'}, walSegmentBytes*3/4)}}
	if err := w.append(1, 1, second); !errors.Is(err, syscall.ENOSPC) || w.next != 1 || w.ack != 0 {
		t.Fatalf("expected ENOSPC without advancing ACK or sequence, got %v (seq=%d ack=%d)", err, w.next, w.ack)
	}
	if err := w.close(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), "1.wal4") {
		t.Fatalf("failed rotation changed retained files: %v (%v)", entries, err)
	}
	w, err = openWAL(dir, replay)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.close() }()
	if !slices.Equal(ids, []uint64{1}) {
		t.Fatalf("unexpected replay after ENOSPC: %v", ids)
	}
	t.Log("ENOSPC preserved the old durable segment and did not acknowledge it")
}

func TestFixedSegmentWALReplay(t *testing.T) {
	dir := t.TempDir()
	var ids []uint64
	var bodies []string
	open := func() *spoolWAL {
		t.Helper()
		ids, bodies = nil, nil
		w, err := openWAL(dir, func(id uint64, data []byte, _ *DockerSource) error {
			ids = append(ids, id)
			bodies = append(bodies, string(data))
			return nil
		})

		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	appendRecords := func(w *spoolWAL, ack uint64, values ...string) {
		t.Helper()
		var batch []*commitRequest
		for _, s := range values {
			batch = append(batch, &commitRequest{admit: true, data: []byte(s)})
		}
		if err := w.append(w.next, ack, batch); err != nil {
			t.Fatal(err)
		}
	}
	closeWAL := func(w *spoolWAL) {
		t.Helper()
		if err := w.close(); err != nil {
			t.Fatal(err)
		}
	}
	w := open()
	appendRecords(w, 0, "already exported", "after crash")
	appendRecords(w, 1)
	info, err := w.file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != walSegmentBytes || w.size >= info.Size() {
		t.Fatalf("segment not pre-sized: file=%d tail=%d", info.Size(), w.size)
	}
	first := w.file.Name()
	// Simulate trailing data written out of order without a valid frame header.
	if _, err := w.file.WriteAt([]byte("uncommitted bytes"), w.size+8); err != nil {
		t.Fatal(err)
	}
	closeWAL(w)
	w = open()
	if !slices.Equal(ids, []uint64{2}) || !slices.Equal(bodies, []string{"after crash"}) || w.ack != 1 || w.next != 2 {
		t.Fatalf("unexpected restart: ids=%v bodies=%q ack=%d next=%d", ids, bodies, w.ack, w.next)
	}
	appendRecords(w, 0, "new segment")
	if w.file.Name() == first {
		t.Fatal("reused segment with an uncertain tail")
	}
	closeWAL(w)
	w = open()
	if !slices.Equal(ids, []uint64{2, 3}) || !slices.Equal(bodies, []string{"after crash", "new segment"}) {
		t.Fatalf("unexpected replay across rotation: ids=%v bodies=%q", ids, bodies)
	}
	appendRecords(w, 3)
	if entries, err := filepath.Glob(filepath.Join(dir, "*.wal4")); err != nil || len(entries) != 1 {
		t.Fatalf("expected only the checkpoint segment, got %v (%v)", entries, err)
	}
	closeWAL(w)
	w = open()
	if len(ids) != 0 || w.ack != 3 || w.next != 3 {
		t.Fatalf("unexpected final checkpoint: ids=%v ack=%d next=%d", ids, w.ack, w.next)
	}
	closeWAL(w)
}
