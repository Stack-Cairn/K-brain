package imagelink

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReadRemove(t *testing.T) {
	root := t.TempDir()
	if _, err := Read(root); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("empty root: %v", err)
	}
	first := Discovery{URL: "http://127.0.0.1:4001", ImageToken: "a", MaxJobCount: 1, PID: 10, Version: "v"}
	if err := Write(root, first); err != nil {
		t.Fatal(err)
	}
	if got, err := Read(root); err != nil || got != first {
		t.Fatalf("read = %+v %v", got, err)
	}
	// A newer backend replaces the file; the older one exiting must not erase it.
	second := Discovery{URL: "http://[::1]:4002", ImageToken: "b", MaxJobCount: 2, PID: 11, Version: "v"}
	if err := Write(root, second); err != nil {
		t.Fatal(err)
	}
	Remove(root, first.PID)
	if got, err := Read(root); err != nil || got != second {
		t.Fatalf("after stale remove = %+v %v", got, err)
	}
	Remove(root, second.PID)
	if _, err := Read(root); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("after remove: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".image-backend-*")); len(left) != 0 {
		t.Fatalf("staging files left behind: %v", left)
	}
}

func TestReadRejectsEndpointsTheTokenMustNotReach(t *testing.T) {
	for name, raw := range map[string]string{
		"remote host":   `{"url":"http://192.0.2.1:80","imageToken":"t","maxJobCount":1}`,
		"hostname":      `{"url":"http://localhost.example:80","imageToken":"t","maxJobCount":1}`,
		"https":         `{"url":"https://127.0.0.1:443","imageToken":"t","maxJobCount":1}`,
		"userinfo":      `{"url":"http://u:p@127.0.0.1:80","imageToken":"t","maxJobCount":1}`,
		"path":          `{"url":"http://127.0.0.1:80/v1/settings","imageToken":"t","maxJobCount":1}`,
		"query":         `{"url":"http://127.0.0.1:80?x=1","imageToken":"t","maxJobCount":1}`,
		"no port":       `{"url":"http://127.0.0.1","imageToken":"t","maxJobCount":1}`,
		"no token":      `{"url":"http://127.0.0.1:80","imageToken":"","maxJobCount":1}`,
		"no limit":      `{"url":"http://127.0.0.1:80","imageToken":"t"}`,
		"not json":      `{"url":`,
		"wrong type":    `[]`,
		"empty":         ``,
		"decimal host":  `{"url":"http://2130706433:80","imageToken":"t","maxJobCount":1}`,
		"host at trick": `{"url":"http://127.0.0.1:80@192.0.2.1:80","imageToken":"t","maxJobCount":1}`,
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(Path(root), []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if d, err := Read(root); err == nil || errors.Is(err, ErrNotRunning) {
				t.Fatalf("accepted %+v (%v)", d, err)
			}
		})
	}
	if err := Write(t.TempDir(), Discovery{URL: "http://192.0.2.1:80", ImageToken: "t", MaxJobCount: 1}); err == nil {
		t.Fatal("Write accepted a non-loopback URL")
	}
}
