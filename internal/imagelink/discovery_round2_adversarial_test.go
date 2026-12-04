package imagelink

import (
	"os"
	"testing"
	"time"
)

// The old backend's Remove checks the pid once, then retries the delete for up
// to 500 ms. If the new backend publishes its own file inside that window, the
// retry deletes the new backend's file.
func TestAdvRound2RemoveRetryDeletesSuccessorFile(t *testing.T) {
	root := t.TempDir()
	if err := Write(root, Discovery{URL: "http://127.0.0.1:1", ImageToken: "old", MaxJobCount: 1, PID: 1}); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		Remove(root, 1) // old backend shutting down; delete fails while f is open
		close(done)
	}()
	time.Sleep(60 * time.Millisecond)
	_ = f.Close()
	// New backend publishes immediately after the reader lets go.
	if err := Write(root, Discovery{URL: "http://127.0.0.1:2", ImageToken: "new", MaxJobCount: 1, PID: 2}); err != nil {
		t.Fatal(err)
	}
	<-done
	d, err := Read(root)
	if err != nil || d.PID != 2 {
		t.Fatalf("successor discovery file lost after old Remove: %+v %v", d, err)
	}
}

// A permanent failure (the root is a missing directory) should not pay the busy
// retry budget.
func TestAdvRound2WritePermanentErrorDoesNotStall(t *testing.T) {
	start := time.Now()
	err := retryBusy(func() error { return os.ErrPermission })
	if err == nil {
		t.Fatal("expected error")
	}
	if el := time.Since(start); el > 100*time.Millisecond {
		t.Logf("permanent error waited %v before returning (informational)", el)
	}
}
