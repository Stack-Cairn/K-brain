package resources

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gofrs/flock"
)

// Role limits. Lengths count characters (runes).
const (
	MaxRoles                = 128
	MaxRoleIDLen            = 64
	MaxRoleNameChars        = 40
	MaxRoleDescriptionChars = 200
	MaxRolePromptChars      = 20000
	maxRoleGlyphChars       = 8
	maxRoleGlyphBytes       = 32
	MaxRoleIconChars        = 64
	maxRoleModelChars       = 256
	// maxRolesFileBytes bounds what is read from roles.json.
	maxRolesFileBytes = 32 << 20
	rolesFileName     = "roles.json"
	rolesLockName     = "roles.json.lock"
)

// Role access values; "" means default.
const (
	RoleAccessDefault  = "default"
	RoleAccessReadOnly = "readonly"
)

// RoleColors are the preset avatar colors; no other value is stored.
var RoleColors = []string{"gray", "red", "orange", "yellow", "green", "teal", "blue", "purple"}

var (
	// ErrRoleNotFound reports a role ID that is not in the table.
	ErrRoleNotFound = errors.New("role not found")
	// ErrRoleConflict reports a stale base revision or an ID that exists.
	ErrRoleConflict = errors.New("role revision conflict")
	// ErrRolesCorrupt reports a roles.json that cannot be read.
	ErrRolesCorrupt = errors.New("roles file is corrupt")
	roleIDPattern   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	roleReasoning   = []string{"", "off", "minimal", "low", "medium", "high", "xhigh", "max"}
)

// RoleInvalidError reports a role that fails validation; the message names
// the field, never echoes the value.
type RoleInvalidError struct{ Reason string }

func (e *RoleInvalidError) Error() string { return "invalid role: " + e.Reason }

type Role struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Description string      `json:"description"`
	Prompt      string      `json:"prompt"`
	Enabled     bool        `json:"enabled"`
	Avatar      *RoleAvatar `json:"avatar,omitempty"`
	Model       *RoleModel  `json:"model,omitempty"`
	Access      string      `json:"access,omitempty"` // "", "default" or "readonly"
}

type RoleAvatar struct {
	Glyph string `json:"glyph"` // one emoji or one or two characters
	Color string `json:"color"` // one of RoleColors
	// Icon names an icon of the client's icon set; "" means none. The glyph
	// stays required: a client without the icon shows the glyph.
	Icon string `json:"icon,omitempty"`
}

type RoleModel struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Reasoning string `json:"reasoning,omitempty"`
}

// ReadOnly reports whether the role gives its sessions read-only tools.
func (r Role) ReadOnly() bool { return r.Access == RoleAccessReadOnly }

type RoleState struct {
	Revision uint64 `json:"revision"`
	Roles    []Role `json:"roles"`
}

// RolePatch changes the fields it names. Avatar and Model take JSON null to
// clear them; absent fields stay.
type RolePatch struct {
	Name         *string         `json:"name,omitempty"`
	Description  *string         `json:"description,omitempty"`
	Prompt       *string         `json:"prompt,omitempty"`
	Enabled      *bool           `json:"enabled,omitempty"`
	Avatar       json.RawMessage `json:"avatar,omitempty"`
	Model        json.RawMessage `json:"model,omitempty"`
	Access       *string         `json:"access,omitempty"`
	BaseRevision *uint64         `json:"baseRevision,omitempty"`
}

// RoleStore keeps the role table in roles.json. Every operation reads the
// file under a cross-process lock, so backends sharing a data directory see
// each other's changes; writes go through a temporary file and a rename.
type RoleStore struct {
	mu   sync.Mutex
	root string
	lock *flock.Flock
}

// ValidRoleID reports whether id has the shape of a role ID.
func ValidRoleID(id string) bool { return roleIDPattern.MatchString(id) }

// NewRoleID returns a fresh role ID.
func NewRoleID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("role-%x", time.Now().UnixNano())
	}
	return "role-" + hex.EncodeToString(b[:])
}

