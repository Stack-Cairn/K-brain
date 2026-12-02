package session

import (
	"context"
	"testing"
)

// a store whose summary cache saw "nothing named" must still clear a
// list another process wrote since (SetNamedRoles skips the write when the
// cached metadata already equals the new list).
func TestSetNamedRolesClearsAcrossStoresWithWarmCache(t *testing.T) {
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
	id, err := first.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	// Warm the first store's summary cache with an empty list.
	if _, err := first.SummarySnapshot(context.Background()); err != nil {
		t.Fatal(err)
	}
	if meta, err := first.Meta(id); err != nil || len(meta.NamedRoles) != 0 {
		t.Fatalf("meta = %+v %v", meta.NamedRoles, err)
	}
	if _, err := second.SetNamedRoles(id, []string{"alpha"}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.SetNamedRoles(id, nil); err != nil {
		t.Fatal(err)
	}
	meta, err := second.Meta(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(meta.NamedRoles) != 0 {
		t.Fatalf("named roles outlived the next message: %v", meta.NamedRoles)
	}
	// And a take through the warm store sees the other store's list.
	if _, err := second.SetNamedRoles(id, []string{"beta"}); err != nil {
		t.Fatal(err)
	}
	if taken, err := first.TakeNamedRole(id, "beta"); err != nil || !taken {
		t.Fatalf("take = %v %v", taken, err)
	}
	if taken, err := second.TakeNamedRole(id, "beta"); err != nil || taken {
		t.Fatalf("second take = %v %v", taken, err)
	}
}

// a child session (and a fork) never starts with the parent's named
// roles.
func TestNamedRolesNotCopiedToChildOrFork(t *testing.T) {
	st := openChildTestStore(t)
	parent, err := st.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetNamedRoles(parent, []string{"alpha", "beta"}); err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateChildWith(parent, OriginModel, "", "m", "p", nil)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := st.Fork(parent, 0, "fork")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{child, fork} {
		meta, err := st.Meta(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(meta.NamedRoles) != 0 {
			t.Fatalf("%s starts with named roles %v", id, meta.NamedRoles)
		}
	}
}
