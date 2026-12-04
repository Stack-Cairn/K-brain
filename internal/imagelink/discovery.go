// Package imagelink publishes where a running backend's image API can be
// reached, so another local process (kn mcp serve) can drive it without the
// owner's Bearer token. The file holds only the image-only token.
package imagelink

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"time"
)

const FileName = "image-backend.json"

// ErrNotRunning means no backend has published an image endpoint in the data root.
var ErrNotRunning = errors.New("no running LiveAgent image backend was found")

type Discovery struct {
	URL         string `json:"url"`
	ImageToken  string `json:"imageToken"`
	MaxJobCount int    `json:"maxJobCount"`
	PID         int    `json:"pid"`
	Version     string `json:"version"`
}

func Path(root string) string { return filepath.Join(root, FileName) }

// Write replaces the discovery file atomically: readers see the previous
// backend's file or this one, never a partial write.
func Write(root string, d Discovery) error {
	if err := d.validate(); err != nil {
		return err
	}
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(root, ".image-backend-*")
	if err != nil {
		return err
	}
	temp := f.Name()
	defer os.Remove(temp)
	if _, err = f.Write(append(raw, '\n')); err == nil {
		err = f.Chmod(0o600)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return retryBusy(func() error { return os.Rename(temp, Path(root)) })
}

// retryBusy rides out the moments when another process (a reader, an antivirus
// scan) holds the file open; on Windows that makes rename and remove fail.
func retryBusy(op func() error) error {
	var err error
	for attempt := 0; attempt < 25; attempt++ {
		if err = op(); err == nil || errors.Is(err, os.ErrNotExist) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return err
}

// Remove deletes the file only while it still belongs to pid, so a backend that
// exits late does not erase the file of the one that replaced it.
func Remove(root string, pid int) {
	// Ownership is rechecked before every attempt: while this process waits
	// for a busy file, its successor may publish a new one at the same path.
	_ = retryBusy(func() error {
		raw, err := os.ReadFile(Path(root))
		if err != nil {
			return os.ErrNotExist
		}
		var d Discovery
		if json.Unmarshal(raw, &d) != nil || d.PID != pid {
			return os.ErrNotExist
		}
		return os.Remove(Path(root))
	})
}

// Read returns the published endpoint. The token is only ever sent to a plain
// loopback HTTP origin, so a tampered file cannot redirect it to another host.
func Read(root string) (Discovery, error) {
	raw, err := os.ReadFile(Path(root))
	if errors.Is(err, os.ErrNotExist) {
		return Discovery{}, ErrNotRunning
	}
	if err != nil {
		return Discovery{}, fmt.Errorf("read image backend discovery file: %w", err)
	}
	var d Discovery
	if err := json.Unmarshal(raw, &d); err != nil {
		return Discovery{}, errors.New("image backend discovery file is not valid JSON")
	}
	if err := d.validate(); err != nil {
		return Discovery{}, err
	}
	return d, nil
}

func (d Discovery) validate() error {
	u, err := url.Parse(d.URL)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") || u.Port() == "" {
		return errors.New("image backend discovery: URL must be a plain http origin")
	}
	if ip := net.ParseIP(u.Hostname()); ip == nil || !ip.IsLoopback() {
		return errors.New("image backend discovery: URL must be a loopback address")
	}
	if d.ImageToken == "" || d.MaxJobCount < 1 {
		return errors.New("image backend discovery: token and job count limit are required")
	}
	return nil
}
