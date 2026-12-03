package resources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Final review of 29df36e: the strict decode must accept every shape the
// previous version (same Role struct, encodeRoles) wrote, and the shapes a
// hand-edited or older table may carry (null avatar/model, empty access,
// empty reasoning). Only a field this version does not know makes an entry
// unknown, nested fields included, and that entry survives writes.
func TestFinalReviewStrictDecodeKeepsPreviousTables(t *testing.T) {
	root := t.TempDir()
	store := openTestRoles(t, root)
	// What the previous version wrote through Create/Replace.
	written := []Role{
		{ID: "full", Name: "Full", Description: "d", Prompt: "p", Enabled: true, Avatar: &RoleAvatar{Glyph: "F", Color: "blue"}, Model: &RoleModel{Provider: "prov", Model: "m", Reasoning: "high"}, Access: RoleAccessReadOnly},
		{ID: "bare", Name: "Bare", Prompt: "p"},
		{ID: "dflt", Name: "Default", Prompt: "p", Enabled: true, Access: RoleAccessDefault, Model: &RoleModel{Model: "m"}},
	}
	if _, err := store.Replace(written, nil); err != nil {
		t.Fatal(err)
	}
	state, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Roles) != len(written) {
		t.Fatalf("roles written by the previous layout = %d, want %d", len(state.Roles), len(written))
	}
	// Hand-written shapes of the same fields.
	data := `{"revision":9,"roles":[` +
		`{"id":"nulls","name":"Nulls","description":"","prompt":"p","enabled":true,"avatar":null,"model":null,"access":""},` +
		`{"id":"emptyreason","name":"R","description":"","prompt":"p","enabled":true,"model":{"provider":"","model":"m","reasoning":""}},` +
		`{"id":"nested","name":"N","description":"","prompt":"p","enabled":true,"model":{"provider":"x","model":"m","budget":5}}]}`
	if err := os.WriteFile(filepath.Join(root, "roles.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	state, err = store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, role := range state.Roles {
		ids = append(ids, role.ID)
	}
	if strings.Join(ids, ",") != "nulls,emptyreason" {
		t.Fatalf("visible roles = %v", ids)
	}
	if _, err := store.Create(testRole("other"), nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(root, "roles.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), `"budget":5`) {
		t.Fatalf("the entry with an unknown nested field was not kept:\n%s", after)
	}
}
