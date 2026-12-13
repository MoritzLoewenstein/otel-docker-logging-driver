package driver

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/docker/docker/api/types/plugins/logdriver"
	"github.com/docker/docker/daemon/logger"
	"github.com/docker/go-plugins-helpers/sdk"
	protoio "github.com/gogo/protobuf/io"
	"golang.org/x/sys/unix"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	olog "go.opentelemetry.io/otel/log"

	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/config"
	"github.com/moritzloewenstein/otel-docker-logging-driver/internal/otelx"
)

type StartLoggingRequest struct {
	File string
	Info logger.Info
}

type StopLoggingRequest struct {
	File string
}

type CapabilitiesResponse struct {
	Err string
	Cap logger.Capability
}

type ReadLogsRequest struct {
	Info   logger.Info
	Config logger.ReadConfig
}

type response struct{ Err string }

// Driver is the core logging driver implementation.
type Driver struct {
	mu       sync.Mutex
	logs     map[string]*dockerInput
	closed   bool
	ctx      context.Context
	cancel   context.CancelFunc
	logger   olog.Logger
	provider *otelx.Provider
	inputDir string
}

type dockerInput struct {
	stream   *os.File
	info     logger.Info
	done     chan struct{}
	stopping atomic.Bool
}

func New(cfg config.Config, provider *otelx.Provider) (*Driver, error) {
	var err error
	cfg, err = cfg.Normalize()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := otel.Logger("otel-docker-logging-driver")
	if provider != nil {
		l = provider.Logger("otel-docker-logging-driver")
	}
	d := &Driver{logs: make(map[string]*dockerInput), ctx: ctx, cancel: cancel, logger: l, provider: provider}
	if cfg.Delivery.SpoolDir != "" {
		d.inputDir = filepath.Join(cfg.Delivery.SpoolDir, "inputs")
		if err := d.restoreInputs(); err != nil {
			shutdown, stop := context.WithTimeout(context.Background(), 5*time.Second)
			defer stop()
			_ = d.Shutdown(shutdown)
			return nil, fmt.Errorf("restore Docker inputs: %w", err)
		}
	}
	return d, nil
}

func (in *dockerInput) Read(b []byte) (int, error) {
	if in.stopping.Load() {
		// Docker closes its writer only AFTER StopLogging returns. Drain what
		// is already in the FIFO, then stop after a bounded idle interval.
		_ = in.stream.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	}
	return in.stream.Read(b)
}

func (in *dockerInput) Close() error { return in.stream.Close() }

func RegisterHandlers(h *sdk.Handler, d *Driver) {
	h.HandleFunc("/LogDriver.StartLogging", func(w http.ResponseWriter, r *http.Request) {
		var req StartLoggingRequest
		if err := decodeRequest(w, r, &req); err != nil {
			writeResp(w, err)
			return
		}
		writeResp(w, d.StartLogging(req.File, req.Info))
	})

	h.HandleFunc("/LogDriver.StopLogging", func(w http.ResponseWriter, r *http.Request) {
		var req StopLoggingRequest
		if err := decodeRequest(w, r, &req); err != nil {
			writeResp(w, err)
			return
		}
		writeResp(w, d.StopLogging(req.File))
	})

	h.HandleFunc("/LogDriver.Capabilities", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(&CapabilitiesResponse{Cap: logger.Capability{ReadLogs: true}})
	})

	h.HandleFunc("/LogDriver.ReadLogs", d.readLogs)
}

func decodeRequest(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Method != http.MethodPost {
		return fmt.Errorf("log driver requests must use POST")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid log driver JSON request")
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("log driver request must contain one JSON value")
	}
	return nil
}

func writeResp(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	var res response
	if err != nil {
		res.Err = err.Error()
	}
	_ = json.NewEncoder(w).Encode(&res)
}

func (d *Driver) StartLogging(file string, info logger.Info) error {
	if !filepath.IsAbs(file) || info.ContainerID == "" {
		return fmt.Errorf("an absolute FIFO path and container ID are required")
	}
	if _, err := containerAttributes(info); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return fmt.Errorf("driver is shutting down")
	}
	if existing, ok := d.logs[file]; ok {
		if existing.info.ContainerID == info.ContainerID && !existing.stopping.Load() {
			return nil
		}
		return fmt.Errorf("FIFO already belongs to another or stopping logger")
	}
	for _, in := range d.logs {
		if in.info.ContainerID == info.ContainerID {
			return fmt.Errorf("container already has an active FIFO")
		}
	}
	// Docker has already opened its FIFO O_RDWR before this RPC. NONBLOCK
	// prevents malformed requests from hanging startup; NOFOLLOW rejects links.
	f, err := os.OpenFile(file, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return fmt.Errorf("open fifo %q: %w", file, err)
	}
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeNamedPipe == 0 {
		_ = f.Close()
		return fmt.Errorf("log input must be a FIFO")
	}
	if err := d.saveInput(file, info); err != nil {
		_ = f.Close()
		return fmt.Errorf("persist Docker input: %w", err)
	}
	in := &dockerInput{stream: f, info: info, done: make(chan struct{})}
	d.logs[file] = in
	go func() {
		d.consume(d.ctx, in, info)
		d.mu.Lock()
		// Keep registrations across plugin shutdowns: Docker does not call
		// StartLogging again for containers that are already running.
		if !d.closed && d.inputDir != "" {
			if err := os.Remove(d.inputPath(file)); err != nil && !errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(os.Stderr, "remove Docker input registration: %v\n", err)
			}
		}
		delete(d.logs, file)
		close(in.done)
		d.mu.Unlock()
	}()
	return nil
}

