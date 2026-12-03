package session

import (
	"slices"
	"sync"
	"testing"
)

func TestNamedRolesSetAndTake(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	id, err := st.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if previous, err := st.SetNamedRoles(id, []string{"alpha", "beta"}); err != nil || len(previous) != 0 {
		t.Fatalf("set = %v %v", previous, err)
	}
	if taken, err := st.TakeNamedRole(id, "alpha"); err != nil || !taken {
		t.Fatalf("take alpha = %v %v", taken, err)
	}
	if taken, err := st.TakeNamedRole(id, "alpha"); err != nil || taken {
		t.Fatalf("second take alpha = %v %v", taken, err)
	}
	if taken, _ := st.TakeNamedRole(id, ""); taken {
		t.Fatal("empty role taken")
	}
	meta, err := st.Meta(id)
	if err != nil || !slices.Equal(meta.NamedRoles, []string{"beta"}) {
		t.Fatalf("meta = %v %v", meta.NamedRoles, err)
	}
	// A rewrite of the session (a title change) keeps them; a fork and a
	// child do not get them.
	if err := st.SetTitle(id, "renamed"); err != nil {
		t.Fatal(err)
	}
	if meta, _ := st.Meta(id); !slices.Equal(meta.NamedRoles, []string{"beta"}) {
		t.Fatalf("after rewrite = %v", meta.NamedRoles)
	}
	fork, err := st.Fork(id, 0, "fork")
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateChild(id, OriginModel, "", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{fork, child} {
		if meta, _ := st.Meta(other); len(meta.NamedRoles) != 0 {
			t.Fatalf("%s inherited %v", other, meta.NamedRoles)
		}
	}
	if previous, err := st.SetNamedRoles(id, nil); err != nil || !slices.Equal(previous, []string{"beta"}) {
		t.Fatalf("clear = %v %v", previous, err)
	}
	if meta, _ := st.Meta(id); meta.NamedRoles != nil {
		t.Fatalf("after clear = %#v", meta.NamedRoles)
	}
	if _, err := st.TakeNamedRole("missing", "alpha"); err == nil {
		t.Fatal("take on a missing session succeeded")
	}
}

// Two stores on one directory stand for two processes: of concurrent takes of
// one role exactly one succeeds.
func TestTakeNamedRoleOnceAcrossStores(t *testing.T) {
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
	if _, err := first.SetNamedRoles(id, []string{"alpha"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	taken := 0
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			st := first
			if i%2 == 1 {
				st = second
			}
			ok, err := st.TakeNamedRole(id, "alpha")
			if err != nil {
				t.Error(err)
			}
			if ok {
				mu.Lock()
				taken++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if taken != 1 {
		t.Fatalf("taken %d times", taken)
	}
}
