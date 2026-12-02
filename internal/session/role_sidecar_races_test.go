package session

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// a creation that stopped after the role file and before the
// transcript leaves a directory with role.json only. It is not a session.
func TestRoleFileAloneIsNotASession(t *testing.T) {
	st := openChildTestStore(t)
	dir := filepath.Join(st.SessionsDir(), "deadbeef")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, roleFileName), []byte(`{"id":"writer","name":"W","prompt":"P","access":"default"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Meta("deadbeef"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("meta of a role-file-only directory: %v", err)
	}
	recent, err := st.Recent(-1)
	if err != nil {
		t.Fatal(err)
	}
	for _, meta := range recent {
		if meta.ID == "deadbeef" {
			t.Fatalf("listed: %+v", meta)
		}
	}
}

// two stores (two processes) writing a session that has its role only
// in the transcript backfill one role file, equal to that role, and neither
// write fails as a role change.
func TestConcurrentBackfillAcrossStores(t *testing.T) {
	dir := t.TempDir()
	first, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	role := testRoleSnapshot(RoleAccessReadOnly)
	id := createWithRole(t, first, role)
	if err := os.Remove(roleFileOf(t, first, id)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := first
			if i%2 == 1 {
				st = second
			}
			if err := st.SetTitle(id, "t"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	for _, st := range []*Store{first, second} {
		if got := mustRole(t, st, id); !roleEqual(got, role) {
			t.Fatalf("role = %+v", got)
		}
	}
	if file, found := readRoleFile(first.TranscriptPath(id)); !found || !roleEqual(file, role) {
		t.Fatalf("role file = %+v %v", file, found)
	}
}
