package session

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

func childReportFamily(t *testing.T, st *Store) (parent, child string) {
	t.Helper()
	parent, err := st.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	child, err = st.CreateChild(parent, OriginUser, "", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	return parent, child
}

func report(child, state, text string, delegated bool, at time.Time) ChildReport {
	return ChildReport{ChildID: child, Title: "T " + child, State: state, Text: text, Delegated: delegated, At: at}
}

func TestChildReportsKeepNewestPerChildAndStickyDelegated(t *testing.T) {
	st := openChildTestStore(t)
	parent, child := childReportFamily(t, st)
	other, err := st.CreateChild(parent, OriginUser, "", "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	if err := st.PutChildReport(parent, report(child, ChildReportCompleted, "first", true, base)); err != nil {
		t.Fatal(err)
	}
	if err := st.PutChildReport(parent, report(other, ChildReportFailed, "other", false, base.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	// Three more rounds in the same child: only the newest stays, still delegated.
	for i := 2; i <= 4; i++ {
		if err := st.PutChildReport(parent, report(child, ChildReportCompleted, fmt.Sprintf("round %d", i), false, base.Add(time.Duration(i)*time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	// An older report never replaces a newer one.
	if err := st.PutChildReport(parent, report(child, ChildReportCancelled, "stale", false, base)); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PendingChildReports(parent)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 2 || pending[0].ChildID != other || pending[1].ChildID != child {
		t.Fatalf("pending = %+v", pending)
	}
	if got := pending[1]; got.Text != "round 4" || !got.Delegated || got.State != ChildReportCompleted {
		t.Fatalf("merged report = %+v", got)
	}
	taken, err := st.TakeChildReports(parent, 1)
	if err != nil || len(taken) != 1 || taken[0].ChildID != other {
		t.Fatalf("take 1 = %+v, %v", taken, err)
	}
	taken, err = st.TakeChildReports(parent, 0)
	if err != nil || len(taken) != 1 || taken[0].ChildID != child {
		t.Fatalf("take all = %+v, %v", taken, err)
	}
	if pending, _ := st.PendingChildReports(parent); len(pending) != 0 {
		t.Fatalf("pending after take = %+v", pending)
	}
	// Once taken, the next report of the child starts undelegated again.
	if err := st.PutChildReport(parent, report(child, ChildReportCompleted, "later", false, base.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if pending, _ := st.PendingChildReports(parent); len(pending) != 1 || pending[0].Delegated {
		t.Fatalf("pending after a new report = %+v", pending)
	}
}

func TestChildReportBoundsAndValidation(t *testing.T) {
	st := openChildTestStore(t)
	parent, child := childReportFamily(t, st)
	long := report(child, ChildReportCompleted, strings.Repeat("é", MaxChildReportTextChars+50), false, time.Now())
	long.Title = strings.Repeat("t", 500)
	if err := st.PutChildReport(parent, long); err != nil {
		t.Fatal(err)
	}
	pending, _ := st.PendingChildReports(parent)
	if len(pending) != 1 || len([]rune(pending[0].Text)) != MaxChildReportTextChars || len(pending[0].Title) != maxChildReportTitleChars {
		t.Fatalf("bounded report: text %d runes, title %d", len([]rune(pending[0].Text)), len(pending[0].Title))
	}
	for _, bad := range []ChildReport{
		report("../x", ChildReportCompleted, "", false, time.Now()),
		report(child, "running", "", false, time.Now()),
	} {
		if err := st.PutChildReport(parent, bad); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if err := st.PutChildReport("missing-parent", report(child, ChildReportCompleted, "", false, time.Now())); !errors.Is(err, ErrParentNotFound) {
		t.Fatalf("missing parent err = %v", err)
	}
	if err := st.PutChildReport(strings.Repeat("a", 300), report(child, ChildReportCompleted, "", false, time.Now())); !errors.Is(err, ErrParentNotFound) {
		t.Fatalf("over-long parent err = %v", err)
	}
	if _, err := st.PendingChildReports("missing-parent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("pending of missing parent err = %v", err)
	}
}

func TestReportChildRunMarksDelegationReported(t *testing.T) {
	st := openChildTestStore(t)
	parent, err := st.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	child, err := st.CreateChildWith(parent, OriginModel, "", "m", "p", func(meta *Meta) {
		meta.Delegation = &Delegation{ClientRequestID: "child-x-task", State: DelegationFinished}
	})
	if err != nil {
		t.Fatal(err)
	}
	// Another request id leaves the delegation alone.
	if err := st.ReportChildRun(parent, report(child, ChildReportCompleted, "a", false, time.Now()), "other"); err != nil {
		t.Fatal(err)
	}
	if meta, _ := st.Meta(child); meta.Delegation.State != DelegationFinished {
		t.Fatalf("state after another request = %q", meta.Delegation.State)
	}
	if err := st.ReportChildRun(parent, report(child, ChildReportCompleted, "b", true, time.Now()), "child-x-task"); err != nil {
		t.Fatal(err)
	}
	if meta, _ := st.Meta(child); meta.Delegation.State != DelegationReported {
		t.Fatalf("state = %q", meta.Delegation.State)
	}
	// FinishDelegation never moves a reported delegation back.
	if changed, err := st.FinishDelegation(child, "child-x-task"); err != nil || changed {
		t.Fatalf("finish after report = %v, %v", changed, err)
	}
}

func TestRemoveChildReportsKeepsNewerReport(t *testing.T) {
	st := openChildTestStore(t)
	parent, child := childReportFamily(t, st)
	old := report(child, ChildReportCompleted, "old", true, time.Now().UTC())
	if err := st.PutChildReport(parent, old); err != nil {
		t.Fatal(err)
	}
	delivered, _ := st.PendingChildReports(parent)
	newer := report(child, ChildReportCompleted, "newer", false, old.At.Add(time.Second))
	if err := st.PutChildReport(parent, newer); err != nil {
		t.Fatal(err)
	}
	removed, err := st.RemoveChildReports(parent, delivered)
	if err != nil || len(removed) != 0 {
		t.Fatalf("removed = %+v, %v", removed, err)
	}
	pending, _ := st.PendingChildReports(parent)
	if len(pending) != 1 || pending[0].Text != "newer" {
		t.Fatalf("pending = %+v", pending)
	}
	// Queuing the delivered one again does not replace the newer report.
	if err := st.PutChildReport(parent, delivered[0]); err != nil {
		t.Fatal(err)
	}
	if pending, _ := st.PendingChildReports(parent); len(pending) != 1 || pending[0].Text != "newer" || !pending[0].Delegated {
		t.Fatalf("an older report replaced a newer one: %+v", pending)
	}
	removed, err = st.RemoveChildReports(parent, pending)
	if err != nil || len(removed) != 1 {
		t.Fatalf("removed = %+v, %v", removed, err)
	}
	dir := filepath.Dir(st.TranscriptPath(parent))
	if _, err := os.Stat(filepath.Join(dir, childReportsFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty queue left a file: %v", err)
	}
}

// Two stores on one directory stand for the desktop backend and kn: each
// report is taken by exactly one of them.
func TestChildReportsTakenOnceAcrossStores(t *testing.T) {
	dir := t.TempDir()
	first, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Close() })
	second, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Close() })
	parent, err := first.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	const children = 24
	var ids []string
	for range children {
		id, err := first.CreateChild(parent, OriginUser, "", "m", "p")
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	var wg sync.WaitGroup
	for i, id := range ids {
		store := first
		if i%2 == 1 {
			store = second
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.PutChildReport(parent, report(id, ChildReportCompleted, id, true, time.Now())); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	var mu sync.Mutex
	seen := map[string]int{}
	for _, store := range []*Store{first, second, first, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				taken, err := store.TakeChildReports(parent, 5)
				if err != nil {
					t.Error(err)
					return
				}
				if len(taken) == 0 {
					return
				}
				mu.Lock()
				for _, r := range taken {
					seen[r.ChildID]++
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(seen) != children {
		t.Fatalf("took %d distinct reports, want %d", len(seen), children)
	}
	for id, n := range seen {
		if n != 1 {
			t.Fatalf("report of %s taken %d times", id, n)
		}
	}
}

func TestChildReportsInSummariesAndChangeFeed(t *testing.T) {
	home := t.TempDir()
	first, err := OpenProjectHome(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { first.Close() })
	parent, child := childReportFamily(t, first)
	if err := first.Save(parent, 0, []ai.Message{{Role: "user", Content: "hello"}}, "m", "p"); err != nil {
		t.Fatal(err)
	}
	before, err := first.ListPage(context.Background(), PageOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.PutChildReport(parent, report(child, ChildReportCompleted, "secret text", false, time.Now())); err != nil {
		t.Fatal(err)
	}
	after, err := first.ListPage(context.Background(), PageOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if after.Revision <= before.Revision {
		t.Fatalf("revision %d -> %d", before.Revision, after.Revision)
	}
	refs := func(page Page) []ai.ChildReportRef {
		for _, meta := range page.Sessions {
			if meta.ID == parent {
				return meta.PendingChildReports
			}
		}
		t.Fatalf("parent not listed")
		return nil
	}
	if got := refs(after); len(got) != 1 || got[0] != (ai.ChildReportRef{SessionID: child, Title: "T " + child, State: ChildReportCompleted}) {
		t.Fatalf("refs = %+v", got)
	}
	// Another process taking the reports shows up after a rescan.
	second, err := OpenProjectHome(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { second.Close() })
	if _, err := second.TakeChildReports(parent, 0); err != nil {
		t.Fatal(err)
	}
	cleared, err := first.ListPage(context.Background(), PageOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := refs(cleared); len(got) != 0 || cleared.Revision <= after.Revision {
		t.Fatalf("after external take refs = %+v revision %d -> %d", got, after.Revision, cleared.Revision)
	}
	// A transcript write keeps the refs.
	if err := second.PutChildReport(parent, report(child, ChildReportFailed, "x", false, time.Now())); err != nil {
		t.Fatal(err)
	}
	if err := first.SetTitle(parent, "renamed"); err != nil {
		t.Fatal(err)
	}
	renamed, err := first.ListPage(context.Background(), PageOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if got := refs(renamed); len(got) != 1 || got[0].State != ChildReportFailed {
		t.Fatalf("refs after a title write = %+v", got)
	}
}

func TestChildReportsHeldFlag(t *testing.T) {
	st := openChildTestStore(t)
	parent, _ := childReportFamily(t, st)
	if changed, err := st.SetChildReportsHeld(parent, false); err != nil || changed {
		t.Fatalf("clearing an unset flag = %v, %v", changed, err)
	}
	if changed, err := st.SetChildReportsHeld(parent, true); err != nil || !changed {
		t.Fatalf("set = %v, %v", changed, err)
	}
	if meta, _ := st.Meta(parent); !meta.ChildReportsHeld {
		t.Fatal("flag not stored")
	}
	if changed, err := st.SetChildReportsHeld(parent, false); err != nil || !changed {
		t.Fatalf("clear = %v, %v", changed, err)
	}
	if _, err := st.SetChildReportsHeld("missing", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing session err = %v", err)
	}
}

// A corrupt child_reports.json used to be an error on every read and write,
// which silently dropped every later report of the parent. Now readers see an
// empty queue, and the next write moves the file aside and starts over.
func TestCorruptChildReportsFileIsMovedAside(t *testing.T) {
	st := openChildTestStore(t)
	parent, child := childReportFamily(t, st)
	path := filepath.Join(filepath.Dir(st.TranscriptPath(parent)), childReportsFileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pending, err := st.PendingChildReports(parent); err != nil || len(pending) != 0 {
		t.Fatalf("pending = %+v, %v", pending, err)
	}
	// The listing still works and shows nothing pending.
	page, err := st.ListPage(context.Background(), PageOptions{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	for _, meta := range page.Sessions {
		if len(meta.PendingChildReports) != 0 {
			t.Fatalf("corrupt file listed %+v", meta.PendingChildReports)
		}
	}
	if err := st.PutChildReport(parent, report(child, ChildReportCompleted, "", false, time.Now())); err != nil {
		t.Fatalf("put err = %v", err)
	}
	aside, _ := filepath.Glob(path + ".corrupt-*")
	if len(aside) != 1 {
		t.Fatalf("corrupt file not moved aside: %v", aside)
	}
	if data, err := os.ReadFile(aside[0]); err != nil || string(data) != "{not json" {
		t.Fatalf("moved file = %q, %v", data, err)
	}
	if pending, err := st.PendingChildReports(parent); err != nil || len(pending) != 1 {
		t.Fatalf("pending after put = %+v, %v", pending, err)
	}
}
