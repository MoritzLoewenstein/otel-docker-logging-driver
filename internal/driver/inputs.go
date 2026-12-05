package driver

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/docker/docker/daemon/logger"
)

// Persist only the metadata used for forwarding, never Docker's container env.
type inputRegistration struct {
	File               string
	ContainerID        string
	ContainerName      string
	ContainerImageName string
	Attributes         map[string]string
}

func (d *Driver) inputPath(file string) string {
	return filepath.Join(d.inputDir, fmt.Sprintf("%x.json", sha256.Sum256([]byte(file))))
}

func (d *Driver) saveInput(file string, info logger.Info) error {
	if d.inputDir == "" {
		return nil
	}
	attrs, err := containerAttributes(info)
	if err != nil {
		return err
	}
	reg := inputRegistration{File: file, ContainerID: info.ContainerID,
		ContainerName: info.ContainerName, ContainerImageName: info.ContainerImageName,
		Attributes: make(map[string]string)}
	for _, attr := range attrs {
		if key, ok := strings.CutPrefix(string(attr.Key), "docker.label."); ok {
			reg.Attributes[key] = attr.Value.AsString()
		}
	}
	f, err := os.CreateTemp(d.inputDir, ".input-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	writeErr := json.NewEncoder(f).Encode(reg)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), d.inputPath(file)); err != nil {
		return err
	}
	dir, err := os.Open(d.inputDir)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func (d *Driver) restoreInputs() error {
	if err := os.MkdirAll(d.inputDir, 0700); err != nil {
		return err
	}
	files, err := os.ReadDir(d.inputDir)
	if err != nil {
		return err
	}
	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		path := filepath.Join(d.inputDir, file.Name())
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		var reg inputRegistration
		dec := json.NewDecoder(io.LimitReader(f, 1<<20))
		err = dec.Decode(&reg)
		if err == nil && dec.Decode(new(any)) != io.EOF {
			err = fmt.Errorf("invalid registration JSON")
		}
		_ = f.Close()
		if err != nil || path != d.inputPath(reg.File) {
			return fmt.Errorf("invalid Docker input registration %q", path)
		}
		err = d.StartLogging(reg.File, logger.Info{ContainerID: reg.ContainerID, ContainerName: reg.ContainerName,
			ContainerImageName: reg.ContainerImageName, ContainerLabels: reg.Attributes,
			Config: map[string]string{"include-labels": "true"}})
		if errors.Is(err, os.ErrNotExist) {
			// Docker may have removed a stopped container while we were offline.
			if err := os.Remove(path); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
	}
	return nil
}
