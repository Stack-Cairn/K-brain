package resources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// the phase 4 fix keeps entries this version does not accept, so a
// table written by a newer K-brain survives this version's writes. An entry
// this version does accept but that carries a field added later (a newer
// restriction, say) is decoded without it, used without it, and the next
// write of any other role drops the field from the file for good.
func TestNewerFieldOfKnownRoleSurvivesAnotherRolesWrite(t *testing.T) {
	root := t.TempDir()
	store := openTestRoles(t, root)
	data := `{"revision":5,"roles":[` +
		`{"id":"keep","name":"Keep","description":"","prompt":"p","enabled":true,"access":"readonly","future_limits":{"network":"off"}}]}`
	if err := os.WriteFile(filepath.Join(root, "roles.json"), []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(testRole("other"), nil); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(filepath.Join(root, "roles.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), `"future_limits"`) {
		t.Fatalf("writing role other dropped a field of role keep that this version does not know:\n%s", after)
	}
}
