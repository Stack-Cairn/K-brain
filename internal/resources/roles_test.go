package resources

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func testRole(id string) Role {
	return Role{ID: id, Name: "Reviewer " + id, Description: "Reviews changes", Prompt: "Review carefully.", Enabled: true}
}

func openTestRoles(t *testing.T, root string) *RoleStore {
	t.Helper()
	store, err := OpenRoles(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func ptr[T any](v T) *T { return &v }

func TestRoleStoreCRUDAndRevisions(t *testing.T) {
	root := t.TempDir()
	store := openTestRoles(t, root)
	state, err := store.Snapshot()
	if err != nil || state.Revision != 0 || len(state.Roles) != 0 {
		t.Fatalf("empty table = %+v, %v", state, err)
	}
	reviewer := testRole("reviewer")
	reviewer.Avatar = &RoleAvatar{Glyph: "🧐", Color: "blue", Icon: "3d-shield-check"}
	reviewer.Model = &RoleModel{Provider: "p", Model: "m", Reasoning: "high"}
	reviewer.Access = RoleAccessReadOnly
	state, err = store.Create(reviewer, ptr(uint64(0)))
	if err != nil || state.Revision != 1 || len(state.Roles) != 1 {
		t.Fatalf("create = %+v, %v", state, err)
	}
	// Several roles may be enabled at once.
	state, err = store.Create(testRole("writer"), nil)
	if err != nil || state.Revision != 2 || !state.Roles[0].Enabled || !state.Roles[1].Enabled {
		t.Fatalf("second enabled role = %+v, %v", state, err)
	}
	// An empty ID gets a fresh one.
	generated := testRole("")
	state, err = store.Create(generated, nil)
	if err != nil || len(state.Roles) != 3 {
		t.Fatalf("generated id = %+v, %v", state, err)
	}
	got, found, err := store.Get("reviewer")
	if err != nil || !found || got.Avatar.Glyph != "🧐" || got.Model.Reasoning != "high" || !got.ReadOnly() {
		t.Fatalf("get = %+v %v %v", got, found, err)
	}
	if _, found, err := store.Get("../etc"); found || err != nil {
		t.Fatalf("bad id = %v %v", found, err)
	}

	state, err = store.Patch("reviewer", RolePatch{Name: ptr("Senior reviewer"), Enabled: ptr(false), Avatar: json.RawMessage("null"), BaseRevision: ptr(uint64(3))})
	if err != nil || state.Revision != 4 {
		t.Fatalf("patch = %+v, %v", state, err)
	}
	got, _, _ = store.Get("reviewer")
	if got.Name != "Senior reviewer" || got.Enabled || got.Avatar != nil || got.Model == nil || got.Prompt != "Review carefully." {
		t.Fatalf("patched = %+v", got)
	}
	state, err = store.Patch("reviewer", RolePatch{Model: json.RawMessage(`{"provider":"q","model":"n"}`), Access: ptr("")})
	if err != nil || state.Revision != 5 {
		t.Fatalf("patch model = %+v, %v", state, err)
	}
	if got, _, _ = store.Get("reviewer"); got.Model.Provider != "q" || got.ReadOnly() {
		t.Fatalf("patched model = %+v", got)
	}

	// A stale base revision is a conflict and changes nothing.
	if _, err := store.Replace([]Role{testRole("x")}, ptr(uint64(1))); !errors.Is(err, ErrRoleConflict) {
		t.Fatalf("stale replace = %v", err)
	}
	if _, err := store.Delete("writer", ptr(uint64(2))); !errors.Is(err, ErrRoleConflict) {
		t.Fatalf("stale delete = %v", err)
	}
	if _, err := store.Create(testRole("writer"), nil); !errors.Is(err, ErrRoleConflict) {
		t.Fatalf("duplicate create = %v", err)
	}
	state, err = store.Delete("writer", ptr(uint64(5)))
	if err != nil || state.Revision != 6 || len(state.Roles) != 2 {
		t.Fatalf("delete = %+v, %v", state, err)
	}
	if _, err := store.Delete("writer", nil); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("delete twice = %v", err)
	}
	if _, err := store.Patch("writer", RolePatch{Name: ptr("x")}); !errors.Is(err, ErrRoleNotFound) {
		t.Fatalf("patch deleted = %v", err)
	}
	state, err = store.Replace([]Role{testRole("b"), testRole("a")}, ptr(uint64(6)))
	if err != nil || state.Revision != 7 || state.Roles[0].ID != "a" || state.Roles[1].ID != "b" {
		t.Fatalf("replace = %+v, %v", state, err)
	}

	// Another store on the same directory (another process) sees the table.
	other := openTestRoles(t, root)
	if state, err := other.Snapshot(); err != nil || state.Revision != 7 || len(state.Roles) != 2 {
		t.Fatalf("second store = %+v, %v", state, err)
	}
	if _, err := os.Stat(filepath.Join(root, "roles.json")); err != nil {
		t.Fatal(err)
	}
}

func TestRoleStoreValidation(t *testing.T) {
	store := openTestRoles(t, t.TempDir())
	long := func(n int) string { return strings.Repeat("字", n) }
	cases := map[string]func(*Role){
		"bad id":             func(r *Role) { r.ID = "a/b" },
		"long id":            func(r *Role) { r.ID = strings.Repeat("a", 65) },
		"empty name":         func(r *Role) { r.Name = "  " },
		"long name":          func(r *Role) { r.Name = long(41) },
		"name newline":       func(r *Role) { r.Name = "a\nb" },
		"name bidi":          func(r *Role) { r.Name = "a‮b" },
		"name zero width":    func(r *Role) { r.Name = "a​b" },
		"long description":   func(r *Role) { r.Description = long(201) },
		"description NUL":    func(r *Role) { r.Description = "a\x00" },
		"long prompt":        func(r *Role) { r.Prompt = long(20001) },
		"prompt escape":      func(r *Role) { r.Prompt = "a\x1b[31m" },
		"access":             func(r *Role) { r.Access = "write" },
		"color":              func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "A", Color: "#ff0000"} },
		"empty glyph":        func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "", Color: "red"} },
		"long glyph":         func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "abcdefghi", Color: "red"} },
		"icon uppercase":     func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "A", Color: "red", Icon: "Rocket"} },
		"icon path":          func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "A", Color: "red", Icon: "../rocket"} },
		"icon double hyphen": func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "A", Color: "red", Icon: "rocket--2"} },
		"icon edge hyphen":   func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "A", Color: "red", Icon: "rocket-"} },
		"icon too long":      func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "A", Color: "red", Icon: strings.Repeat("a", 65)} },
		"icon without glyph": func(r *Role) { r.Avatar = &RoleAvatar{Color: "red", Icon: "rocket"} },
		"glyph bidi":         func(r *Role) { r.Avatar = &RoleAvatar{Glyph: "‮A", Color: "red"} },
		"model without name": func(r *Role) { r.Model = &RoleModel{Provider: "p"} },
		"model reasoning":    func(r *Role) { r.Model = &RoleModel{Model: "m", Reasoning: "huge"} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			role := testRole("ok")
			mutate(&role)
			_, err := store.Create(role, nil)
			var invalid *RoleInvalidError
			if !errors.As(err, &invalid) {
				t.Fatalf("err = %v", err)
			}
		})
	}
	// Edge values that are allowed.
	role := testRole(strings.Repeat("a", 64))
	role.Name, role.Description, role.Prompt = long(40), long(198)+"\n\t", long(20000)
	role.Avatar = &RoleAvatar{Glyph: "👩‍💻", Color: "teal", Icon: strings.Repeat("a", 64)}
	role.Access = RoleAccessDefault
	if _, err := store.Create(role, nil); err != nil {
		t.Fatal(err)
	}
	many := make([]Role, MaxRoles+1)
	for i := range many {
		many[i] = testRole(fmt.Sprintf("r%d", i))
	}
	if _, err := store.Replace(many, nil); err == nil {
		t.Fatal("more than MaxRoles accepted")
	}
	if _, err := store.Replace([]Role{testRole("d"), testRole("d")}, nil); err == nil {
		t.Fatal("duplicate IDs accepted")
	}
	if _, err := store.Patch(strings.Repeat("a", 64), RolePatch{Avatar: json.RawMessage(`{"glyph":"A","color":"red","x":1}`)}); err == nil {
		t.Fatal("unknown avatar field accepted")
	}
}

