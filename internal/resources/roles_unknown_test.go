package resources

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// A roles.json that is valid JSON but holds one entry this version does not
// accept (an access value or color added later, or a table written by a newer
// K-brain) must not read as an empty table, and the next write of any role
// must not move the whole file aside.
func TestOneUnknownRoleValueDoesNotEmptyTheTable(t *testing.T) {
	root := t.TempDir()
	store := openTestRoles(t, root)
	if _, err := store.Create(testRole("keep"), nil); err != nil {
		t.Fatal(err)
	}
	data := `{"revision":5,"roles":[` +
		`{"id":"keep","name":"Keep","description":"","prompt":"p","enabled":true},` +
		`{"id":"future","name":"Future","description":"","prompt":"p","enabled":true,"access":"noexec"}]}`
	if err := os.WriteFile(filepath.Join(root, "roles.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Roles) == 0 {
		t.Fatalf("one entry with an unknown access value hid the whole table: %+v", state)
	}
	if _, err := store.Create(testRole("added"), nil); err != nil {
		t.Fatal(err)
	}
	if role, found, err := store.Get("keep"); err != nil || !found {
		t.Fatalf("role keep lost after the next write: %+v %v %v", role, found, err)
	}
}

const unknownEntry = `{"id":"future", "name":"Future","prompt":"p","enabled":true,"access":"noexec","later":{"x":[1, 2]}}`

func writeUnknownTable(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(root, "roles.json")
	data := `{"revision":5,"roles":[{"id":"keep","name":"Keep","description":"","prompt":"p","enabled":true},` + unknownEntry + `]}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func fileHasEntry(t *testing.T, path string) bool {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(data, []byte(unknownEntry))
}

// An unknown entry is hidden from reads and kept, byte for byte, by writes
// (create, patch, delete of another role, and a whole-table replace that does
// not name it).
func TestUnknownRoleKeptByWrites(t *testing.T) {
	root := t.TempDir()
	store := openTestRoles(t, root)
	path := writeUnknownTable(t, root)
	state, err := store.Snapshot()
	if err != nil || len(state.Roles) != 1 || state.Roles[0].ID != "keep" {
		t.Fatalf("snapshot = %+v %v", state, err)
	}
	if _, found, err := store.Get("future"); err != nil || found {
		t.Fatalf("get future = %v %v", found, err)
	}
	name := "Renamed"
	steps := map[string]func() error{
		"create": func() error { _, err := store.Create(testRole("added"), nil); return err },
		"patch":  func() error { _, err := store.Patch("keep", RolePatch{Name: &name}); return err },
		"delete": func() error { _, err := store.Delete("added", nil); return err },
		"replace": func() error {
			_, err := store.Replace([]Role{testRole("other")}, nil)
			return err
		},
	}
	for _, step := range []string{"create", "patch", "delete", "replace"} {
		if err := steps[step](); err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if !fileHasEntry(t, path) {
			data, _ := os.ReadFile(path)
			t.Fatalf("%s dropped or changed the unknown entry: %s", step, data)
		}
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 0 {
		t.Fatalf("file moved aside: %v", matches)
	}
	// Its ID is taken.
	if _, err := store.Create(testRole("future"), nil); !errors.Is(err, ErrRoleConflict) {
		t.Fatalf("create over an unknown entry = %v", err)
	}
}

// Deleting by ID removes an unknown entry; so does a replace that names it.
func TestUnknownRoleRemovedByIDOrReplace(t *testing.T) {
	root := t.TempDir()
	store := openTestRoles(t, root)
	path := writeUnknownTable(t, root)
	if _, err := store.Delete("future", nil); err != nil {
		t.Fatal(err)
	}
	if fileHasEntry(t, path) {
		t.Fatal("delete kept the unknown entry")
	}
	if _, err := store.Delete("future", nil); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("second delete = %v", err)
	}
	writeUnknownTable(t, root)
	state, err := store.Replace([]Role{testRole("future")}, nil)
	if err != nil || len(state.Roles) != 1 || state.Roles[0].ID != "future" {
		t.Fatalf("replace = %+v %v", state, err)
	}
	if fileHasEntry(t, path) {
		t.Fatal("replace with the same ID kept the unknown entry")
	}
	if _, found, err := store.Get("future"); err != nil || !found {
		t.Fatalf("get future = %v %v", found, err)
	}
}

// The role limit counts unknown entries.
func TestRoleLimitCountsUnknownEntries(t *testing.T) {
	root := t.TempDir()
	store := openTestRoles(t, root)
	var b bytes.Buffer
	b.WriteString(`{"revision":1,"roles":[`)
	for i := range MaxRoles {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, `{"id":"u%d","name":"U","prompt":"p","enabled":true,"access":"noexec"}`, i)
	}
	b.WriteString(`]}`)
	if err := os.WriteFile(filepath.Join(root, "roles.json"), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	var invalid *RoleInvalidError
	if _, err := store.Create(testRole("one-more"), nil); !errors.As(err, &invalid) {
		t.Fatalf("create past the limit = %v", err)
	}
	if _, err := store.Delete("u0", nil); err != nil {
		t.Fatalf("delete at the limit = %v", err)
	}
	if _, err := store.Create(testRole("one-more"), nil); err != nil {
		t.Fatalf("create after delete = %v", err)
	}
}
