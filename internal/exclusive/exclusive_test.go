package exclusive

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
)

func TestPublishNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	for name, publish := range map[string]func(temp, path string) error{
		"path": func(temp, path string) error { return Publish(filepath.Join(dir, temp), filepath.Join(dir, path)) },
		"root": func(temp, path string) error { return PublishIn(root, temp, path) },
		// What Android uses, exercised on every platform.
		"rename": func(temp, path string) error { return renameAbsent(temp, path, root.Lstat, root.Rename) },
	} {
		t.Run(name, func(t *testing.T) {
			target := name + "-final"
			var wins atomic.Int32
			var wg sync.WaitGroup
			for i := range 16 {
				temp := name + strconv.Itoa(i)
				if err := os.WriteFile(filepath.Join(dir, temp), []byte(temp), 0o600); err != nil {
					t.Fatal(err)
				}
				wg.Go(func() {
					switch err := publish(temp, target); {
					case err == nil:
						wins.Add(1)
					case !errors.Is(err, os.ErrExist) || !os.IsExist(err):
						t.Errorf("publish: %v", err)
					}
				})
			}
			wg.Wait()
			if wins.Load() != 1 {
				t.Fatalf("%d writers published, want 1", wins.Load())
			}
			if err := publish(name+"0-missing", name+"-other"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("missing source: %v", err)
			}
		})
	}
}
