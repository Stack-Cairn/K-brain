package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

// Origin values for Meta.Origin.
const (
	OriginUser = "user"
	// OriginModel marks a child session a model opened with StartSession.
	OriginModel = "model"
)

// MaxChildDepth bounds a family to parent, child and grandchild.
const MaxChildDepth = 3

// maxParentIDLen is the file name limit: imported sessions keep their own IDs,
// so any shorter ID can exist.
const maxParentIDLen = 255

var (
	ErrParentNotFound = errors.New("parent session not found")
	ErrParentHidden   = errors.New("parent session is a subagent session")
	ErrChildDepth     = fmt.Errorf("child sessions are limited to %d levels", MaxChildDepth)
	ErrInvalidOrigin  = errors.New("invalid child session origin")
)

// Depth counts the existing ancestors of id: 0 for a top-level session. The
// walk stops at a deleted parent, so its children count as top-level again.
func (s *Store) Depth(id string) (depth int, err error) {
	err = s.withLock(func() error {
		var e error
		depth, e = s.depthLocked(id)
		return e
	})
	return
}

func (s *Store) depthLocked(id string) (int, error) {
	meta, err := s.metaLocked(id)
	if err != nil {
		return 0, err
	}
	depth := 0
	// seen guards against a hand-edited transcript forming a cycle.
	seen := map[string]bool{id: true}
	for parent := meta.ParentSessionID; parent != "" && !seen[parent]; {
		seen[parent] = true
		m, err := s.metaLocked(parent)
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			return 0, err
		}
		depth++
		parent = m.ParentSessionID
	}
	return depth, nil
}

// Meta returns a session's metadata without its messages.
func (s *Store) Meta(id string) (meta Meta, err error) {
	err = s.withLock(func() error {
		var e error
		meta, e = s.metaLocked(id)
		return e
	})
	return
}

// metaLocked reads a session's metadata, reusing the summary cache when the
// transcript is unchanged on disk so list views do not reparse ancestors.
func (s *Store) metaLocked(id string) (Meta, error) {
	path := s.TranscriptPath(id)
	if path == "" {
		return Meta{}, fmt.Errorf("session %s: %w", id, ErrNotFound)
	}
	if s.summaries != nil {
		if entry, ok := s.summaries.entries[id]; ok && entry.path == path {
			if info, err := os.Lstat(path); err == nil && info.Size() == entry.size && info.ModTime().Equal(entry.modTime) {
				return cloneMeta(entry.meta), nil
			}
		}
	}
	d, err := s.read(id)
	if err != nil {
		return Meta{}, err
	}
	return d.Meta, nil
}

// CreateChild creates a session under parentID. An empty cwd inherits the
// parent's working directory.
func (s *Store) CreateChild(parentID, origin, cwd, model, provider string) (string, error) {
	return s.CreateChildWith(parentID, origin, cwd, model, provider, nil)
}

// CreateChildWith is CreateChild that also lets init fill the new session's
// metadata (title, delegation, last run) in the same write that links it to
// the parent, so no reader sees the child half set up.
func (s *Store) CreateChildWith(parentID, origin, cwd, model, provider string, init func(*Meta)) (string, error) {
	if origin == "" {
		origin = OriginUser
	}
	if origin != OriginUser && origin != OriginModel {
		return "", ErrInvalidOrigin
	}
	// No transcript directory can carry a longer name; the file system rejects it
	// with an error that is not ErrNotFound.
	if len(parentID) > maxParentIDLen {
		return "", ErrParentNotFound
	}
	var parent Meta
	err := s.withLock(func() error {
		meta, err := s.metaLocked(parentID)
		if errors.Is(err, ErrNotFound) {
			return ErrParentNotFound
		}
		if err != nil {
			return err
		}
		if meta.TaskID != "" {
			return ErrParentHidden
		}
		depth, err := s.depthLocked(parentID)
		if err != nil {
			return err
		}
		if depth+1 >= MaxChildDepth {
			return ErrChildDepth
		}
		parent = meta
		return nil
	})
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(cwd) == "" {
		cwd = parent.CWD
	}
	id, err := s.Create(cwd, model, provider)
	if err != nil {
		return "", err
	}
	if err := s.update(id, func(d *sessionData) error {
		if init != nil {
			init(&d.Meta)
		}
		d.Meta.ParentSessionID, d.Meta.Origin = parentID, origin
		return nil
	}); err != nil {
		_ = s.Delete(id)
		return "", err
	}
	return id, nil
}

