// Package exclusive publishes finished temporary files under their final name
// without ever replacing a file that is already there.
package exclusive

import (
	"errors"
	"os"
	"sync"
	"syscall"
)

// Publish makes the file temp appear as path, or fails with os.ErrExist. temp
// may or may not still exist afterwards; the caller removes it either way.
func Publish(temp, path string) error {
	return publish(temp, path, os.Link, os.Lstat, os.Rename)
}

// PublishIn is Publish for names relative to root.
func PublishIn(root *os.Root, temp, path string) error {
	return publish(temp, path, root.Link, root.Lstat, root.Rename)
}

var renames sync.Mutex

// renameAbsent stands in for a hard link where the system has none. The check
// and the rename are two steps, so only writers in this process exclude each
// other; that covers Android, where nobody else can write to the app's storage.
func renameAbsent(temp, path string, lstat func(string) (os.FileInfo, error), rename func(string, string) error) error {
	renames.Lock()
	defer renames.Unlock()
	if _, err := lstat(path); err == nil {
		return &os.LinkError{Op: "rename", Old: temp, New: path, Err: syscall.EEXIST}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return rename(temp, path)
}
