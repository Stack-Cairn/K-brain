package session

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

// Child report states: how the child's run ended.
const (
	ChildReportCompleted = "completed"
	ChildReportFailed    = "failed"
	ChildReportCancelled = "cancelled"
)

const (
	// MaxChildReportTextChars bounds a report's text.
	MaxChildReportTextChars = 4000
	// maxChildReportTitleChars matches the title bound of StartSession.
	maxChildReportTitleChars = 240
	// maxPendingChildReports bounds the reports waiting for one parent; the
	// oldest are dropped first.
	maxPendingChildReports = 256
	// maxChildReportsFileBytes bounds what is read from child_reports.json.
	maxChildReportsFileBytes = 8 << 20
	childReportsFileName     = "child_reports.json"
)

// ErrChildReportsCorrupt reports a child_reports.json that cannot be read.
var ErrChildReportsCorrupt = errors.New("child reports file is corrupt")

// ChildReport is what a child session's run left for its parent: its last
// reply and how it ended. A parent keeps at most one per child, the newest.
type ChildReport struct {
	ChildID string `json:"child_id"`
	Title   string `json:"title"`
	State   string `json:"state"` // ChildReportCompleted | ChildReportFailed | ChildReportCancelled
	Text    string `json:"text"`
	// Delegated marks a report of the run a model handed to the child. It
	// sticks: a newer report of the same child keeps it until taken.
	Delegated bool      `json:"delegated"`
	At        time.Time `json:"at"`
}

// Same reports whether r is the stored report other names (same child, same
// time); a newer report of that child is not.
func (r ChildReport) Same(other ChildReport) bool {
	return r.ChildID == other.ChildID && r.At.Equal(other.At)
}

type childReportsDoc struct {
	Reports []ChildReport `json:"reports"`
}

// ChildReportRefs projects reports to the refs a summary shows.
func ChildReportRefs(reports []ChildReport) []ai.ChildReportRef {
	if len(reports) == 0 {
		return nil
	}
	out := make([]ai.ChildReportRef, len(reports))
	for i, r := range reports {
		out[i] = ai.ChildReportRef{SessionID: r.ChildID, Title: r.Title, State: r.State}
	}
	return out
}

func childReportRefsEqual(left, right []ai.ChildReportRef) bool {
	return slices.Equal(left, right)
}

func validChildReport(r ChildReport) (ChildReport, error) {
	if !validID(r.ChildID) || len(r.ChildID) > maxParentIDLen {
		return ChildReport{}, fmt.Errorf("invalid child session id %q", r.ChildID)
	}
	switch r.State {
	case ChildReportCompleted, ChildReportFailed, ChildReportCancelled:
	default:
		return ChildReport{}, fmt.Errorf("invalid child report state %q", r.State)
	}
	if utf8.RuneCountInString(r.Title) > maxChildReportTitleChars {
		r.Title = string([]rune(r.Title)[:maxChildReportTitleChars])
	}
	if utf8.RuneCountInString(r.Text) > MaxChildReportTextChars {
		r.Text = string([]rune(r.Text)[:MaxChildReportTextChars])
	}
	if r.At.IsZero() {
		r.At = time.Now()
	}
	r.At = r.At.UTC()
	return r, nil
}

// childReportsPathLocked is the reports file of parentID, beside its
// transcript. ErrNotFound when the session does not exist.
func (s *Store) childReportsPathLocked(parentID string) (string, error) {
	if len(parentID) > maxParentIDLen {
		return "", fmt.Errorf("session id too long: %w", ErrNotFound)
	}
	path := s.TranscriptPath(parentID)
	if path == "" {
		return "", fmt.Errorf("session %s: %w", parentID, ErrNotFound)
	}
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("session %s: %w", parentID, ErrNotFound)
	} else if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), childReportsFileName), nil
}

func readChildReports(path string) ([]ChildReport, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxChildReportsFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxChildReportsFileBytes {
		return nil, ErrChildReportsCorrupt
	}
	var doc childReportsDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, ErrChildReportsCorrupt
	}
	sortChildReports(doc.Reports)
	return doc.Reports, nil
}

// readChildReportsForWrite is readChildReports for a path about to be
// rewritten: a corrupt file is moved aside (child_reports.json.corrupt-<time>)
// and the queue starts empty, so one bad file does not lose every later report.
func readChildReportsForWrite(path string) ([]ChildReport, error) {
	reports, err := readChildReports(path)
	if !errors.Is(err, ErrChildReportsCorrupt) {
		return reports, err
	}
	aside := path + ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000Z")
	if err := os.Rename(path, aside); err != nil {
		return nil, fmt.Errorf("move aside corrupt %s: %w", path, err)
	}
	log.Printf("session: %s is corrupt; moved to %s, reports start empty", path, aside)
	return nil, nil
}

