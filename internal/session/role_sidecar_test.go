package session

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// A process that does not know roles (an older K-brain or kn sharing the data
// directory) rewrites the metadata line without "role", or with "role": null.
// The role file beside the transcript keeps the read-only restriction. The
// test stands for that rewrite by removing the field the way such a write
// would.
func TestRoleSurvivesRewriteByVersionWithoutRoles(t *testing.T) {
	for _, replacement := range []string{``, `"role":null,`} {
		st := openChildTestStore(t)
		id := createWithRole(t, st, testRoleSnapshot(RoleAccessReadOnly))
		path := st.TranscriptPath(id)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		rewritten := regexp.MustCompile(`"role":\{[^{}]*(\{[^{}]*\}[^{}]*)?\},?`).ReplaceAll(data, []byte(replacement))
		if string(rewritten) == string(data) {
			t.Fatalf("no role in %s", data)
		}
		if err := os.WriteFile(path, rewritten, 0o600); err != nil {
			t.Fatal(err)
		}
		meta, _, err := st.Load(id)
		if err != nil {
			t.Fatalf("rewrite %q: %v", replacement, err)
		}
		if !meta.Role.ReadOnly() {
			t.Fatalf("rewrite %q: the read-only role is gone after a write that did not know roles: %+v", replacement, meta.Role)
		}
	}
}

func roleFileOf(t *testing.T, st *Store, id string) string {
	t.Helper()
	return filepath.Join(filepath.Dir(st.TranscriptPath(id)), roleFileName)
}

// The role file is written with the session and holds its snapshot.
func TestRoleFileWrittenAtCreation(t *testing.T) {
	st := openChildTestStore(t)
	role := testRoleSnapshot(RoleAccessReadOnly)
	id := createWithRole(t, st, role)
	if _, err := os.Stat(roleFileOf(t, st, id)); err != nil {
		t.Fatalf("role file: %v", err)
	}
	if got := mustRole(t, st, id); !roleEqual(got, role) {
		t.Fatalf("role = %+v", got)
	}
	plain, err := st.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(roleFileOf(t, st, plain)); !os.IsNotExist(err) {
		t.Fatalf("a session without a role has a role file: %v", err)
	}
}

// A role file that cannot be decoded reads as a damaged, read-only role, not
// as no role.
func TestDamagedRoleFileReadsReadOnly(t *testing.T) {
	for _, content := range []string{``, `not json`, `null`, `[]`, `{"name":"no id"}`, `{"id":"x","avatar":"bad"}`} {
		st := openChildTestStore(t)
		id := createWithRole(t, st, testRoleSnapshot(RoleAccessDefault))
		if err := os.WriteFile(roleFileOf(t, st, id), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		role := mustRole(t, st, id)
		if role == nil || !role.Damaged || !role.ReadOnly() {
			t.Fatalf("role file %q: role = %+v", content, role)
		}
		meta, err := st.Meta(id)
		if err != nil {
			t.Fatal(err)
		}
		if !meta.Role.ReadOnly() {
			t.Fatalf("role file %q: Meta role = %+v", content, meta.Role)
		}
		// A later write keeps the session readable and the role file as is.
		if err := st.SetTitle(id, "renamed"); err != nil {
			t.Fatalf("role file %q: write: %v", content, err)
		}
		if data, err := os.ReadFile(roleFileOf(t, st, id)); err != nil || string(data) != content {
			t.Fatalf("role file %q rewritten to %q (%v)", content, data, err)
		}
	}
}

// When the role file and the transcript disagree, the role file wins.
func TestRoleFileWinsOverTranscript(t *testing.T) {
	st := openChildTestStore(t)
	id := createWithRole(t, st, testRoleSnapshot(RoleAccessReadOnly))
	path := st.TranscriptPath(id)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := regexp.MustCompile(`"access":"readonly"`).ReplaceAll(data, []byte(`"access":"default"`))
	if string(changed) == string(data) {
		t.Fatalf("no access in %s", data)
	}
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if role := mustRole(t, st, id); !role.ReadOnly() || role.Access != RoleAccessReadOnly {
		t.Fatalf("role = %+v", role)
	}
	// The next write puts the role file's snapshot back into the transcript.
	if err := st.SetTitle(id, "renamed"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || !regexp.MustCompile(`"access":"readonly"`).Match(data) {
		t.Fatalf("transcript after write: %s (%v)", data, err)
	}
}

// A session created before the role file existed keeps the role in its
// transcript; the next write backfills the role file.
func TestRoleFromTranscriptWithoutRoleFile(t *testing.T) {
	st := openChildTestStore(t)
	role := testRoleSnapshot(RoleAccessReadOnly)
	id := createWithRole(t, st, role)
	if err := os.Remove(roleFileOf(t, st, id)); err != nil {
		t.Fatal(err)
	}
	if got := mustRole(t, st, id); !roleEqual(got, role) {
		t.Fatalf("role = %+v", got)
	}
	if err := st.SetTitle(id, "renamed"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(roleFileOf(t, st, id)); err != nil {
		t.Fatalf("role file not backfilled: %v", err)
	}
	if got := mustRole(t, st, id); !roleEqual(got, role) {
		t.Fatalf("role after backfill = %+v", got)
	}
}

// The summary cache follows the role file even when the transcript is
// unchanged.
func TestSummaryFollowsRoleFile(t *testing.T) {
	st := openChildTestStore(t)
	id := createWithRole(t, st, testRoleSnapshot(RoleAccessDefault))
	if meta, err := st.Meta(id); err != nil || meta.Role.ReadOnly() {
		t.Fatalf("meta = %+v %v", meta.Role, err)
	}
	if err := os.WriteFile(roleFileOf(t, st, id), []byte(`{"id":"reviewer","name":"Reviewer","prompt":"p","access":"readonly"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if meta, err := st.Meta(id); err != nil || !meta.Role.ReadOnly() {
		t.Fatalf("meta after role file change = %+v %v", meta.Role, err)
	}
}

// Forks do not inherit a role, so they get no role file; deleting a session
// leaves none behind.
func TestRoleFileNotCopiedAndRemovedWithSession(t *testing.T) {
	st := openChildTestStore(t)
	id := createWithRole(t, st, testRoleSnapshot(RoleAccessReadOnly))
	if err := st.Save(id, 0, nil, "m", "p"); err != nil {
		t.Fatal(err)
	}
	fork, err := st.Fork(id, 0, "fork")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(roleFileOf(t, st, fork)); !os.IsNotExist(err) {
		t.Fatalf("fork has a role file: %v", err)
	}
	if role := mustRole(t, st, fork); role != nil {
		t.Fatalf("fork role = %+v", role)
	}
	dir := filepath.Dir(st.TranscriptPath(id))
	if err := st.Delete(id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("session directory left after delete: %v", err)
	}
}