// OpenRoles opens the role table beside the prompt templates in root.
func OpenRoles(root string) (*RoleStore, error) {
	if root == "" {
		return nil, errors.New("role root is required")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	s := &RoleStore{root: root, lock: flock.New(filepath.Join(root, rolesLockName), flock.SetPermissions(0o600))}
	// Fail early when the lock cannot be taken at all; a corrupt file does not
	// stop the backend (reads show an empty table, the next write rebuilds it).
	if err := s.withLock(func() error { return nil }); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *RoleStore) path() string { return filepath.Join(s.root, rolesFileName) }

func (s *RoleStore) withLock(fn func() error) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	locked, err := s.lock.TryLockContext(ctx, 10*time.Millisecond)
	if err != nil {
		return fmt.Errorf("lock roles: %w", err)
	}
	if !locked {
		return fmt.Errorf("lock roles: %w", ctx.Err())
	}
	defer func() { err = errors.Join(err, s.lock.Unlock()) }()
	return fn()
}

// Close releases the lock file handle.
func (s *RoleStore) Close() error { return s.lock.Close() }

// unknownRole is an entry of roles.json this version does not accept (a
// value or field added later, or one that fails validation). It is not shown or used,
// but writes keep its original JSON until it is deleted by ID or replaced.
type unknownRole struct {
	id  string
	raw json.RawMessage
}

