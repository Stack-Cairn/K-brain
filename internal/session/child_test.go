package session

import (
	"errors"
	"os"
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

func TestCreateChildOrigins(t *testing.T) {
	st := openChildTestStore(t)
	parent, _ := st.Create("/w", "m", "p")
	if _, err := st.CreateChild(parent, "robot", "", "m", "p"); !errors.Is(err, ErrInvalidOrigin) {
		t.Fatalf("unknown origin: err = %v", err)
	}
	id, err := st.CreateChildWith(parent, OriginModel, "", "m", "p", func(meta *Meta) {
		meta.Title = "Fix typos"
		meta.Delegation = &Delegation{Brief: "find typos", Initiation: "instructed", ClientRequestID: "child-x-task", State: DelegationRunning}
	})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := st.Meta(id)
	if err != nil || meta.Origin != OriginModel || meta.Title != "Fix typos" || meta.Delegation == nil || meta.Delegation.Brief != "find typos" {
		t.Fatalf("model child meta = %+v, %v", meta, err)
	}
}

func TestFinishDelegationOnlyForItsRun(t *testing.T) {
	st := openChildTestStore(t)
	parent, _ := st.Create("/w", "m", "p")
	id, err := st.CreateChildWith(parent, OriginModel, "", "m", "p", func(meta *Meta) {
		meta.Delegation = &Delegation{Brief: "b", Initiation: "suggested", ClientRequestID: "child-task", State: DelegationRunning}
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := st.FinishDelegation(id, "another-run"); err != nil || changed {
		t.Fatalf("finish with another run = %v, %v", changed, err)
	}
	if changed, err := st.FinishDelegation(id, "child-task"); err != nil || !changed {
		t.Fatalf("finish = %v, %v", changed, err)
	}
	if changed, err := st.FinishDelegation(id, "child-task"); err != nil || changed {
		t.Fatalf("second finish = %v, %v", changed, err)
	}
	if meta, _ := st.Meta(id); meta.Delegation.State != DelegationFinished {
		t.Fatalf("state = %q", meta.Delegation.State)
	}
	if changed, err := st.FinishDelegation(parent, "child-task"); err != nil || changed {
		t.Fatalf("finish without delegation = %v, %v", changed, err)
	}
}

// A delegation another backend wrote as interrupted while its run was starting
// becomes finished when that run ends; another run's id still leaves it.
func TestFinishDelegationSettlesInterrupted(t *testing.T) {
	st := openChildTestStore(t)
	parent, _ := st.Create("/w", "m", "p")
	started := time.Now().UTC().Truncate(time.Second)
	id, err := st.CreateChildWith(parent, OriginModel, "", "m", "p", func(meta *Meta) {
		meta.Delegation = &Delegation{Brief: "b", Initiation: "suggested", ClientRequestID: "child-task", State: DelegationInterrupted, StartedAt: started}
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := st.FinishDelegation(id, "another-run"); err != nil || changed {
		t.Fatalf("finish with another run = %v, %v", changed, err)
	}
	if changed, err := st.FinishDelegation(id, "child-task"); err != nil || !changed {
		t.Fatalf("finish = %v, %v", changed, err)
	}
	meta, _ := st.Meta(id)
	if meta.Delegation.State != DelegationFinished || !meta.Delegation.StartedAt.Equal(started) {
		t.Fatalf("delegation = %+v", meta.Delegation)
	}
}

func TestSetLastRunSkipsEqualWrites(t *testing.T) {
	st := openChildTestStore(t)
	id, _ := st.Create("/w", "m", "p")
	run := LastRunOptions{Options: []byte(`{"mode":"agent"}`), Model: "m", Provider: "p"}
	if err := st.SetLastRun(id, run); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(st.TranscriptPath(id))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetLastRun(id, run); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(st.TranscriptPath(id))
	if !after.ModTime().Equal(before.ModTime()) || after.Size() != before.Size() {
		t.Fatal("an equal last run rewrote the transcript")
	}
	meta, _ := st.Meta(id)
	if meta.LastRun == nil || string(meta.LastRun.Options) != `{"mode":"agent"}` || meta.LastRun.Model != "m" {
		t.Fatalf("last run = %+v", meta.LastRun)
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
