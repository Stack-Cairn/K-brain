package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"regexp"
	"slices"
	"strings"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/resources"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// Role dispatch (capability agent_roles). A user message may name roles
// (options.referenced_roles, sent by the client from the composer's role
// mentions). The backend trusts only that list, never the message text, the
// model's arguments or the history: the run the message starts records it in
// Meta.NamedRoles, and StartSession with one of those roles and initiation
// "instructed" opens the child without asking, once per role, in that run and
// the child report runs that follow it. The next user run replaces the list.
// Every other limit on StartSession still applies; naming a role only skips
// the question to the user. A user's answer to a card for a role (yes or no)
// uses its naming up, and stopping a run clears the list. All of this needs
// options.agent_roles: without it StartSession has no role argument or
// roster and referenced_roles is ignored.

const (
	// maxReferencedRoles bounds the roles one message may name.
	maxReferencedRoles = 8
	// maxReferencedRoleEntries bounds the raw list, duplicates included.
	maxReferencedRoleEntries = 64
	// maxRosterRoles bounds the roles listed in StartSession's description.
	maxRosterRoles = 30
)

// normalizeReferencedRoles checks the shape of options.referenced_roles and
// drops duplicates. Whether each role exists is checked per session
// (usableReferencedRoles): a deleted role must not fail the message.
func normalizeReferencedRoles(in []protocol.ReferencedRole) ([]protocol.ReferencedRole, error) {
	if len(in) == 0 {
		return nil, nil
	}
	if len(in) > maxReferencedRoleEntries {
		return nil, fmt.Errorf("options.referenced_roles has more than %d entries", maxReferencedRoleEntries)
	}
	var out []protocol.ReferencedRole
	for i, ref := range in {
		if !resources.ValidRoleID(ref.ID) {
			return nil, fmt.Errorf("options.referenced_roles[%d].id is invalid", i)
		}
		if !slices.ContainsFunc(out, func(r protocol.ReferencedRole) bool { return r.ID == ref.ID }) {
			out = append(out, protocol.ReferencedRole{ID: ref.ID})
		}
	}
	if len(out) > maxReferencedRoles {
		return nil, fmt.Errorf("options.referenced_roles may name at most %d roles", maxReferencedRoles)
	}
	return out, nil
}

// usableReferencedRoles keeps the references to roles that exist and are
// enabled. A read-only session (no StartSession), a missing or unreadable
// role table, or an unreadable session keeps none.
func (s *Server) usableReferencedRoles(sessionID string, refs []protocol.ReferencedRole) []protocol.ReferencedRole {
	if len(refs) == 0 || s.roles == nil {
		return nil
	}
	if role, err := s.sessionRole(sessionID); err != nil || role.ReadOnly() {
		return nil
	}
	enabled, err := s.enabledRoles()
	if err != nil {
		return nil
	}
	var out []protocol.ReferencedRole
	for _, ref := range refs {
		if slices.ContainsFunc(enabled, func(r resources.Role) bool { return r.ID == ref.ID }) {
			out = append(out, ref)
		}
	}
	return out
}

// enabledRoles reads the enabled roles of the role table.
func (s *Server) enabledRoles() ([]resources.Role, error) {
	if s.roles == nil {
		return nil, nil
	}
	state, err := s.roles.Snapshot()
	if err != nil {
		log.Printf("backend: read roles: %v", err)
		return nil, err
	}
	return slices.DeleteFunc(state.Roles, func(r resources.Role) bool { return !r.Enabled }), nil
}

// userRun reports a run the user started: not a wake, goal round, child
// report run, unattended or delegated run.
func userRun(ctx context.Context) bool {
	return !runtimePromptRun(ctx) && !isUnattendedRun(ctx) && !isDelegatedRun(ctx)
}

// namedRoleRun reports a run that may use the session's named roles: a user
// run, or a child report run (it follows the user run that named them).
func namedRoleRun(ctx context.Context) bool {
	if isUnattendedRun(ctx) || isDelegatedRun(ctx) {
		return false
	}
	return isChildReportRun(ctx) || !runtimePromptRun(ctx)
}