// readLocked reads the table. Only a file that is not JSON of the right
// top-level shape is corrupt; an entry that fails validation (or repeats an
// ID) is returned in unknown and left out of the state.
func (s *RoleStore) readLocked() (RoleState, []unknownRole, error) {
	f, err := os.Open(s.path())
	if errors.Is(err, os.ErrNotExist) {
		return RoleState{Roles: []Role{}}, nil, nil
	}
	if err != nil {
		return RoleState{}, nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxRolesFileBytes+1))
	if err != nil {
		return RoleState{}, nil, err
	}
	if len(data) > maxRolesFileBytes {
		return RoleState{}, nil, ErrRolesCorrupt
	}
	var file struct {
		Revision uint64            `json:"revision"`
		Roles    []json.RawMessage `json:"roles"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return RoleState{}, nil, ErrRolesCorrupt
	}
	state := RoleState{Revision: file.Revision, Roles: []Role{}}
	var unknown []unknownRole
	seen := map[string]bool{}
	for _, raw := range file.Roles {
		var role Role
		// A field this version does not know makes the whole entry unknown:
		// using the role without it could be wider than meant, and a write
		// would drop it.
		if strictJSON(raw, &role) == nil && validateRole(role) == nil && !seen[role.ID] {
			seen[role.ID] = true
			state.Roles = append(state.Roles, role)
			continue
		}
		var entry struct {
			ID any `json:"id"`
		}
		_ = json.Unmarshal(raw, &entry)
		id, _ := entry.ID.(string)
		unknown = append(unknown, unknownRole{id: id, raw: raw})
	}
	if len(unknown) > 0 {
		ids := make([]string, len(unknown))
		for i, item := range unknown {
			ids[i] = roleLogID(item.id)
		}
		log.Printf("resources: %s has %d role(s) this version does not accept (%s); kept but not used", s.path(), len(unknown), strings.Join(ids, ", "))
	}
	return state, unknown, nil
}

// roleLogID keeps a logged ID short and printable.
func roleLogID(id string) string {
	if !ValidRoleID(id) {
		return "?"
	}
	return id
}

// readForWriteLocked is readLocked for a write: a corrupt file is moved aside
// (roles.json.corrupt-<time>) and an empty table is written whose revision
// starts from the clock, so a revision taken before the corruption does not
// match by accident. The returned base revision is 0, what readers saw.
func (s *RoleStore) readForWriteLocked() (RoleState, []unknownRole, uint64, error) {
	state, unknown, err := s.readLocked()
	if !errors.Is(err, ErrRolesCorrupt) {
		return state, unknown, state.Revision, err
	}
	aside := s.path() + ".corrupt-" + time.Now().UTC().Format("20060102T150405.000000000Z")
	if err := os.Rename(s.path(), aside); err != nil {
		return RoleState{}, nil, 0, fmt.Errorf("move aside corrupt roles file: %w", err)
	}
	log.Printf("resources: %s is corrupt; moved to %s, the role table starts empty", s.path(), aside)
	rebuilt := RoleState{Roles: []Role{}, Revision: uint64(time.Now().UnixMilli())}
	// Written at once, so the new revision holds even if this write fails.
	if err := s.writeLocked(rebuilt, nil); err != nil {
		return RoleState{}, nil, 0, err
	}
	return rebuilt, nil, 0, nil
}

// encodeRoles writes the table in the MarshalIndent layout, with the unknown
// entries after the known ones, each byte for byte as it was read.
func encodeRoles(state RoleState, unknown []unknownRole) ([]byte, error) {
	if state.Roles == nil {
		state.Roles = []Role{}
	}
	if len(unknown) == 0 {
		return json.MarshalIndent(state, "", "  ")
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "{\n  \"revision\": %d,\n  \"roles\": [", state.Revision)
	for i, role := range state.Roles {
		data, err := json.MarshalIndent(role, "    ", "  ")
		if err != nil {
			return nil, err
		}
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString("\n    ")
		b.Write(data)
	}
	for i, item := range unknown {
		if i > 0 || len(state.Roles) > 0 {
			b.WriteByte(',')
		}
		b.WriteString("\n    ")
		b.Write(item.raw)
	}
	b.WriteString("\n  ]\n}")
	return b.Bytes(), nil
}

func (s *RoleStore) writeLocked(state RoleState, unknown []unknownRole) error {
	data, err := encodeRoles(state, unknown)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp(s.root, ".roles-*.tmp")
	if err != nil {
		return err
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	if _, err = file.Write(append(data, '\n')); err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, s.path())
}

// Snapshot reads the table. A corrupt file reads as an empty table at
// revision 0 (and is logged); the next write replaces it.
func (s *RoleStore) Snapshot() (RoleState, error) {
	var state RoleState
	err := s.withLock(func() error {
		var e error
		state, _, e = s.readLocked()
		if errors.Is(e, ErrRolesCorrupt) {
			log.Printf("resources: %s is corrupt; read as empty", s.path())
			state, e = RoleState{Roles: []Role{}}, nil
		}
		return e
	})
	return state, err
}

// Get returns the role id. A corrupt file is an error, not a missing role.
func (s *RoleStore) Get(id string) (Role, bool, error) {
	if !ValidRoleID(id) {
		return Role{}, false, nil
	}
	var (
		role  Role
		found bool
	)
	err := s.withLock(func() error {
		state, _, err := s.readLocked()
		if err != nil {
			return err
		}
		for _, item := range state.Roles {
			if item.ID == id {
				role, found = cloneRole(item), true
				break
			}
		}
		return nil
	})
	return role, found, err
}

// roleTable is a table being changed: the roles in use and the entries this
// version does not accept, which the write keeps.
type roleTable struct {
	RoleState
	unknown []unknownRole
}

// dropUnknown removes the unknown entries with id and reports whether there
// was one.
func (t *roleTable) dropUnknown(id string) bool {
	before := len(t.unknown)
	t.unknown = slices.DeleteFunc(t.unknown, func(item unknownRole) bool { return item.id == id })
	return len(t.unknown) != before
}

// update applies change to the current table. base, when set, must equal the
// current revision (a corrupt file counts as revision 0).
func (s *RoleStore) update(base *uint64, change func(*roleTable) error) (RoleState, error) {
	var out RoleState
	err := s.withLock(func() error {
		current, unknown, revision, err := s.readForWriteLocked()
		if err != nil {
			return err
		}
		if base != nil && *base != revision {
			out = current
			return ErrRoleConflict
		}
		next := roleTable{RoleState: RoleState{Revision: current.Revision, Roles: cloneRoles(current.Roles)}, unknown: slices.Clone(unknown)}
		if err := change(&next); err != nil {
			return err
		}
		for i := range next.Roles {
			next.Roles[i] = normalizeRole(next.Roles[i])
		}
		if err := validateRoles(next.Roles); err != nil {
			return err
		}
		// The limit counts the kept unknown entries too; a table already over
		// it may still shrink.
		if total := len(next.Roles) + len(next.unknown); total > MaxRoles && total > len(current.Roles)+len(unknown) {
			return &RoleInvalidError{Reason: fmt.Sprintf("at most %d roles are allowed", MaxRoles)}
		}
		slices.SortFunc(next.Roles, func(a, b Role) int { return strings.Compare(a.ID, b.ID) })
		next.Revision++
		if err := s.writeLocked(next.RoleState, next.unknown); err != nil {
			return err
		}
		out = next.RoleState
		return nil
	})
	return out, err
}

// Replace sets the whole table. Entries this version does not accept stay,
// unless items has one with the same ID.
func (s *RoleStore) Replace(items []Role, base *uint64) (RoleState, error) {
	return s.update(base, func(next *roleTable) error {
		next.Roles = cloneRoles(items)
		for _, item := range items {
			next.dropUnknown(item.ID)
		}
		return nil
	})
}

// Create adds one role; an empty ID gets a fresh one. An ID that exists is a
// conflict, an unknown entry's ID included.
func (s *RoleStore) Create(item Role, base *uint64) (RoleState, error) {
	if item.ID == "" {
		item.ID = NewRoleID()
	}
	return s.update(base, func(next *roleTable) error {
		if slices.ContainsFunc(next.Roles, func(r Role) bool { return r.ID == item.ID }) ||
			slices.ContainsFunc(next.unknown, func(r unknownRole) bool { return r.id == item.ID }) {
			return fmt.Errorf("%w: role ID already exists", ErrRoleConflict)
		}
		next.Roles = append(next.Roles, cloneRole(item))
		return nil
	})
}

// Patch changes one role.
func (s *RoleStore) Patch(id string, patch RolePatch) (RoleState, error) {
	if !ValidRoleID(id) {
		return RoleState{}, ErrRoleNotFound
	}
	var avatar *RoleAvatar
	var model *RoleModel
	if len(patch.Avatar) > 0 && string(patch.Avatar) != "null" {
		avatar = &RoleAvatar{}
		if err := strictJSON(patch.Avatar, avatar); err != nil {
			return RoleState{}, &RoleInvalidError{Reason: "avatar must be an object with glyph, color and icon"}
		}
	}
	if len(patch.Model) > 0 && string(patch.Model) != "null" {
		model = &RoleModel{}
		if err := strictJSON(patch.Model, model); err != nil {
			return RoleState{}, &RoleInvalidError{Reason: "model must be an object with provider, model and reasoning"}
		}
	}
	return s.update(patch.BaseRevision, func(next *roleTable) error {
		i := slices.IndexFunc(next.Roles, func(r Role) bool { return r.ID == id })
		if i < 0 {
			return ErrRoleNotFound
		}
		item := &next.Roles[i]
		if patch.Name != nil {
			item.Name = *patch.Name
		}
		if patch.Description != nil {
			item.Description = *patch.Description
		}
		if patch.Prompt != nil {
			item.Prompt = *patch.Prompt
		}
		if patch.Enabled != nil {
			item.Enabled = *patch.Enabled
		}
		if len(patch.Avatar) > 0 {
			item.Avatar = avatar
		}
		if len(patch.Model) > 0 {
			item.Model = model
		}
		if patch.Access != nil {
			item.Access = *patch.Access
		}
		return nil
	})
}

// Delete removes one role, and any entry with its ID this version does not
// accept. Sessions keep their snapshots.
func (s *RoleStore) Delete(id string, base *uint64) (RoleState, error) {
	if !ValidRoleID(id) {
		return RoleState{}, ErrRoleNotFound
	}
	return s.update(base, func(next *roleTable) error {
		dropped := next.dropUnknown(id)
		i := slices.IndexFunc(next.Roles, func(r Role) bool { return r.ID == id })
		if i < 0 {
			if dropped {
				return nil
			}
			return ErrRoleNotFound
		}
		next.Roles = slices.Delete(next.Roles, i, i+1)
		return nil
	})
}

func strictJSON(raw json.RawMessage, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("trailing data")
	}
	return nil
}

func cloneRole(r Role) Role {
	if r.Avatar != nil {
		avatar := *r.Avatar
		r.Avatar = &avatar
	}
	if r.Model != nil {
		model := *r.Model
		r.Model = &model
	}
	return r
}

func cloneRoles(items []Role) []Role {
	out := make([]Role, len(items))
	for i, item := range items {
		out[i] = cloneRole(item)
	}
	return out
}

// normalizeRole trims the name and the model reference.
func normalizeRole(r Role) Role {
	r.Name = strings.TrimSpace(r.Name)
	if r.Model != nil {
		r.Model.Provider = strings.TrimSpace(r.Model.Provider)
		r.Model.Model = strings.TrimSpace(r.Model.Model)
		r.Model.Reasoning = strings.TrimSpace(r.Model.Reasoning)
	}
	if r.Avatar != nil {
		r.Avatar.Glyph = strings.TrimSpace(r.Avatar.Glyph)
	}
	return r
}

func validateRoles(items []Role) error {
	if len(items) > MaxRoles {
		return &RoleInvalidError{Reason: fmt.Sprintf("at most %d roles are allowed", MaxRoles)}
	}
	seen := map[string]bool{}
	for _, item := range items {
		if err := validateRole(item); err != nil {
			return err
		}
		if seen[item.ID] {
			return &RoleInvalidError{Reason: "role IDs must be unique"}
		}
		seen[item.ID] = true
	}
	return nil
}

func validateRole(r Role) error {
	invalid := func(reason string) error { return &RoleInvalidError{Reason: reason} }
	switch {
	case !ValidRoleID(r.ID):
		return invalid("id must be 1 to 64 characters of A-Z, a-z, 0-9, _ and -")
	case r.Name == "" || utf8.RuneCountInString(r.Name) > MaxRoleNameChars || !oneLineText(r.Name):
		return invalid(fmt.Sprintf("name must be 1 to %d characters on one line, without control or format characters", MaxRoleNameChars))
	case utf8.RuneCountInString(r.Description) > MaxRoleDescriptionChars || !multiLineText(r.Description):
		return invalid(fmt.Sprintf("description must be at most %d characters without control characters", MaxRoleDescriptionChars))
	case utf8.RuneCountInString(r.Prompt) > MaxRolePromptChars || !multiLineText(r.Prompt):
		return invalid(fmt.Sprintf("prompt must be at most %d characters without control characters", MaxRolePromptChars))
	case r.Access != "" && r.Access != RoleAccessDefault && r.Access != RoleAccessReadOnly:
		return invalid(`access must be empty, "default" or "readonly"`)
	case !utf8.ValidString(r.Name + r.Description + r.Prompt):
		return invalid("text must be valid UTF-8")
	}
	if a := r.Avatar; a != nil {
		if !slices.Contains(RoleColors, a.Color) {
			return invalid("avatar.color must be one of " + strings.Join(RoleColors, ", "))
		}
		if a.Glyph == "" || utf8.RuneCountInString(a.Glyph) > maxRoleGlyphChars || len(a.Glyph) > maxRoleGlyphBytes || !utf8.ValidString(a.Glyph) || !glyphText(a.Glyph) {
			return invalid("avatar.glyph must be one emoji or one or two characters")
		}
		if a.Icon != "" && !ValidRoleIcon(a.Icon) {
			return invalid("avatar.icon must be an icon name: lowercase letters and digits joined by single hyphens")
		}
	}
	if m := r.Model; m != nil {
		switch {
		case m.Model == "" || utf8.RuneCountInString(m.Model) > maxRoleModelChars || !oneLineText(m.Model):
			return invalid("model.model is required and must be one line")
		case utf8.RuneCountInString(m.Provider) > maxRoleModelChars || (m.Provider != "" && !oneLineText(m.Provider)):
			return invalid("model.provider must be one line")
		case !slices.Contains(roleReasoning, m.Reasoning):
			return invalid("model.reasoning is invalid")
		}
	}
	return nil
}

// oneLineText rejects control characters (line breaks included) and format
// characters (bidi controls, zero-width characters).
func oneLineText(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}

// multiLineText rejects control characters other than tabs and line breaks.
// Format characters are allowed here and removed where the text is quoted.
func multiLineText(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t'
	})
}

// ValidRoleIcon reports whether name has the shape of an icon name. The
// backend does not know the client's icon set, so it checks the shape only; a
// client that has no icon of that name shows the glyph.
func ValidRoleIcon(name string) bool {
	return len(name) <= MaxRoleIconChars && roleIconPattern.MatchString(name)
}

// roleIconPattern is lowercase letters and digits in groups joined by single
// hyphens, so a name is safe in a module path or a class name.
var roleIconPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// glyphText allows the zero-width joiner of emoji sequences and no other
// control or format character.
func glyphText(text string) bool {
	return !strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != '‍')
	})
}