func (d *Driver) StopLogging(file string) error {
	if !filepath.IsAbs(file) {
		return fmt.Errorf("an absolute FIFO path is required")
	}
	d.mu.Lock()
	in := d.logs[file]
	d.mu.Unlock()
	if in == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return stopInput(ctx, in)
}

func stopInput(ctx context.Context, in *dockerInput) error {
	in.stopping.Store(true)
	_ = in.stream.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	select {
	case <-in.done:
		return nil
	case <-ctx.Done():
		_ = in.stream.Close()
		return ctx.Err()
	}
}

func (d *Driver) Shutdown(ctx context.Context) error {
	d.mu.Lock()
	d.closed = true
	inputs := make([]*dockerInput, 0, len(d.logs))
	for _, in := range d.logs {
		inputs = append(inputs, in)
		in.stopping.Store(true)
		_ = in.stream.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	}
	d.mu.Unlock()
	defer d.cancel()
	var err error
	for _, in := range inputs {
		err = errors.Join(err, stopInput(ctx, in))
	}
	return err
}

func containerAttributes(info logger.Info) ([]attribute.KeyValue, error) {
	for key := range info.Config {
		switch key {
		case "include-labels", "labels", "mode", "max-buffer-size", "cache-disabled", "cache-max-size", "cache-max-file", "cache-compress":
		default:
			return nil, fmt.Errorf("unsupported per-container log option %q", key)
		}
	}
	include := false
	if value, ok := info.Config["include-labels"]; ok {
		switch strings.ToLower(value) {
		case "yes":
			include = true
		case "no":
		default:
			var err error
			include, err = strconv.ParseBool(value)
			if err != nil {
				return nil, fmt.Errorf("include-labels must be a boolean or yes/no")
			}
		}
	}
	attrs := []attribute.KeyValue{attribute.String("docker.container.id", info.ContainerID),
		attribute.String("docker.container.name", info.Name()), attribute.String("docker.image.name", info.ContainerImageName)}
	var keys []string
	if selected, ok := info.Config["labels"]; ok {
		for _, key := range strings.Split(selected, ",") {
			key = strings.TrimSpace(key)
			if key == "" {
				return nil, fmt.Errorf("labels must be a comma-separated list of nonempty keys")
			}
			keys = append(keys, key)
		}
	} else if include {
		for key := range info.ContainerLabels {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range slices.Compact(keys) {
		if value, ok := info.ContainerLabels[key]; ok {
			attrs = append(attrs, attribute.String("docker.label."+key, value))
		}
	}
	return attrs, nil
}

func (d *Driver) consume(ctx context.Context, r io.ReadCloser, info logger.Info) {
	defer func() { _ = r.Close() }()
	attrs, err := containerAttributes(info)
	if err != nil {
		return // StartLogging validates options before attaching the FIFO.
	}
	var raw *otelx.DockerSource
	if d.provider != nil {
		raw, err = d.provider.NewDockerSource(attrs)
		if err != nil {
			otel.Handle(err)
			return
		}
	}
	// Let Docker fill the pipe during fsync. Hosts with tighter pipe quotas
	// can keep the default capacity without affecting framing or durability.
	size := 64 << 10
	if in, ok := r.(*dockerInput); ok && raw != nil {
		if n, err := unix.FcntlInt(in.stream.Fd(), unix.F_SETPIPE_SZ, 512<<10); err == nil {
			size = n
		}
	}
	buf := bufio.NewReaderSize(r, size)
	dec := protoio.NewUint32DelimitedReader(buf, binary.BigEndian, 1e6)
	var entry logdriver.LogEntry
	for {
		if raw != nil {
			err = raw.ReadAndPersist(buf)
		} else {
			err = dec.ReadMsg(&entry)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, os.ErrDeadlineExceeded) && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "log input terminated: container=%s error=%v\n", info.ContainerID, err)
			}
			return // Framing errors are terminal; retrying cannot resynchronize.
		}
		if raw == nil {
			d.logger.Emit(ctx, otelx.DockerRecord(&entry, attrs))
			entry.Reset()
		}
	}
}