// namedRolesOf reads Meta.NamedRoles as stored, never wider than a request
// could make it: valid IDs only, no duplicates, at most maxReferencedRoles.
func namedRolesOf(meta session.Meta) []string {
	var out []string
	for _, id := range meta.NamedRoles {
		if len(out) == maxReferencedRoles {
			break
		}
		if resources.ValidRoleID(id) && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// recordNamedRolesLocked replaces the session's named roles when a user run
// is accepted: with this message's usable references, or none. Other runs
// leave them. It runs under rt.mu before the run is accepted; the returned
// undo puts the old list back when acceptance fails afterwards. A failed
// write refuses the run: the old list must not outlive the new message.
func (s *Server) recordNamedRolesLocked(ctx context.Context, rt *runtimeSession, options protocol.RunOptions) (func(), error) {
	if s.store == nil || !userRun(ctx) {
		return nil, nil
	}
	var ids []string
	for _, ref := range options.ReferencedRoles {
		ids = append(ids, ref.ID)
	}
	previous, err := s.store.SetNamedRoles(rt.id, ids)
	if err != nil {
		log.Printf("backend: record named roles of %s: %v", rt.id, err)
		return nil, errors.New("could not record the roles named in this message")
	}
	if slices.Equal(previous, ids) {
		return nil, nil
	}
	return func() {
		if _, err := s.store.SetNamedRoles(rt.id, previous); err != nil {
			log.Printf("backend: restore named roles of %s: %v", rt.id, err)
		}
	}, nil
}

// takeNamedRole uses the session's one direct start of role. An error counts
// as not named: the call asks instead.
func (s *Server) takeNamedRole(sessionID, role string) bool {
	taken, err := s.store.TakeNamedRole(sessionID, role)
	if err != nil {
		log.Printf("backend: use named role %s of %s: %v", role, sessionID, err)
		return false
	}
	return taken
}

// dropNamedRole removes role from the named roles once the user answered a
// card for it, whatever the answer.
func (s *Server) dropNamedRole(sessionID, role string) {
	if _, err := s.store.TakeNamedRole(sessionID, role); err != nil {
		log.Printf("backend: drop named role %s of %s: %v", role, sessionID, err)
	}
}

// startSessionRole resolves a StartSession role: its snapshot for the child
// and its model, if any. The error is the tool's text and lists the roles
// that can be used.
func (s *Server) startSessionRole(id string) (*session.RoleSnapshot, *protocol.ModelRef, error) {
	snapshot, model, _, err := s.resolveCreateRole(id)
	if err == nil {
		return snapshot, model, nil
	}
	var unavailable *errRoleUnavailable
	if !errors.As(err, &unavailable) {
		return nil, nil, err
	}
	enabled, readErr := s.enabledRoles()
	if readErr != nil {
		return nil, nil, errors.New(unavailable.Error())
	}
	var ids []string
	for _, role := range enabled[:min(len(enabled), maxRosterRoles)] {
		ids = append(ids, role.ID)
	}
	if len(ids) == 0 {
		return nil, nil, fmt.Errorf("%s; no roles are available, so leave role out", unavailable.Error())
	}
	return nil, nil, fmt.Errorf("%s; available roles: %s", unavailable.Error(), strings.Join(ids, ", "))
}

// startSessionToolFor is the StartSession tool with the roster of enabled
// roles. named marks the roles this run may open without asking. Without
// roles it has no roster and no role argument.
func startSessionToolFor(roles []resources.Role, named []string) tools.Tool {
	if len(roles) == 0 {
		return startSessionToolDef()
	}
	description := startSessionDescription + "\n\n" + roleRoster(roles, named)
	schema := fmt.Sprintf(`{"type":"object","additionalProperties":false,"properties":{`+
		`"title":{"type":"string","description":"Short title for the child session"},`+
		`"brief":{"type":"string","maxLength":%d,"description":"Complete, self-contained task description; the child session cannot see this conversation unless it reads it"},`+
		`"initiation":{"type":"string","enum":["instructed","suggested"],"description":"instructed: the user asked for this child session in their message. suggested: you decided it would help"},`+
		`"reason":{"type":"string","description":"Required when suggested: one sentence on why a child session helps"},`+
		`"role":{"type":"string","maxLength":%d,"description":"Optional: the id of a role from the list in the description; the child session works in that role"}`+
		`},"required":["title","brief","initiation"]}`, maxStartSessionBriefChars, resources.MaxRoleIDLen)
	return tools.Tool{Def: ai.NewTool(StartSessionToolName, description, schema)}
}

// roleRoster lists roles for the model: the named ones first, then the rest,
// each group by name, at most maxRosterRoles. Names and descriptions are the
// user's text, kept to one bounded line; prompts are never listed.
func roleRoster(roles []resources.Role, named []string) string {
	sorted := slices.Clone(roles)
	slices.SortStableFunc(sorted, func(a, b resources.Role) int {
		an, bn := slices.Contains(named, a.ID), slices.Contains(named, b.ID)
		if an != bn {
			if an {
				return -1
			}
			return 1
		}
		if c := strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	var b strings.Builder
	b.WriteString(`Roles you can assign with the "role" argument (the child session works in that role, with the role's model when it has one):` + "\n")
	for _, role := range sorted[:min(len(sorted), maxRosterRoles)] {
		fmt.Fprintf(&b, "- %s: %s", role.ID, roleShortText(role.Name, resources.MaxRoleNameChars))
		if description := roleShortText(role.Description, resources.MaxRoleDescriptionChars); description != "" {
			b.WriteString(" — " + description)
		}
		if slices.Contains(named, role.ID) {
			b.WriteString(` [named by the user: you may open it once with initiation "instructed"]`)
		}
		b.WriteString("\n")
	}
	if rest := len(sorted) - maxRosterRoles; rest > 0 {
		fmt.Fprintf(&b, "(%d more roles are not listed.)\n", rest)
	}
	b.WriteString(`A role the user did not name is your own choice: use initiation "suggested", and the user is asked first.`)
	return b.String()
}

// Narrow the tool list only for a role-only assignment. A mixed request can
// need both tools. Only a structured mention authorizes direct assignment.
var (
	roleAssignment = regexp.MustCompile(
		`(?:交给|交給|交办给|交辦給|找|挑|选|選|安排|委派|派给|分派给|调用|調用|使用|让|讓|请|請|开|開)(?:\s|一个|一個|几个|幾個|一些|合适|合適|内置|內置|预设|預設|启用|啟用|的|新)*(?:职位|職位|岗位|崗位|子会话|子會話|(?i:built[- ]in roles?\b))|` +
			`(?i:\b(?:assign to|delegate to|hand off to|pick|choose|ask|use|open|start)\s+(?:(?:a|an|the|some|suitable|available|enabled|built[- ]in|new|few|several)\s+)*(?:roles?|positions?|child sessions?)\b)`,
	)
	privateWorker = regexp.MustCompile(`(?i:\b(?:sub[- ]?agents?|private workers?)\b)|子代理|子智能体|子智能體`)
	// Match only a refusal immediately governing the worker mention. A
	// negation elsewhere may describe a separate task or its outcome.
	workerRefusal = regexp.MustCompile(
		`(?i:\b(?:not|never|don[’']t|avoid|skip|without|no)\s+(?:(?:use|using|ask|asking|call|calling|start|starting|spawn|spawning|delegate to|delegating to)\s+)?(?:(?:a|an|the|any|private)\s+)*)$|` +
			`(?:不要|不用|不必|无需|無需|禁止|別|别)\s*(?:(?:使用|用|调用|調用|启动|啟動|开|開|让|讓|一个|一個|任何|普通|私有|私人|私下|的)\s*)*$`,
	)
	quotedExample   = regexp.MustCompile("(?s:```.*?```|`[^`]*`)|\"[^\"\n]*\"|“[^”]*”|‘[^’]*’|「[^」]*」|『[^』]*』")
	clauseBreak     = regexp.MustCompile(`[。！？；，.!?;,\n]+|(?i:\bbut\b)|而是|但是|但`)
	negativeRequest = regexp.MustCompile(`(?i:\b(?:not|never|avoid|skip|don[’']t)\b)|不要|不用|不必|无需|無需|禁止|別|别`)
)

func requestsRoleDispatch(in protocol.PromptRequest, refs []protocol.ReferencedRole) bool {
	role := len(refs) > 0
	inspect := func(text string) bool {
		for _, clause := range clauseBreak.Split(quotedExample.ReplaceAllString(text, " "), -1) {
			previousEnd := 0
			for _, worker := range privateWorker.FindAllStringIndex(clause, -1) {
				if !workerRefusal.MatchString(clause[previousEnd:worker[0]]) {
					return true
				}
				previousEnd = worker[1]
			}
			if assignment := roleAssignment.FindStringIndex(clause); assignment != nil && !negativeRequest.MatchString(clause[:assignment[0]]) {
				role = true
			}
		}
		return false
	}
	if inspect(in.Prompt) {
		return false
	}
	for _, block := range in.Content {
		if block.Type == protocol.ContentText && inspect(block.Text) {
			return false
		}
	}
	return role
}

const roleDispatchNote = `

## Delegating work to roles
When the user asks a built-in role, position, or role-based agent to do work, open a visible child conversation with StartSession for each assigned role. This includes requests to choose suitable roles yourself, even without an @mention. Use the role ID from the StartSession roster. For a role you choose, use initiation "suggested" and give the reason for asking. Only a role marked as named can use its one-time direct assignment.
A subagent is a private worker without a roster role. Use it for ordinary subagent work, including when the user explicitly asks for a private subagent. Never substitute it for a role assignment. If the role is unavailable, explain that to the user. After a declined assignment, honor Skip or Do it here for that task.`

// namedRolesNote tells the model which roles this message named. Names come
// from the role table, not the client.
func (s *Server) namedRolesNote(refs []protocol.ReferencedRole) string {
	if len(refs) == 0 {
		return ""
	}
	enabled, err := s.enabledRoles()
	if err != nil {
		return ""
	}
	var parts []string
	for _, ref := range refs {
		i := slices.IndexFunc(enabled, func(r resources.Role) bool { return r.ID == ref.ID })
		if i < 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%q (id %s)", roleShortText(enabled[i].Name, resources.MaxRoleNameChars), ref.ID))
	}
	if len(parts) == 0 {
		return ""
	}
	return "\n\n## Roles named by the user\nThe user named these roles in this message: " + strings.Join(parts, ", ") + ".\n" +
		`When the message asks one of them to do something, open a child session for it with StartSession, role set to its id and initiation "instructed". Each named role can be opened this way once.` + "\n"
}

// offersTool reports whether list has a tool called name.
func offersTool(list []tools.Tool, name string) bool {
	return slices.ContainsFunc(list, func(t tools.Tool) bool { return t.Def.Function.Name == name })
}

// startedChildForCall is the child a StartSession call of runID already
// opened (a retried call with the same tool call id), as the call's result.
func (s *Server) startedChildForCall(parentID, runID, toolCallID string) (string, bool) {
	if toolCallID == "" {
		return "", false
	}
	children, err := s.store.ChildrenOf(parentID)
	if err != nil {
		return "", false
	}
	for _, child := range children {
		if d := child.Delegation; d != nil && d.ParentRunID == runID && d.ParentToolCall == toolCallID {
			out, err := json.Marshal(startSessionResult{SessionID: child.ID, Title: child.Title, Status: "already_started", ClientRequestID: d.ClientRequestID, Role: roleView(child.Role)})
			if err != nil {
				return "", false
			}
			return string(out), true
		}
	}
	return "", false
}