// SetLastRun stores the options of the latest user run. It skips the write when
// they equal the stored ones, so repeated runs do not rewrite the transcript.
func (s *Store) SetLastRun(id string, run LastRunOptions) error {
	return s.withLock(func() error {
		meta, err := s.metaLocked(id)
		if err != nil {
			return err
		}
		if lastRunEqual(meta.LastRun, &run) {
			return nil
		}
		d, err := s.readForWrite(id)
		if err != nil {
			return err
		}
		stored := run
		stored.Options = append(json.RawMessage(nil), run.Options...)
		d.Meta.LastRun = &stored
		return s.write(d)
	})
}

func lastRunEqual(left, right *LastRunOptions) bool {
	if left == nil || right == nil {
		return left == right
	}
	return left.Model == right.Model && left.Provider == right.Provider && left.HookPolicy == right.HookPolicy &&
		left.HookScopeID == right.HookScopeID && bytes.Equal(left.Options, right.Options)
}

// FinishDelegation marks the delegation of id finished when clientRequestID
// is its delegated run and it is still running. It reports whether it wrote.
func (s *Store) FinishDelegation(id, clientRequestID string) (bool, error) {
	return s.settleDelegation(id, clientRequestID, DelegationFinished)
}

// InterruptDelegation marks the delegation of id interrupted when
// clientRequestID is its delegated run and it is still recorded as running.
// It reports whether it wrote.
func (s *Store) InterruptDelegation(id, clientRequestID string) (bool, error) {
	return s.settleDelegation(id, clientRequestID, DelegationInterrupted)
}

func (s *Store) settleDelegation(id, clientRequestID, state string) (bool, error) {
	changed := false
	err := s.withLock(func() error {
		meta, err := s.metaLocked(id)
		if err != nil {
			return err
		}
		if meta.Delegation == nil || meta.Delegation.ClientRequestID != clientRequestID || meta.Delegation.State != DelegationRunning {
			return nil
		}
		d, err := s.readForWrite(id)
		if err != nil {
			return err
		}
		delegation := d.Meta.Delegation
		if delegation == nil || delegation.ClientRequestID != clientRequestID || delegation.State != DelegationRunning {
			return nil
		}
		delegation.State = state
		changed = true
		return s.write(d)
	})
	return changed, err
}

// RunningDelegations lists the sessions whose stored delegation is running.
func (s *Store) RunningDelegations() (out []Meta, err error) {
	err = s.withLock(func() error {
		if err := s.syncSummariesLocked(context.Background()); err != nil {
			return err
		}
		for _, entry := range s.summaries.entries {
			if entry.meta.TaskID == "" && entry.meta.Delegation != nil && entry.meta.Delegation.State == DelegationRunning {
				out = append(out, cloneMeta(entry.meta))
			}
		}
		return nil
	})
	return out, err
}

// ChildrenOf lists the direct child sessions of parentID, newest first.
// Subagent sessions are skipped.
func (s *Store) ChildrenOf(parentID string) (out []Meta, err error) {
	if parentID == "" {
		return nil, nil
	}
	err = s.withLock(func() error {
		if err := s.syncSummariesLocked(context.Background()); err != nil {
			return err
		}
		for _, entry := range s.summaries.entries {
			if entry.meta.ParentSessionID == parentID && entry.meta.TaskID == "" {
				out = append(out, cloneMeta(entry.meta))
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool {
		if !out[i].UpdatedAt.Equal(out[j].UpdatedAt) {
			return out[i].UpdatedAt.After(out[j].UpdatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return
}
