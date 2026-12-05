package backend

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/resources"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

// maxRolesBodyBytes fits a full table of roles at their longest.
const maxRolesBodyBytes = 16 << 20

type rolesReplaceInput struct {
	Roles        []resources.Role `json:"roles"`
	BaseRevision *uint64          `json:"baseRevision,omitempty"`
}

type roleCreateInput struct {
	Role         resources.Role `json:"role"`
	BaseRevision *uint64        `json:"baseRevision,omitempty"`
}

func rolesResponse(state resources.RoleState) map[string]any {
	roles := state.Roles
	if roles == nil {
		roles = []resources.Role{}
	}
	return map[string]any{"version": protocol.Version, "revision": state.Revision, "roles": roles}
}

// handleRoles serves /v1/roles and /v1/roles/{id}.
func (s *Server) handleRoles(w http.ResponseWriter, r *http.Request) {
	if s.roles == nil {
		writeJSONError(w, http.StatusNotImplemented, "roles are unavailable")
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/v1/roles")
	if rest == "" || rest == "/" {
		switch r.Method {
		case http.MethodGet:
			state, err := s.roles.Snapshot()
			if err != nil {
				s.roleError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rolesResponse(state))
		case http.MethodPut:
			var in rolesReplaceInput
			if err := decodeJSONLimit(w, r, &in, maxRolesBodyBytes); err != nil {
				return
			}
			if in.Roles == nil {
				writeJSONError(w, http.StatusBadRequest, "roles is required")
				return
			}
			state, err := s.roles.Replace(in.Roles, in.BaseRevision)
			s.writeRoles(w, http.StatusOK, state, err)
		case http.MethodPost:
			var in roleCreateInput
			if err := decodeJSONLimit(w, r, &in, maxRolesBodyBytes); err != nil {
				return
			}
			state, err := s.roles.Create(in.Role, in.BaseRevision)
			s.writeRoles(w, http.StatusCreated, state, err)
		default:
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		}
		return
	}
	id := strings.TrimPrefix(rest, "/")
	if !resources.ValidRoleID(id) {
		writeJSONError(w, http.StatusBadRequest, "invalid role id")
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var in resources.RolePatch
		if err := decodeJSONLimit(w, r, &in, maxRolesBodyBytes); err != nil {
			return
		}
		state, err := s.roles.Patch(id, in)
		s.writeRoles(w, http.StatusOK, state, err)
	case http.MethodDelete:
		var base *uint64
		if raw := r.URL.Query().Get("baseRevision"); raw != "" {
			value, err := strconv.ParseUint(raw, 10, 64)
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, "baseRevision must be an unsigned integer")
				return
			}
			base = &value
		}
		state, err := s.roles.Delete(id, base)
		s.writeRoles(w, http.StatusOK, state, err)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) writeRoles(w http.ResponseWriter, status int, state resources.RoleState, err error) {
	if err != nil {
		s.roleError(w, err)
		return
	}
	writeJSON(w, status, rolesResponse(state))
}

// roleError maps role store errors to statuses; file system errors are
// logged, not returned.
func (s *Server) roleError(w http.ResponseWriter, err error) {
	var invalid *resources.RoleInvalidError
	switch {
	case errors.As(err, &invalid):
		writeJSONError(w, http.StatusBadRequest, invalid.Error())
	case errors.Is(err, resources.ErrRoleConflict):
		writeJSONError(w, http.StatusConflict, "the role table changed or the role ID exists; reload and retry")
	case errors.Is(err, resources.ErrRoleNotFound):
		writeJSONError(w, http.StatusNotFound, "role not found")
	default:
		log.Printf("backend: roles: %v", err)
		writeJSONError(w, http.StatusInternalServerError, "the role table could not be read or written")
	}
}

// errRoleUnavailable is a create request's role that cannot be used; the
// message names the role ID, which has been checked for its shape.
type errRoleUnavailable struct{ message string }

func (e *errRoleUnavailable) Error() string { return e.message }

