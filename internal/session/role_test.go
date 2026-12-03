package session

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

func testRoleSnapshot(access string) *RoleSnapshot {
	return &RoleSnapshot{ID: "reviewer", Name: "Reviewer", Avatar: &RoleAvatar{Glyph: "R", Color: "blue"}, Prompt: "Review only.", Access: access}
}

func createWithRole(t *testing.T, st *Store, role *RoleSnapshot) string {
	t.Helper()
	id, err := st.CreateWith(t.TempDir(), "m", "p", func(meta *Meta) { meta.Role = role })
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mustRole(t *testing.T, st *Store, id string) *RoleSnapshot {
	t.Helper()
	meta, _, err := st.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	return meta.Role
}

func TestRoleSnapshotReadOnly(t *testing.T) {
	cases := []struct {
		role *RoleSnapshot
		want bool
	}{
		{nil, false},
		{&RoleSnapshot{}, false},
		{&RoleSnapshot{Access: RoleAccessDefault}, false},
		{&RoleSnapshot{Access: RoleAccessReadOnly}, true},
		// A value this version does not know fails closed.
		{&RoleSnapshot{Access: "restricted"}, true},
		{&RoleSnapshot{Damaged: true}, true},
	}
	for _, tc := range cases {
		if got := tc.role.ReadOnly(); got != tc.want {
			t.Fatalf("%+v ReadOnly = %v", tc.role, got)
		}
	}
}

// The role is in the write that creates the session; every later write keeps
// it, whatever it changes.
func TestRoleSurvivesEveryMetadataWrite(t *testing.T) {
	st := openChildTestStore(t)
	role := testRoleSnapshot(RoleAccessReadOnly)
	id := createWithRole(t, st, role)
	steps := map[string]func() error{
		"title":   func() error { return st.SetTitle(id, "renamed") },
		"pin":     func() error { return st.SetPinned(id, true) },
		"archive": func() error { return st.SetArchived(id, true) },
		"goal":    func() error { return st.SetGoal(id, "goal") },
		"model":   func() error { return st.SetModel(id, "m2", "p2") },
		"effort":  func() error { return st.SetEffort(id, "high") },
		"tags":    func() error { return st.SetTags(id, []string{"a"}) },
		"share":   func() error { return st.SetShared(id, "tok", true, false) },
		"save": func() error {
			return st.Save(id, 0, []ai.Message{{Role: "user", Content: "hi"}, {Role: "assistant", Content: "ok"}}, "m", "p")
		},
		"replace": func() error {
			return st.ReplaceFrom(id, 1, []ai.Message{{Role: "assistant", Content: "edited"}}, "m", "p")
		},
		"truncate": func() error { return st.DeleteFrom(id, 1) },
		"clear":    func() error { return st.ClearMessages(id) },
		"last run": func() error { return st.SetLastRun(id, LastRunOptions{Options: []byte(`{}`), Model: "m"}) },
		"held":     func() error { _, err := st.SetChildReportsHeld(id, true); return err },
	}
	for name, step := range steps {
		if err := step(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := mustRole(t, st, id); !roleEqual(got, role) {
			t.Fatalf("after %s role = %+v", name, got)
		}
	}
}

func TestRoleCannotBeSetChangedOrRemoved(t *testing.T) {
	st := openChildTestStore(t)
	withRole := createWithRole(t, st, testRoleSnapshot(RoleAccessReadOnly))
	plain, err := st.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	changes := []struct {
		id     string
		change func(*Meta)
	}{
		{withRole, func(m *Meta) { m.Role = nil }},
		{withRole, func(m *Meta) { m.Role.Access = RoleAccessDefault }},
		{withRole, func(m *Meta) { m.Role = testRoleSnapshot(""); m.Role.ID = "other" }},
		{withRole, func(m *Meta) { m.Role.Avatar = nil }},
		{plain, func(m *Meta) { m.Role = testRoleSnapshot("") }},
	}
	for i, c := range changes {
		err := st.update(c.id, func(d *sessionData) error { c.change(&d.Meta); return nil })
		if !errors.Is(err, ErrRoleImmutable) {
			t.Fatalf("change %d = %v", i, err)
		}
	}
	if got := mustRole(t, st, withRole); !got.ReadOnly() || got.ID != "reviewer" {
		t.Fatalf("role after refused changes = %+v", got)
	}
	if got := mustRole(t, st, plain); got != nil {
		t.Fatalf("plain session gained %+v", got)
	}
}

func TestForkAndImportDoNotCarryOrChangeRoles(t *testing.T) {
	st := openChildTestStore(t)
	id := createWithRole(t, st, testRoleSnapshot(RoleAccessReadOnly))
	if err := st.Save(id, 0, []ai.Message{{Role: "user", Content: "hi"}}, "m", "p"); err != nil {
		t.Fatal(err)
	}
	fork, err := st.Fork(id, 1, "fork")
	if err != nil {
		t.Fatal(err)
	}
	if got := mustRole(t, st, fork); got != nil {
		t.Fatalf("fork role = %+v", got)
	}
	// An import cannot take over a session with a role, nor change its role.
	_, err = st.ImportOrUpdateHistory(id, "src", "f", "c", "", t.TempDir(), "m", "p", "t", time.Time{}, time.Time{}, false, false, false, "", []ai.Message{{Role: "user", Content: "x"}}, nil)
	if err == nil {
		t.Fatal("import over a role session succeeded")
	}
	if got := mustRole(t, st, id); !got.ReadOnly() {
		t.Fatalf("role after import = %+v", got)
	}
	// Imports create sessions without a role.
	if _, err := st.ImportHistory("imported", "src2", "f", "c", "", t.TempDir(), "m", "p", "t", time.Time{}, time.Time{}, false, false, false, "", []ai.Message{{Role: "user", Content: "x"}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := mustRole(t, st, "imported"); got != nil {
		t.Fatalf("imported role = %+v", got)
	}
}

func TestCreateChildWithRole(t *testing.T) {
	st := openChildTestStore(t)
	parent := createWithRole(t, st, testRoleSnapshot(""))
	child, err := st.CreateChildWith(parent, OriginUser, "", "m", "p", func(meta *Meta) { meta.Role = testRoleSnapshot(RoleAccessReadOnly) })
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Meta(child)
	if err != nil || meta.ParentSessionID != parent || !meta.Role.ReadOnly() {
		t.Fatalf("child = %+v, %v", meta, err)
	}
	// A child without a role does not inherit the parent's.
	other, err := st.CreateChild(parent, OriginUser, "", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if got := mustRole(t, st, other); got != nil {
		t.Fatalf("inherited role = %+v", got)
	}
	children, err := st.ChildrenOf(parent)
	if err != nil || len(children) != 2 {
		t.Fatalf("children = %+v, %v", children, err)
	}
}

var roleRecord = regexp.MustCompile(`"role":\{[^{}]*(\{[^{}]*\}[^{}]*)?\}`)

// A damaged snapshot keeps the session readable and read-only, and stays
// read-only once rewritten.
func TestDamagedRoleSnapshotReadsAsReadOnly(t *testing.T) {
	for name, replacement := range map[string]string{
		"wrong type":     `"role":"reviewer"`,
		"wrong field":    `"role":{"id":"reviewer","name":"Reviewer","access":5}`,
		"unknown access": `"role":{"id":"reviewer","name":"Reviewer","access":"superuser"}`,
	} {
		t.Run(name, func(t *testing.T) {
			st := openChildTestStore(t)
			id := createWithRole(t, st, testRoleSnapshot(RoleAccessDefault))
			path := st.TranscriptPath(id)
			// A session from before the role file: the transcript is the
			// only copy (the role file wins when present).
			if err := os.Remove(filepath.Join(filepath.Dir(path), roleFileName)); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !roleRecord.Match(data) {
				t.Fatalf("no role in %s", data)
			}
			if err := os.WriteFile(path, roleRecord.ReplaceAll(data, []byte(replacement)), 0o600); err != nil {
				t.Fatal(err)
			}
			role := mustRole(t, st, id)
			if role == nil || !role.ReadOnly() {
				t.Fatalf("damaged role = %+v", role)
			}
			if err := st.SetTitle(id, "still works"); err != nil {
				t.Fatal(err)
			}
			if again := mustRole(t, st, id); !again.ReadOnly() {
				t.Fatalf("rewritten role = %+v", again)
			}
			summary, err := st.Meta(id)
			if err != nil || !summary.Role.ReadOnly() {
				t.Fatalf("meta role = %+v, %v", summary.Role, err)
			}
		})
	}
}

func TestCloneMetaCopiesRole(t *testing.T) {
	meta := Meta{Role: testRoleSnapshot(RoleAccessReadOnly)}
	clone := cloneMeta(meta)
	clone.Role.Access, clone.Role.Avatar.Color = "", "red"
	if meta.Role.Access != RoleAccessReadOnly || meta.Role.Avatar.Color != "blue" {
		t.Fatalf("clone shares the role: %+v", meta.Role)
	}
}
