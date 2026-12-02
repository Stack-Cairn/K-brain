package session

import (
	"errors"
	"testing"
)

// A hand-edited parent cycle (A -> B -> A) and a self-parent must not hang
// Depth or CreateChild, and the depth limit still holds below them.
func TestReviewParentCycleIsBounded(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	cwd := t.TempDir()
	a, _ := store.Create(cwd, "m", "p")
	b, _ := store.Create(cwd, "m", "p")
	self, _ := store.Create(cwd, "m", "p")
	setParent := func(id, parent string) {
		t.Helper()
		if err := store.update(id, func(d *sessionData) error { d.Meta.ParentSessionID = parent; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	setParent(a, b)
	setParent(b, a)
	setParent(self, self)

	if d, err := store.Depth(a); err != nil || d != 1 {
		t.Fatalf("depth(a) = %d, %v", d, err)
	}
	if d, err := store.Depth(self); err != nil || d != 0 {
		t.Fatalf("depth(self) = %d, %v", d, err)
	}
	c, err := store.CreateChild(a, OriginUser, "", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CreateChild(c, OriginUser, "", "m", "p"); !errors.Is(err, ErrChildDepth) {
		t.Fatalf("child of depth-2 session under a cycle: %v", err)
	}
	kids, err := store.ChildrenOf(self)
	if err != nil || len(kids) != 1 || kids[0].ID != self {
		t.Fatalf("ChildrenOf(self) = %+v, %v", kids, err)
	}
}