// A corrupt roles.json reads as an empty table; the next write moves it aside
// and rebuilds the table with a revision no earlier client holds.
func TestRoleStoreCorruptFileIsQuarantined(t *testing.T) {
	root := t.TempDir()
	store := openTestRoles(t, root)
	if _, err := store.Create(testRole("a"), nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "roles.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil || state.Revision != 0 || len(state.Roles) != 0 {
		t.Fatalf("corrupt snapshot = %+v, %v", state, err)
	}
	// Get reports the damage instead of "not found".
	if _, _, err := store.Get("a"); !errors.Is(err, ErrRolesCorrupt) {
		t.Fatalf("corrupt get = %v", err)
	}
	// A client that read revision 1 before the damage is refused.
	if _, err := store.Create(testRole("b"), ptr(uint64(1))); !errors.Is(err, ErrRoleConflict) {
		t.Fatalf("stale base on corrupt file = %v", err)
	}
	state, err = store.Snapshot()
	if err != nil || state.Revision < 1000 || len(state.Roles) != 0 {
		t.Fatalf("rebuilt table = %+v, %v", state, err)
	}
	state, err = store.Create(testRole("b"), &state.Revision)
	if err != nil || len(state.Roles) != 1 {
		t.Fatalf("create after rebuild = %+v, %v", state, err)
	}
	matches, _ := filepath.Glob(path + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("quarantined files = %v", matches)
	}
	// A file that parses but has an entry breaking the rules is not corrupt:
	// the entry is left out (see roles_unknown_test.go).
	if err := os.WriteFile(path, []byte(`{"revision":3,"roles":[{"id":"x/y","name":"n"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found, err := store.Get("x"); err != nil || found {
		t.Fatalf("invalid stored role = %v %v", found, err)
	}
	// A wrong top-level shape is corrupt.
	if err := os.WriteFile(path, []byte(`{"revision":3,"roles":{"x":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Get("x"); !errors.Is(err, ErrRolesCorrupt) {
		t.Fatalf("wrong shape = %v", err)
	}
}

// Stores on one directory stand for backend processes sharing a data root:
// concurrent writes all land, and each revision is used once.
func TestRoleStoreConcurrentWriters(t *testing.T) {
	root := t.TempDir()
	stores := []*RoleStore{openTestRoles(t, root), openTestRoles(t, root), openTestRoles(t, root)}
	const perStore = 10
	var wg sync.WaitGroup
	revisions := make(chan uint64, len(stores)*perStore)
	for i, store := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range perStore {
				state, err := store.Create(testRole(fmt.Sprintf("s%d-%d", i, j)), nil)
				if err != nil {
					t.Error(err)
					return
				}
				revisions <- state.Revision
			}
		}()
	}
	wg.Wait()
	close(revisions)
	seen := map[uint64]bool{}
	for revision := range revisions {
		if seen[revision] {
			t.Fatalf("revision %d used twice", revision)
		}
		seen[revision] = true
	}
	state, err := stores[0].Snapshot()
	if err != nil || len(state.Roles) != len(stores)*perStore || state.Revision != uint64(len(stores)*perStore) {
		t.Fatalf("final = %d roles at %d, %v", len(state.Roles), state.Revision, err)
	}

	// The same role created, patched and deleted from several stores at once:
	// exactly one create succeeds, and a delete leaves nothing behind.
	var created, conflicts int
	var mu sync.Mutex
	for _, store := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := store.Create(testRole("same"), nil)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				created++
			case errors.Is(err, ErrRoleConflict):
				conflicts++
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if created != 1 || conflicts != len(stores)-1 {
		t.Fatalf("created %d, conflicts %d", created, conflicts)
	}
	var deleted, missing int
	for _, store := range stores {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := store.Delete("same", nil)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				deleted++
			case errors.Is(err, ErrRoleNotFound):
				missing++
			default:
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if deleted != 1 || missing != len(stores)-1 {
		t.Fatalf("deleted %d, missing %d", deleted, missing)
	}
}
