package otelx

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"
)

// A frame stores [length, CRC32, last ID, cumulative ACK, (length, entry)*].
// An entry is a record or, with the high length bit set, a source snapshot.
// IDs within a frame are contiguous. Every frame carries a checkpoint, so
// deleting fully acknowledged segments does not reset the sequence on replay.
const walSegmentBytes = 4 << 20
const walSuffix = ".wal4"

type walSegment struct {
	path string
	last uint64
}

type spoolWAL struct {
	dir               *os.File
	file              *os.File
	segments          []walSegment
	number, ack, next uint64
	size              int64
	frame             []byte
	sources           map[[sha256.Size]byte]struct{}
	failed            error
}

func openWAL(path string, replay func(uint64, []byte, *DockerSource) error) (_ *spoolWAL, err error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = dir.Close()
		return nil, fmt.Errorf("lock spool directory: %w", err)
	}
	w := &spoolWAL{dir: dir, sources: make(map[[sha256.Size]byte]struct{})}
	defer func() {
		if err != nil {
			_ = w.close()
		}
	}()
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "logs.db" {
			return nil, fmt.Errorf("legacy logs.db detected: drain it with the old driver and use a fresh spool directory")
		}
		if len(name) != 20+len(walSuffix) || name[20:] != walSuffix {
			continue
		}
		number, err := strconv.ParseUint(name[:20], 10, 64)
		if err != nil {
			return nil, err
		}
		w.number = number
		w.segments = append(w.segments, walSegment{path: filepath.Join(path, name)})
	}
	if len(w.segments) == 0 {
		return w, nil
	}
	// First find the last durable checkpoint. Then decode only live records.
	for i := range w.segments {
		s := &w.segments[i]
		err = scanWAL(s.path, func(next, ack uint64, _ []byte) error {
			if next < w.next || ack < w.ack || ack > next {
				return fmt.Errorf("invalid WAL checkpoint")
			}
			w.ack, w.next, s.last = ack, next, next
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	for _, s := range w.segments {
		if s.last <= w.ack {
			continue
		}
		sources := make(map[[sha256.Size]byte]*DockerSource)
		err = scanWAL(s.path, func(next, _ uint64, records []byte) error {
			var values [][]byte
			for len(records) > 0 {
				if len(records) < 4 {
					return fmt.Errorf("invalid WAL record length")
				}
				header := binary.LittleEndian.Uint32(records)
				n := int(header &^ (1 << 31))
				records = records[4:]
				if n > len(records) {
					return fmt.Errorf("short WAL record")
				}
				if header>>31 != 0 {
					id := sha256.Sum256(records[:n])
					source, err := loadDockerSource(records[:n], id)
					if err != nil {
						return err
					}
					sources[id] = source
				} else {
					values = append(values, records[:n])
				}
				records = records[n:]
			}
			if uint64(len(values)) > next {
				return fmt.Errorf("invalid WAL record ID")
			}
			for i, value := range values {
				id := next - uint64(len(values)-1-i)
				if id > w.ack {
					var source *DockerSource
					if len(value) > 0 && value[0] == 0 {
						if len(value) < rawHeader {
							return fmt.Errorf("short Docker WAL record")
						}
						source = sources[[sha256.Size]byte(value[1:1+sha256.Size])]
						if source == nil {
							return fmt.Errorf("WAL frame without its Docker snapshot")
						}
					}
					if err := replay(id, value, source); err != nil {
						return err
					}
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	// Start a new fixed segment on restart. A partial write behind the zero
	// end marker must never become visible when a new frame advances the tail.
	return w, nil
}

func scanWAL(path string, visit func(uint64, uint64, []byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	var pos int64
	var header [8]byte
	var payload []byte
	for pos < st.Size() {
		_, err := io.ReadFull(f, header[:])
		if err == nil && header == [8]byte{} {
			return nil
		}
		n := int64(binary.LittleEndian.Uint32(header[:4]))
		if errors.Is(err, io.ErrUnexpectedEOF) || (err == nil && n > st.Size()-pos-8) {
			return fmt.Errorf("incomplete WAL segment %s", path)
		}
		if err != nil {
			return err
		}
		if n < 16 {
			return fmt.Errorf("invalid WAL frame length at %s:%d", path, pos)
		}
		if int64(cap(payload)) < n {
			payload = make([]byte, n)
		}
		payload = payload[:n]
		if _, err := io.ReadFull(f, payload); err != nil {
			return err
		}
		if crc32.ChecksumIEEE(payload) != binary.LittleEndian.Uint32(header[4:]) {
			return fmt.Errorf("WAL checksum mismatch at %s:%d", path, pos)
		}
		if err := visit(binary.LittleEndian.Uint64(payload), binary.LittleEndian.Uint64(payload[8:]), payload[16:]); err != nil {
			return err
		}
		pos += 8 + n
	}
	return fmt.Errorf("missing WAL end marker in %s", path)
}

func (w *spoolWAL) append(next, ack uint64, batch []*commitRequest) error {
	if w.failed != nil {
		return w.failed
	}
	if ack == 0 {
		ack = w.ack
	}
	end := w.buildFrame(next, ack, batch)
	if w.needsSegment() {
		clear(w.sources)
		end = w.buildFrame(next, ack, batch)
	}
	if uint64(len(w.frame)) > uint64(^uint32(0)) {
		w.failed = fmt.Errorf("WAL frame too large")
		return w.failed
	}
	if err := w.writeFrame(); err != nil {
		w.failed = fmt.Errorf("WAL write failed, restart required: %w", err)
		return w.failed
	}
	w.next, w.ack = end, ack
	w.segments[len(w.segments)-1].last = end
	// Reclaim only whole segments behind the durable ACK frontier.
	for len(w.segments) > 1 && w.segments[0].last <= ack {
		if err := os.Remove(w.segments[0].path); err != nil && !os.IsNotExist(err) {
			break
		}
		w.segments = w.segments[1:]
	}
	return nil
}

func (w *spoolWAL) buildFrame(next, ack uint64, batch []*commitRequest) uint64 {
	w.frame = append(w.frame[:0], make([]byte, 24)...)
	for _, r := range batch {
		if !r.admit {
			continue
		}
		next++
		if r.raw != nil {
			if _, ok := w.sources[r.raw.id]; !ok {
				w.frame = binary.LittleEndian.AppendUint32(w.frame, uint32(len(r.raw.metadata))|1<<31)
				w.frame = append(w.frame, r.raw.metadata...)
				w.sources[r.raw.id] = struct{}{}
			}
		}
		w.frame = binary.LittleEndian.AppendUint32(w.frame, uint32(len(r.data)))
		w.frame = append(w.frame, r.data...)
	}
	binary.LittleEndian.PutUint64(w.frame[8:], next)
	binary.LittleEndian.PutUint64(w.frame[16:], ack)
	binary.LittleEndian.PutUint32(w.frame, uint32(len(w.frame)-8))
	binary.LittleEndian.PutUint32(w.frame[4:], crc32.ChecksumIEEE(w.frame[8:]))
	return next
}

func (w *spoolWAL) needsSegment() bool {
	need := int64(len(w.frame)) + 8 // Reserve the zero end marker.
	return w.file == nil || w.size > 0 && w.size+need > walSegmentBytes
}

func (w *spoolWAL) writeFrame() error {
	rotate := w.needsSegment()
	if rotate {
		if w.file != nil {
			if err := w.file.Close(); err != nil {
				return err
			}
			w.file = nil
		}
		w.number++
		path := filepath.Join(w.dir.Name(), fmt.Sprintf("%020d%s", w.number, walSuffix))
		f, err := initializeWALSegment(path, w.frame)
		if err != nil {
			return err
		}
		w.file = f
		w.size = 0
		w.segments = append(w.segments, walSegment{path: path})
		if err := w.dir.Sync(); err != nil {
			return err
		}
	} else {
		if _, err := w.file.WriteAt(w.frame, w.size); err != nil {
			return err
		}
		if err := w.file.Sync(); err != nil {
			return err
		}
	}
	w.size += int64(len(w.frame))
	return nil
}

func initializeWALSegment(path string, first []byte) (_ *os.File, err error) {
	tmp := path + ".prepare"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	// Sync the first frame and the zero tail together before publishing the segment.
	if _, err := f.Write(first); err != nil {
		return nil, err
	}
	size := max(walSegmentBytes, int64(len(first))+8)
	if err := unix.Fallocate(int(f.Fd()), 0, 0, size); errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) {
		// Reserve the same space on filesystems without fallocate. A sparse
		// truncate would postpone ENOSPC until after publishing the segment.
		zeros := make([]byte, 256<<10)
		for left := size - int64(len(first)); left > 0; {
			n, err := f.Write(zeros[:min(left, int64(len(zeros)))])
			if err != nil {
				return nil, err
			}
			left -= int64(n)
		}
	} else if err != nil {
		return nil, err
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, path); err != nil {
		return nil, err
	}
	return f, nil
}

func (w *spoolWAL) close() error {
	var err error
	if w.file != nil {
		err = w.file.Close()
	}
	return errors.Join(err, w.dir.Close())
}
