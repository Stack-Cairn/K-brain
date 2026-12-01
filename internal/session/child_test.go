package session

import (
	"errors"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

func openChildTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestCreateChildRecordsParentAndInheritsCWD(t *testing.T) {
	st := openChildTestStore(t)
	parent, err := st.Create("/work/parent", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateChild(parent, "", "", "m2", "p2")
	if err != nil {
		t.Fatal(err)
	}
	meta, _, err := st.Load(child)
	if err != nil {
		t.Fatal(err)
	}
	if meta.ParentSessionID != parent || meta.Origin != OriginUser {
		t.Fatalf("child meta parent=%q origin=%q", meta.ParentSessionID, meta.Origin)
	}
	if meta.CWD != "/work/parent" || meta.Model != "m2" || meta.Provider != "p2" {
		t.Fatalf("child meta cwd=%q model=%q provider=%q", meta.CWD, meta.Model, meta.Provider)
	}

	explicit, err := st.CreateChild(parent, OriginUser, "/work/other", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if meta, _, _ := st.Load(explicit); meta.CWD != "/work/other" {
		t.Fatalf("explicit cwd = %q", meta.CWD)
	}

	// The parent itself is untouched.
	if meta, _, _ := st.Load(parent); meta.ParentSessionID != "" || meta.Origin != "" {
		t.Fatalf("parent meta changed: %+v", meta)
	}
}

func TestCreateChildRejectsModelOrigin(t *testing.T) {
	st := openChildTestStore(t)
	parent, _ := st.Create("/w", "m", "p")
	if _, err := st.CreateChild(parent, OriginModel, "", "m", "p"); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("origin model: err = %v", err)
	}
}

func TestCreateChildAllowsThreeLevelsAndRejectsTheFourth(t *testing.T) {
	st := openChildTestStore(t)
	root, _ := st.Create("/w", "m", "p")
	child, err := st.CreateChild(root, OriginUser, "", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	grandchild, err := st.CreateChild(child, OriginUser, "", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateChild(grandchild, OriginUser, "", "m", "p"); !errors.Is(err, ErrChildDepth) {
		t.Fatalf("fourth level: err = %v", err)
	}
	for id, want := range map[string]int{root: 0, child: 1, grandchild: 2} {
		got, err := st.Depth(id)
		if err != nil || got != want {
			t.Fatalf("Depth(%s) = %d, %v; want %d", id, got, err, want)
		}
	}
}

func TestCreateChildRejectsMissingParent(t *testing.T) {
	st := openChildTestStore(t)
	for _, parent := range []string{"deadbeef", "../escape", ""} {
		if _, err := st.CreateChild(parent, OriginUser, "/w", "m", "p"); !errors.Is(err, ErrParentNotFound) {
			t.Fatalf("parent %q: err = %v", parent, err)
		}
	}
	if ids, err := st.ids(); err != nil || len(ids) != 0 {
		t.Fatalf("a rejected child left sessions behind: %v, %v", ids, err)
	}
}

func TestCreateChildRejectsSubagentParent(t *testing.T) {
	st := openChildTestStore(t)
	parent, _ := st.Create("/w", "m", "p")
	subagent, err := st.SaveSubagentTranscript(parent, "task1", []ai.Message{{Role: "user", Content: "subtask"}}, "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateChild(subagent, OriginUser, "", "m", "p"); !errors.Is(err, ErrParentHidden) {
		t.Fatalf("subagent parent: err = %v", err)
	}
}

func TestDepthStopsAtDeletedParent(t *testing.T) {
	st := openChildTestStore(t)
	root, _ := st.Create("/w", "m", "p")
	child, _ := st.CreateChild(root, OriginUser, "", "m", "p")
	grandchild, _ := st.CreateChild(child, OriginUser, "", "m", "p")
	if err := st.Delete(child); err != nil {
		t.Fatal(err)
	}
	if got, err := st.Depth(grandchild); err != nil || got != 0 {
		t.Fatalf("Depth after parent deletion = %d, %v; want 0", got, err)
	}
	// The relation itself stays.
	if meta, _, _ := st.Load(grandchild); meta.ParentSessionID != child {
		t.Fatalf("parent id dropped: %q", meta.ParentSessionID)
	}
	if _, err := st.Depth("deadbeef"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Depth of a missing session: err = %v", err)
	}
}

func TestChildrenOfListsDirectChildrenNewestFirst(t *testing.T) {
	st := openChildTestStore(t)
	root, _ := st.Create("/w", "m", "p")
	older, _ := st.CreateChild(root, OriginUser, "", "m", "p")
	time.Sleep(10 * time.Millisecond)
	newer, _ := st.CreateChild(root, OriginUser, "", "m", "p")
	grandchild, _ := st.CreateChild(older, OriginUser, "", "m", "p")
	other, _ := st.Create("/w", "m", "p")
	if _, err := st.SaveSubagentTranscript(root, "task1", []ai.Message{{Role: "user", Content: "subtask"}}, "m", "p"); err != nil {
		t.Fatal(err)
	}

	children, err := st.ChildrenOf(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(children) != 2 || children[0].ID != newer || children[1].ID != older {
		t.Fatalf("ChildrenOf(root) = %v", metaIDs(children))
	}
	if children, _ := st.ChildrenOf(older); len(children) != 1 || children[0].ID != grandchild {
		t.Fatalf("ChildrenOf(older) = %v", metaIDs(children))
	}
	if children, _ := st.ChildrenOf(other); len(children) != 0 {
		t.Fatalf("ChildrenOf(other) = %v", metaIDs(children))
	}

	// Writing to the older child moves it to the front.
	time.Sleep(10 * time.Millisecond)
	if err := st.Save(older, 0, []ai.Message{{Role: "user", Content: "hi"}}, "m", "p"); err != nil {
		t.Fatal(err)
	}
	if children, _ := st.ChildrenOf(root); len(children) != 2 || children[0].ID != older {
		t.Fatalf("ChildrenOf(root) after update = %v", metaIDs(children))
	}
}

func TestSummaryChangeTracksChildFields(t *testing.T) {
	base := summaryEntry{meta: Meta{ID: "a"}}
	changed := base
	changed.meta.ParentSessionID = "p"
	if summaryProjectionEqual(base, changed) {
		t.Fatal("parent_session_id change was not seen")
	}
	changed = base
	changed.meta.Origin = OriginUser
	if summaryProjectionEqual(base, changed) {
		t.Fatal("origin change was not seen")
	}
}

func metaIDs(metas []Meta) []string {
	ids := make([]string, 0, len(metas))
	for _, meta := range metas {
		ids = append(ids, meta.ID)
	}
	return ids
}