// readChildReportsForView is readChildReports for readers that only show or
// route reports: a corrupt file reads as empty (and is logged).
func readChildReportsForView(path string) ([]ChildReport, error) {
	reports, err := readChildReports(path)
	if errors.Is(err, ErrChildReportsCorrupt) {
		log.Printf("session: %s is corrupt; read as empty", path)
		return nil, nil
	}
	return reports, err
}

// writeChildReports replaces the file through a temporary file and a rename,
// as transcripts are written; no reports removes it.
func writeChildReports(path string, reports []ChildReport) error {
	if len(reports) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(childReportsDoc{Reports: reports})
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".child-reports-*.tmp")
	if err != nil {
		return err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// sortChildReports orders reports oldest first.
func sortChildReports(reports []ChildReport) {
	sort.SliceStable(reports, func(i, j int) bool {
		if !reports[i].At.Equal(reports[j].At) {
			return reports[i].At.Before(reports[j].At)
		}
		return reports[i].ChildID < reports[j].ChildID
	})
}

// mergeChildReport keeps one report per child, the newest; Delegated sticks.
func mergeChildReport(reports []ChildReport, r ChildReport) []ChildReport {
	for i, old := range reports {
		if old.ChildID != r.ChildID {
			continue
		}
		if r.At.Before(old.At) {
			reports[i].Delegated = old.Delegated || r.Delegated
			return reports
		}
		r.Delegated = r.Delegated || old.Delegated
		reports[i] = r
		return reports
	}
	reports = append(reports, r)
	sortChildReports(reports)
	return boundChildReports(reports)
}

// boundChildReports drops the oldest reports beyond maxPendingChildReports:
// plain reports first, delegated task reports only when nothing else is left.
func boundChildReports(reports []ChildReport) []ChildReport {
	extra := len(reports) - maxPendingChildReports
	if extra <= 0 {
		return reports
	}
	kept := make([]ChildReport, 0, maxPendingChildReports)
	for _, r := range reports {
		if extra > 0 && !r.Delegated {
			extra--
			continue
		}
		kept = append(kept, r)
	}
	if extra > 0 {
		for _, r := range kept[:extra] {
			log.Printf("session: child reports bound drops the delegated report of %s", r.ChildID)
		}
		kept = append([]ChildReport(nil), kept[extra:]...)
	}
	return kept
}

// PutChildReport queues r for parentID, replacing an older report of the
// same child. ErrParentNotFound when the parent does not exist.
func (s *Store) PutChildReport(parentID string, r ChildReport) error {
	return s.ReportChildRun(parentID, r, "")
}

// ReportChildRun is PutChildReport that, when delegationRequestID names the
// child's delegated run, also marks that delegation reported under the same
// lock, so no reader sees one write without the other's precondition.
func (s *Store) ReportChildRun(parentID string, r ChildReport, delegationRequestID string) error {
	r, err := validChildReport(r)
	if err != nil {
		return err
	}
	if len(parentID) > maxParentIDLen {
		return ErrParentNotFound
	}
	return s.withLock(func() error {
		parent, err := s.metaLocked(parentID)
		if errors.Is(err, ErrNotFound) {
			return ErrParentNotFound
		}
		if err != nil {
			return err
		}
		if parent.TaskID != "" {
			return ErrParentHidden
		}
		path, err := s.childReportsPathLocked(parentID)
		if errors.Is(err, ErrNotFound) {
			return ErrParentNotFound
		}
		if err != nil {
			return err
		}
		if delegationRequestID != "" {
			// The task's report was already queued once (perhaps by another
			// process): queue nothing, it must not reach the parent twice.
			if child, err := s.metaLocked(r.ChildID); err == nil && child.Delegation != nil &&
				child.Delegation.ClientRequestID == delegationRequestID && child.Delegation.State == DelegationReported {
				return nil
			}
		}
		reports, err := readChildReportsForWrite(path)
		if err != nil {
			return err
		}
		reports = mergeChildReport(reports, r)
		if err := writeChildReports(path, reports); err != nil {
			return err
		}
		s.noteChildReportsLocked(parentID, path, reports)
		if delegationRequestID == "" {
			return nil
		}
		return s.markDelegationReportedLocked(r.ChildID, delegationRequestID)
	})
}

// markDelegationReportedLocked moves the child's delegation to reported when
// requestID is its delegated run.
func (s *Store) markDelegationReportedLocked(childID, requestID string) error {
	reports := func(delegation *Delegation) bool {
		return delegation != nil && delegation.ClientRequestID == requestID && delegation.State != DelegationReported
	}
	meta, err := s.metaLocked(childID)
	if err != nil || !reports(meta.Delegation) {
		return err
	}
	d, err := s.readForWrite(childID)
	if err != nil {
		return err
	}
	if !reports(d.Meta.Delegation) {
		return nil
	}
	d.Meta.Delegation.State = DelegationReported
	return s.write(d)
}

// PendingChildReports lists the reports waiting for parentID, oldest first.
func (s *Store) PendingChildReports(parentID string) (out []ChildReport, err error) {
	err = s.withLock(func() error {
		path, err := s.childReportsPathLocked(parentID)
		if err != nil {
			return err
		}
		out, err = readChildReportsForView(path)
		return err
	})
	return
}

// TakeChildReports removes and returns the oldest limit reports waiting for
// parentID (all of them when limit <= 0), in one step.
func (s *Store) TakeChildReports(parentID string, limit int) (out []ChildReport, err error) {
	err = s.withLock(func() error {
		path, err := s.childReportsPathLocked(parentID)
		if err != nil {
			return err
		}
		reports, err := readChildReportsForWrite(path)
		if err != nil || len(reports) == 0 {
			return err
		}
		n := len(reports)
		if limit > 0 && limit < n {
			n = limit
		}
		if err := writeChildReports(path, reports[n:]); err != nil {
			return err
		}
		out = reports[:n:n]
		s.noteChildReportsLocked(parentID, path, reports[n:])
		return nil
	})
	return
}

// RemoveChildReports removes the given reports where they are still waiting
// unchanged (a newer report of the same child stays) and returns the ones it
// removed.
func (s *Store) RemoveChildReports(parentID string, delivered []ChildReport) (removed []ChildReport, err error) {
	if len(delivered) == 0 {
		return nil, nil
	}
	err = s.withLock(func() error {
		path, err := s.childReportsPathLocked(parentID)
		if err != nil {
			return err
		}
		reports, err := readChildReportsForWrite(path)
		if err != nil {
			return err
		}
		kept := reports[:0:0]
		for _, r := range reports {
			if slices.ContainsFunc(delivered, r.Same) {
				removed = append(removed, r)
				continue
			}
			kept = append(kept, r)
		}
		if len(removed) == 0 {
			return nil
		}
		if err := writeChildReports(path, kept); err != nil {
			removed = nil
			return err
		}
		s.noteChildReportsLocked(parentID, path, kept)
		return nil
	})
	return
}

// SetChildReportsHeld sets or clears Meta.ChildReportsHeld. It skips the write
// when nothing changes and reports whether it wrote.
func (s *Store) SetChildReportsHeld(id string, held bool) (changed bool, err error) {
	err = s.withLock(func() error {
		meta, err := s.metaLocked(id)
		if err != nil || meta.ChildReportsHeld == held {
			return err
		}
		d, err := s.readForWrite(id)
		if err != nil {
			return err
		}
		if d.Meta.ChildReportsHeld == held {
			return nil
		}
		d.Meta.ChildReportsHeld = held
		changed = true
		return s.write(d)
	})
	return
}

// noteChildReportsLocked tells other processes (through the sync beacon) and
// this store's change feed that parentID's pending reports changed.
func (s *Store) noteChildReportsLocked(parentID, path string, reports []ChildReport) {
	s.bumpSyncBeacon()
	state := s.summaries
	if state == nil {
		return
	}
	before, ok := state.entries[parentID]
	if !ok {
		return
	}
	after := before
	after.meta = cloneMeta(before.meta)
	after.meta.PendingChildReports = ChildReportRefs(reports)
	after.reports = statFile(path)
	s.recordSummaryChangeLocked(parentID, before, true, after, true)
	state.entries[parentID] = after
}

// fileStamp identifies one version of a file by size and modification time.
type fileStamp struct {
	ok      bool
	size    int64
	modTime time.Time
}

func (f fileStamp) equal(other fileStamp) bool {
	return f.ok == other.ok && f.size == other.size && f.modTime.Equal(other.modTime)
}

func statFile(path string) fileStamp {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fileStamp{}
	}
	return fileStamp{ok: true, size: info.Size(), modTime: info.ModTime()}
}

// childReportsPathOf is the reports file beside a transcript path.
func childReportsPathOf(transcript string) string {
	return filepath.Join(filepath.Dir(transcript), childReportsFileName)
}

// pendingChildReportRefs reads the refs a summary shows; an unreadable file
// shows none.
func pendingChildReportRefs(transcript string) []ai.ChildReportRef {
	reports, err := readChildReportsForView(childReportsPathOf(transcript))
	if err != nil {
		return nil
	}
	return ChildReportRefs(reports)
}
