package session

import (
	"encoding/json"
	"errors"
)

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
