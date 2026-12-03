package session

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The queue bound drops plain reports before a delegated task's report (the
// only kind that starts a parent run, and whose delegation is already marked
// reported), so reports of other children cannot push the task result out.
func TestPendingCapKeepsDelegatedReport(t *testing.T) {
	st := openChildTestStore(t)
	parent, err := st.Create(t.TempDir(), "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	delegated, err := st.CreateChildWith(parent, OriginModel, "", "m", "p", func(meta *Meta) {
		meta.Delegation = &Delegation{ClientRequestID: "child-d-task", State: DelegationFinished}
	})
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC()
	if err := st.ReportChildRun(parent, report(delegated, ChildReportCompleted, "the task result", true, base), "child-d-task"); err != nil {
		t.Fatal(err)
	}
	// Report ids are only validated, not looked up: plain reports of other
	// children (manual chats, wake runs) fill the queue.
	for i := range maxPendingChildReports {
		if err := st.PutChildReport(parent, report(fmt.Sprintf("other%03d", i), ChildReportCompleted, "chat", false, base.Add(time.Duration(i+1)*time.Millisecond))); err != nil {
			t.Fatal(err)
		}
	}
	pending, err := st.PendingChildReports(parent)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range pending {
		if r.ChildID == delegated && r.Delegated {
			found = true
		}
	}
	meta, _ := st.Meta(delegated)
	if !found {
		t.Fatalf("delegated report dropped by the %d-report bound while its delegation reads %q: the task result never reaches the parent", maxPendingChildReports, meta.Delegation.State)
	}
}

// ReportChildRun with the delegated run's request id moves the delegation to
// reported. Once it is reported, a second call (the reissue path of another
// backend that read "finished" a moment earlier) queues nothing: the task
// report must not be delivered twice or start a second parent run.
func TestReportChildRunAfterReportedQueuesNothingDelegated(t *testing.T) {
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
	first := report(child, ChildReportCompleted, "done", true, time.Now().UTC())
	if err := st.ReportChildRun(parent, first, "child-x-task"); err != nil {
		t.Fatal(err)
	}
	// The parent takes it (a report run saved the message carrying it).
	if _, err := st.RemoveChildReports(parent, []ChildReport{first}); err != nil {
		t.Fatal(err)
	}
	// A second reissue of the same finished task, decided before the first
	// marked it reported.
	second := report(child, ChildReportCompleted, "done", true, first.At.Add(time.Millisecond))
	if err := st.ReportChildRun(parent, second, "child-x-task"); err != nil {
		t.Fatal(err)
	}
	pending, err := st.PendingChildReports(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range pending {
		if r.ChildID == child && r.Delegated {
			t.Fatalf("an already reported delegation was queued again as delegated: %+v", pending)
		}
	}
}

// A child_reports.json that cannot be parsed is moved aside on the next write,
// so later reports of the parent's children are still queued.
func TestCorruptReportsFileDoesNotSwallowLaterReports(t *testing.T) {
	st := openChildTestStore(t)
	parent, child := childReportFamily(t, st)
	path := filepath.Join(filepath.Dir(st.TranscriptPath(parent)), childReportsFileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = st.PutChildReport(parent, report(child, ChildReportCompleted, "first after corruption", false, time.Now()))
	_ = st.PutChildReport(parent, report(child, ChildReportCompleted, "second after corruption", false, time.Now().Add(time.Second)))
	pending, err := st.PendingChildReports(parent)
	if err != nil || len(pending) != 1 || pending[0].Text != "second after corruption" {
		t.Fatalf("reports after a corrupt file = %+v, %v (every later report is lost)", pending, err)
	}
}
