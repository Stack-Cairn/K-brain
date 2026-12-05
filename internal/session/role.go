package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

// roleFileName is the role snapshot kept beside the transcript. A process that
// does not know roles rewrites the transcript without its "role" field but
// leaves this file alone, so the role (and a read-only restriction) survives.
const roleFileName = "role.json"

// Role access values. Any other stored value reads as read-only.
const (
	RoleAccessDefault  = "default"
	RoleAccessReadOnly = "readonly"
)

// ErrRoleImmutable reports a write that would set, change or remove the role
// of an existing session. A role is written only when the session is created.
var ErrRoleImmutable = errors.New("a session's role cannot be changed")

// ErrRoleSession refuses to continue a session with a role outside the
// backend (kn run, the terminal UI, ACP): only the backend applies the role's
// prompt and its read-only tools.
var ErrRoleSession = errors.New("this session has a role; continue it in LiveAgent")

// RoleAvatar has the shape of resources.RoleAvatar, kept here so session does
// not depend on resources.
type RoleAvatar struct {
	Glyph string `json:"glyph"`
	Color string `json:"color"`
	Icon  string `json:"icon,omitempty"`
}

// RoleSnapshot is the role copied into a session when it was created. Later
// edits or deletion of the role in the role table do not touch it.
type RoleSnapshot struct {
	ID     string      `json:"id"`
	Name   string      `json:"name"`
	Avatar *RoleAvatar `json:"avatar,omitempty"`
	Prompt string      `json:"prompt"`
	Access string      `json:"access,omitempty"`
	// Damaged marks a snapshot that could not be decoded. It reads as
	// read-only and is written back as such.
	Damaged bool `json:"damaged,omitempty"`
}

// UnmarshalJSON decodes a snapshot; a malformed one becomes a damaged,
// read-only snapshot instead of failing the whole transcript, so the session
// stays readable but never loses its restriction.
func (r *RoleSnapshot) UnmarshalJSON(data []byte) error {
	type plain RoleSnapshot
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		*r = RoleSnapshot{Access: RoleAccessReadOnly, Damaged: true}
		return nil
	}
	*r = RoleSnapshot(p)
	return nil
}

// ReadOnly reports whether the role limits the session to read-only tools:
// access "readonly", any access value this version does not know, or a
// damaged snapshot.
func (r *RoleSnapshot) ReadOnly() bool {
	if r == nil {
		return false
	}
	return r.Damaged || (r.Access != "" && r.Access != RoleAccessDefault)
}

func cloneRole(role *RoleSnapshot) *RoleSnapshot {
	if role == nil {
		return nil
	}
	out := *role
	if role.Avatar != nil {
		avatar := *role.Avatar
		out.Avatar = &avatar
	}
	return &out
}

func roleEqual(left, right *RoleSnapshot) bool {
	if left == nil || right == nil {
		return left == right
	}
	if (left.Avatar == nil) != (right.Avatar == nil) || (left.Avatar != nil && *left.Avatar != *right.Avatar) {
		return false
	}
	return left.ID == right.ID && left.Name == right.Name && left.Prompt == right.Prompt &&
		left.Access == right.Access && left.Damaged == right.Damaged
}

// roleFilePathOf is the role file beside a transcript path.
func roleFilePathOf(transcript string) string {
	return filepath.Join(filepath.Dir(transcript), roleFileName)
}

// readRoleFile reads the role file beside a transcript. found is false only
// when there is no such file. A file that cannot be read or decoded is a
// damaged, read-only snapshot, never "no role".
func readRoleFile(transcript string) (role *RoleSnapshot, found bool) {
	path := roleFilePathOf(transcript)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false
	}
	damaged := &RoleSnapshot{Access: RoleAccessReadOnly, Damaged: true}
	if err != nil || !info.Mode().IsRegular() {
		return damaged, true
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return damaged, true
	}
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return damaged, true
	}
	var snapshot RoleSnapshot
	if err := json.Unmarshal(data, &snapshot); err != nil || snapshot.ID == "" {
		return damaged, true
	}
	return &snapshot, true
}

// ensureRoleFile writes the role file beside a transcript unless one exists;
// an existing file is never replaced. created reports a new file.
func ensureRoleFile(transcript string, role *RoleSnapshot) (created bool, err error) {
	path := roleFilePathOf(transcript)
	if _, err := os.Lstat(path); err == nil || !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	data, err := json.Marshal(role)
	if err != nil {
		return false, err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".role-*.tmp")
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close(); _ = os.Remove(f.Name()) }()
	if _, err := f.Write(append(data, '\n')); err != nil {
		return false, err
	}
	if err := f.Sync(); err != nil {
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}
	if err := renameRetry(f.Name(), path); err != nil {
		return false, err
	}
	return true, nil
}