// resolveCreateRole turns a create request's role_id into the session's role
// snapshot and the role's model, if any.
func (s *Server) resolveCreateRole(roleID string) (*session.RoleSnapshot, *protocol.ModelRef, int, error) {
	if roleID == "" {
		return nil, nil, 0, nil
	}
	if !resources.ValidRoleID(roleID) {
		return nil, nil, http.StatusBadRequest, errors.New("role_id is invalid")
	}
	if s.roles == nil {
		return nil, nil, http.StatusBadRequest, &errRoleUnavailable{fmt.Sprintf("role %q does not exist", roleID)}
	}
	role, found, err := s.roles.Get(roleID)
	if err != nil {
		log.Printf("backend: read role %s: %v", roleID, err)
		return nil, nil, http.StatusInternalServerError, errors.New("the role table could not be read")
	}
	if !found {
		return nil, nil, http.StatusBadRequest, &errRoleUnavailable{fmt.Sprintf("role %q does not exist", roleID)}
	}
	if !role.Enabled {
		return nil, nil, http.StatusBadRequest, &errRoleUnavailable{fmt.Sprintf("role %q is disabled", roleID)}
	}
	snapshot := &session.RoleSnapshot{ID: role.ID, Name: role.Name, Prompt: role.Prompt, Access: role.Access}
	if role.Avatar != nil {
		snapshot.Avatar = &session.RoleAvatar{Glyph: role.Avatar.Glyph, Color: role.Avatar.Color, Icon: role.Avatar.Icon}
	}
	var model *protocol.ModelRef
	if role.Model != nil {
		model = &protocol.ModelRef{Provider: role.Model.Provider, Model: role.Model.Model}
	}
	return snapshot, model, 0, nil
}

// roleView is the summary's projection of a role snapshot. Text from the
// snapshot is shown as untrusted short text.
func roleView(role *session.RoleSnapshot) *protocol.SessionRole {
	if role == nil {
		return nil
	}
	out := &protocol.SessionRole{ID: roleShortText(role.ID, resources.MaxRoleIDLen), Name: roleShortText(role.Name, resources.MaxRoleNameChars)}
	if role.Avatar != nil {
		out.Avatar = &protocol.RoleAvatar{Glyph: roleGlyph(role.Avatar.Glyph), Color: roleShortText(role.Avatar.Color, 16)}
		// A snapshot is read from disk, so its icon is shown only in the stored shape.
		if resources.ValidRoleIcon(role.Avatar.Icon) {
			out.Avatar.Icon = role.Avatar.Icon
		}
	}
	if role.ReadOnly() {
		out.Access = session.RoleAccessReadOnly
	}
	return out
}

// roleShortText keeps text to one bounded line without control or format
// characters, so a name cannot break a prompt line or reorder a card.
func roleShortText(text string, limit int) string {
	text = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, text)
	text = strings.TrimSpace(strings.Join(strings.FieldsFunc(text, unicode.IsControl), " "))
	if utf8.RuneCountInString(text) > limit {
		text = string([]rune(text)[:limit])
	}
	return text
}

// roleGlyph is roleShortText that keeps the zero-width joiner of emoji.
func roleGlyph(glyph string) string {
	glyph = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != '‍') {
			return -1
		}
		return r
	}, glyph)
	if utf8.RuneCountInString(glyph) > 8 {
		glyph = string([]rune(glyph)[:8])
	}
	return glyph
}

// rolePromptText bounds a role prompt and drops control characters other
// than line breaks and tabs, and all format characters.
func rolePromptText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\t':
			return r
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, text)
	text = strings.TrimSpace(text)
	if utf8.RuneCountInString(text) > resources.MaxRolePromptChars {
		text = strings.TrimSpace(string([]rune(text)[:resources.MaxRolePromptChars]))
	}
	return text
}

// readOnlyRoleText tells the model what a read-only role leaves it.
const readOnlyRoleText = "This session's role is read-only: you can read files, search and ask the user, but you cannot change files, run commands, start sessions or subagents, or use any other tool. If the user asks for a change, explain what to change instead of making it."

// roleNote is the per-run system prompt addition for the session's role. The
// prompt is the user's own instruction; the name is quoted as one short line.
// It is added to every run and never saved to history.
func roleNote(role *session.RoleSnapshot) string {
	if role == nil {
		return ""
	}
	prompt := rolePromptText(role.Prompt)
	readOnly := role.ReadOnly()
	if prompt == "" && !readOnly {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n## Session role\n")
	if name := roleShortText(role.Name, resources.MaxRoleNameChars); name != "" {
		fmt.Fprintf(&b, "You are working in the role %q.\n", name)
	}
	if readOnly {
		b.WriteString(readOnlyRoleText + "\n")
	}
	if prompt != "" {
		b.WriteString("\n" + prompt + "\n")
	}
	return b.String()
}

// sessionRole reads the role of id from its metadata. An error means the
// metadata could not be read; callers treat that as a refusal.
func (s *Server) sessionRole(id string) (*session.RoleSnapshot, error) {
	if s.store == nil {
		return nil, nil
	}
	meta, err := s.store.Meta(id)
	if err != nil {
		return nil, err
	}
	return meta.Role, nil
}
