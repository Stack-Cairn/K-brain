package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/approval"
	"github.com/Stack-Cairn/K-brain/internal/permissions"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/resources"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// StartSessionToolName is the tool a model opens a child session with.
const StartSessionToolName = "StartSession"

const (
	defaultChildSessionLimit   = 5
	maxStartSessionBriefChars  = 20000
	maxStartSessionReasonChars = 1000

	startSessionInstructed = "instructed"
	startSessionSuggested  = "suggested"
	// startSessionDoHere is the reason a client sends with a reject decision
	// when the user wants the task done in the current conversation.
	startSessionDoHere = "do_here"

	startSessionDoHereText   = "The user wants this handled in the current conversation instead of a child session. Do the task yourself here, without delegating it to another session or subagent."
	startSessionDeclinedText = "The user declined this child session. Skip this task, including delegation to another session or subagent, unless the user asks again."
)

const startSessionDescription = `Open a child session: a separate conversation under this one that works on a task by itself, with the same workspace, tools and model.

Rules:
- Use initiation "instructed" only when the user's message asks for a child session (or for work to be handed off to one). When you decide on your own that a child session would help, use "suggested" and give a one-sentence reason; the user is asked first and may start it, have you do the task here, or skip it.
- The brief must be complete and self-contained. The child session does not see this conversation unless it reads it with ReadConversation, so include the goal, the relevant files and facts, constraints and what "done" means.

The child session starts at once and runs on its own; this conversation goes on without waiting. When it finishes, its last reply comes back to this conversation as a child session report, and this conversation may continue then. Read the child in full with ReadConversation (its ID is in the result) when the report is not enough.`

var startSessionSchema = fmt.Sprintf(`{"type":"object","additionalProperties":false,"properties":{`+
	`"title":{"type":"string","description":"Short title for the child session"},`+
	`"brief":{"type":"string","maxLength":%d,"description":"Complete, self-contained task description; the child session cannot see this conversation unless it reads it"},`+
	`"initiation":{"type":"string","enum":["instructed","suggested"],"description":"instructed: the user asked for this child session in their message. suggested: you decided it would help"},`+
	`"reason":{"type":"string","description":"Required when suggested: one sentence on why a child session helps"}`+
	`},"required":["title","brief","initiation"]}`, maxStartSessionBriefChars)

// startSessionPermissionOptions are the answers to a suggested child session.
// do_here is answered with decision "reject" and reason "do_here".
var startSessionPermissionOptions = []protocol.PermissionOption{
	{ID: "allow_once", Label: "Start", Kind: "allow_once"},
	{ID: startSessionDoHere, Label: "Do it here", Kind: "reject_once"},
	{ID: "reject", Label: "Skip", Kind: "reject_once"},
}

func startSessionToolDef() tools.Tool {
	return tools.Tool{Def: ai.NewTool(StartSessionToolName, startSessionDescription, startSessionSchema)}
}

type delegatedRunKey struct{}

// withDelegatedRun marks the run a StartSession call starts in the child
// session: its user message carries ai.OriginDelegated and it is not a run the
// user started (no LastRun write).
func withDelegatedRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, delegatedRunKey{}, true)
}

func isDelegatedRun(ctx context.Context) bool {
	delegated, _ := ctx.Value(delegatedRunKey{}).(bool)
	return delegated
}

// withStartSessionTool adds StartSession to a run's extra tools when the run
// asks for it, runs in agent mode outside plan mode, and its session is
// neither a subagent session nor already at the deepest level that may open
// children. It runs under rt.mu.
func (s *Server) withStartSessionTool(extra []tools.Tool, rt *runtimeSession, runID string, in protocol.PromptRequest, options protocol.RunOptions) []tools.Tool {
	extra, _ = s.withStartSessionToolIn(context.Background(), extra, rt, runID, in, options)
	return extra
}

// withStartSessionToolIn is withStartSessionTool for the run ctx. The tool's
// description lists the enabled roles, read now, marking the session's named
// roles when this run may use them. The boolean reports whether the backend
// tool has a role roster.
func (s *Server) withStartSessionToolIn(ctx context.Context, extra []tools.Tool, rt *runtimeSession, runID string, in protocol.PromptRequest, options protocol.RunOptions) ([]tools.Tool, bool) {
	if s.store == nil || !options.ChildSessions || options.Mode != "agent" || options.PlanModeEnabled || options.ReadOnlyRole {
		return extra, false
	}
	meta, err := s.store.Meta(rt.id)
	if err != nil || meta.TaskID != "" {
		return extra, false
	}
	if depth, err := s.store.Depth(rt.id); err != nil || depth >= session.MaxChildDepth-1 {
		return extra, false
	}
	// Roles only for clients that show them on the card (options.agent_roles).
	var roles []resources.Role
	var named []string
	if options.AgentRoles {
		roles, _ = s.enabledRoles()
		if namedRoleRun(ctx) {
			named = namedRolesOf(meta)
		}
	}
	tool := startSessionToolFor(roles, named)
	// Subagents work for this run; opening sessions is the run's own decision.
	tool.NoInherit = true
	tool.Run = func(ctx context.Context, raw json.RawMessage) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		args, err := parseStartSessionArgsFor(raw, options.AgentRoles)
		if err != nil {
			return "", err
		}
		return s.startChildSession(ctx, rt, runID, in, options, args)
	}
	return append(extra, tool), len(roles) > 0
}

// withoutStartSessionReview exempts from the AI action review only the
// StartSession calls that will ask the user (askStartSession needs a person
// anyway); an instructed call that would open a child at once is reviewed like
// any action, so a tainted run still asks first. Its result is the backend's,
// not untrusted output, and skips the output review. Only runs with
// child_sessions use it; their options cannot name a client tool StartSession.
func withoutStartSessionReview(hooks tools.ReviewHooks, asksUser func(context.Context, json.RawMessage) bool) tools.ReviewHooks {
	before, after := hooks.Before, hooks.After
	return tools.ReviewHooks{
		Before: func(ctx context.Context, name string, args json.RawMessage) (context.Context, error) {
			if name == StartSessionToolName && asksUser(ctx, args) {
				// No review approval is passed on to the call, and the call must ask
				// even if a slot frees up before it takes the lock.
				ctx = context.WithValue(ctx, approval.ReviewedActionKey{}, "")
				return context.WithValue(ctx, startSessionMustAskKey{}, true), ctx.Err()
			}
			return before(ctx, name, args)
		},
		After: func(ctx context.Context, name string, args json.RawMessage, result tools.Result) tools.Result {
			if name == StartSessionToolName {
				return result
			}
			return after(ctx, name, args, result)
		},
	}
}

type startSessionMustAskKey struct{}

func startSessionMustAsk(ctx context.Context) bool {
	must, _ := ctx.Value(startSessionMustAskKey{}).(bool)
	return must
}

// startSessionAsksUser reports whether a StartSession call with raw arguments
// would ask the user rather than open a child at once. Calls that cannot open
// a child at all (bad arguments, a missing session) count as asking: they have
// no effect to review.
func (s *Server) startSessionAsksUser(ctx context.Context, rt *runtimeSession, options protocol.RunOptions, raw json.RawMessage) bool {
	args, err := parseStartSessionArgsFor(raw, options.AgentRoles)
	if err != nil {
		return true
	}
	meta, err := s.store.Meta(rt.id)
	if err != nil {
		return true
	}
	if startSessionInitiation(ctx, meta, args) != startSessionInstructed {
		return true
	}
	return s.runningChildSessions(rt.id) >= childSessionLimit(options)
}

// startSessionInitiation is the initiation a call starts from: runs nobody is
// watching and sessions a model opened never start a child on the model's
// word alone. A call with a role starts one at once only when the user named
// that role (Meta.NamedRoles, from options.referenced_roles) and the run may
// use it; the model's own "instructed" is not enough. The caller still takes
// the role from the list before opening the child.
func startSessionInitiation(ctx context.Context, meta session.Meta, args startSessionArgs) string {
	if args.Role != "" {
		if args.Initiation == startSessionInstructed && namedRoleRun(ctx) && !startSessionMustAsk(ctx) && slices.Contains(namedRolesOf(meta), args.Role) {
			return startSessionInstructed
		}
		return startSessionSuggested
	}
	if isUnattendedRun(ctx) || runtimePromptRun(ctx) || meta.Origin == session.OriginModel || startSessionMustAsk(ctx) {
		return startSessionSuggested
	}
	return args.Initiation
}

func childSessionLimit(options protocol.RunOptions) int {
	if options.ChildSessionLimit <= 0 {
		return defaultChildSessionLimit
	}
	return options.ChildSessionLimit
}

type startSessionArgs struct {
	Title      string
	Brief      string
	Initiation string
	Reason     string
	// Role is a role ID from /v1/roles; empty opens a child without a role.
	Role string
}

func parseStartSessionArgs(raw json.RawMessage) (startSessionArgs, error) {
	return parseStartSessionArgsFor(raw, true)
}

// parseStartSessionArgsFor refuses "role" in a run without agent_roles: the
// tool has no such argument there.
func parseStartSessionArgsFor(raw json.RawMessage, roles bool) (startSessionArgs, error) {
	var in struct {
		Title      *string `json:"title"`
		Brief      *string `json:"brief"`
		Initiation *string `json:"initiation"`
		Reason     *string `json:"reason"`
		Role       *string `json:"role"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return startSessionArgs{}, errors.New("arguments must be a JSON object with string fields")
	}
	if !roles && in.Role != nil {
		return startSessionArgs{}, errors.New(`unknown argument "role": this run cannot assign roles; leave role out`)
	}
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return strings.TrimSpace(*value)
	}
	out := startSessionArgs{Title: oneLine(text(in.Title)), Brief: text(in.Brief), Initiation: text(in.Initiation), Reason: oneLine(text(in.Reason)), Role: text(in.Role)}
	switch {
	case out.Role != "" && !resources.ValidRoleID(out.Role):
		return startSessionArgs{}, errors.New("role must be a role id from the list in the tool description")
	case out.Title == "":
		return startSessionArgs{}, errors.New("title must be a non-empty string")
	case out.Brief == "":
		return startSessionArgs{}, errors.New("brief must be a non-empty string")
	case utf8.RuneCountInString(out.Brief) > maxStartSessionBriefChars:
		return startSessionArgs{}, fmt.Errorf("brief must be at most %d characters", maxStartSessionBriefChars)
	case out.Initiation != startSessionInstructed && out.Initiation != startSessionSuggested:
		return startSessionArgs{}, errors.New(`initiation must be "instructed" or "suggested"`)
	case out.Initiation == startSessionSuggested && out.Reason == "":
		return startSessionArgs{}, errors.New("reason is required when initiation is suggested")
	}
	if utf8.RuneCountInString(out.Title) > maxReferencedConversationTitleChars {
		out.Title = string([]rune(out.Title)[:maxReferencedConversationTitleChars])
	}
	if utf8.RuneCountInString(out.Reason) > maxStartSessionReasonChars {
		out.Reason = string([]rune(out.Reason)[:maxStartSessionReasonChars])
	}
	return out, nil
}

// oneLine folds control characters (newlines included) into single spaces and
// drops bidi controls, which could reorder the text in a permission card.
func oneLine(text string) string {
	text = strings.Map(func(r rune) rune {
		if isBidiControl(r) {
			return -1
		}
		return r
	}, text)
	return strings.TrimSpace(strings.Join(strings.FieldsFunc(text, unicode.IsControl), " "))
}

// isBidiControl reports the bidi embedding, override and isolate controls.
func isBidiControl(r rune) bool {
	return (r >= '‪' && r <= '‮') || (r >= '⁦' && r <= '⁩')
}

// startChildSession carries out one StartSession call of the run runID in rt.
func (s *Server) startChildSession(ctx context.Context, rt *runtimeSession, runID string, in protocol.PromptRequest, options protocol.RunOptions, args startSessionArgs) (string, error) {
	toolCallID := tools.ToolCallID(ctx)
	if args.Role != "" {
		// A retried call answers with the child it already opened; it neither
		// asks nor uses the role again.
		rt.childStart.Lock()
		out, ok := s.startedChildForCall(rt.id, runID, toolCallID)
		rt.childStart.Unlock()
		if ok {
			return out, nil
		}
	}
	meta, err := s.store.Meta(rt.id)
	if err != nil {
		return "", errors.New("this conversation is no longer available")
	}
	// A run that may not act on anything needing approval opens no child, and
	// a remembered deny rule refuses the tool in every mode. Allow and ask
	// rules do not apply: they must not answer a suggestion for the user.
	if options.ApprovalPolicy == "deny" {
		return "", errors.New("approval policy denies opening a child session; do the task here or skip it")
	}
	if err := s.checkStartSessionRules(ctx, rt, options); err != nil {
		return "", err
	}
	var asked roleChoice
	if args.Role != "" {
		// Checked before anything is asked or used. A card shows this snapshot,
		// and a child the user agrees to opens with it.
		snapshot, model, err := s.startSessionRole(args.Role)
		if err != nil {
			return "", err
		}
		asked = roleChoice{snapshot: snapshot, model: model}
	}
	limit := childSessionLimit(options)
	initiation := startSessionInitiation(ctx, meta, args)
	if initiation == startSessionInstructed {
		// Count, use the named role, create and start under one lock so
		// parallel calls cannot all pass the limit or all use the role.
		rt.childStart.Lock()
		if args.Role != "" {
			if out, ok := s.startedChildForCall(rt.id, runID, toolCallID); ok {
				rt.childStart.Unlock()
				return out, nil
			}
		}
		// No one waits here, so the role is read once, under the lock.
		var direct roleChoice
		if args.Role != "" {
			snapshot, model, err := s.startSessionRole(args.Role)
			if err != nil {
				rt.childStart.Unlock()
				return "", err
			}
			direct = roleChoice{snapshot: snapshot, model: model}
		}
		// A role is used only once the limit allows the child, and is not
		// given back if creating or starting it fails.
		if s.runningChildSessions(rt.id) < limit && (args.Role == "" || s.takeNamedRole(rt.id, args.Role)) {
			defer rt.childStart.Unlock()
			return s.createAndStartChild(ctx, rt, runID, in, options, args, initiation, direct)
		}
		rt.childStart.Unlock()
		initiation = startSessionSuggested
	}
	allowed, text, err := s.askStartSession(ctx, rt, runID, options, args, roleView(asked.snapshot))
	if err != nil {
		// Not answered (stopped, unattended, not published): the role stays named.
		return text, err
	}
	if args.Role != "" {
		// The user answered a card for this role, yes or no: its naming is used up.
		s.dropNamedRole(rt.id, args.Role)
	}
	if !allowed {
		return text, nil
	}
	rt.childStart.Lock()
	defer rt.childStart.Unlock()
	if args.Role != "" {
		if out, ok := s.startedChildForCall(rt.id, runID, toolCallID); ok {
			return out, nil
		}
		// The user agreed to the card's role; a role deleted or disabled since
		// opens nothing.
		current, _, err := s.startSessionRole(args.Role)
		if err != nil {
			return "", fmt.Errorf("the role is no longer available, so no child session was opened: %v", err)
		}
		// A role made read-only while the card was open is not opened writable.
		if current.ReadOnly() && !asked.snapshot.ReadOnly() {
			return "", errors.New("the role became read-only after it was offered, so no child session was opened; ask again")
		}
	}
	// The policy may have changed while the card was open.
	if err := s.checkStartSessionRules(ctx, rt, options); err != nil {
		return "", err
	}
	return s.createAndStartChild(ctx, rt, runID, in, options, args, initiation, asked)
}

// roleChoice is the role a child opens with: its snapshot and its model.
type roleChoice struct {
	snapshot *session.RoleSnapshot
	model    *protocol.ModelRef
}

// checkStartSessionRules refuses creation if any applicable deny rules are unknown.
func (s *Server) checkStartSessionRules(ctx context.Context, rt *runtimeSession, options protocol.RunOptions) error {
	rt.mu.Lock()
	workingDir := ""
	if rt.agent != nil {
		workingDir = rt.agent.WorkingDir
	}
	rt.mu.Unlock()
	rule, err := s.evaluateRulesWithError(rt.id, projectRootFor(options, workingDir), tools.GateRequest{Context: ctx, Tool: StartSessionToolName})
	if rule.Effect == permissions.Deny {
		return errors.New("denied by permission rule " + rule.Rule)
	}
	if err != nil {
		return errors.New("could not check permission rules for opening a child session")
	}
	return nil
}

const errPublishPermissionPrefix = "publish permission request: "

// askStartSession asks the user about a suggested child session. It does not
// go through the run's permission gate: permission modes, tool policies and
// remembered allow rules would answer for the user, and this always needs a
// person. The caller has already applied deny rules.
func (s *Server) askStartSession(ctx context.Context, rt *runtimeSession, runID string, options protocol.RunOptions, args startSessionArgs, role *protocol.SessionRole) (bool, string, error) {
	if options.Mode == "chat" || options.ApprovalPolicy == "deny" {
		return false, "", errors.New("this run may not ask the user to open a child session; do the task here or skip it")
	}
	if isUnattendedRun(ctx) {
		return false, "", errors.New("no one can answer a child session suggestion in an unattended run; do the task here or skip it")
	}
	rt.mu.Lock()
	active := rt.runID == runID && !rt.runDone && !rt.deleted
	rt.mu.Unlock()
	if !active {
		return false, "", errors.New("interactive approval requires the owning active run")
	}
	req := tools.GateRequest{Tool: StartSessionToolName, Description: "Open a child session: " + args.Title}
	detail := &protocol.PermissionDetail{Kind: "start_session", Title: args.Title, Brief: args.Brief, Reason: args.Reason, Role: role}
	decision, reason := s.waitPermission(rt, runID, req, false, ctx, permissionPrompt{options: startSessionPermissionOptions, detail: detail})
	if err := ctx.Err(); err != nil {
		return false, "", err
	}
	if decision != tools.GateReject {
		return true, "", nil
	}
	if strings.HasPrefix(reason, errPublishPermissionPrefix) {
		return false, "", errors.New("could not ask the user about the child session")
	}
	if reason == startSessionDoHere {
		return false, startSessionDoHereText, nil
	}
	return false, startSessionDeclinedText, nil
}

type startSessionResult struct {
	SessionID       string `json:"session_id"`
	Title           string `json:"title"`
	Status          string `json:"status"`
	ClientRequestID string `json:"client_request_id"`
	RunID           string `json:"run_id,omitempty"`
	// Role is the child's role (capability agent_roles).
	Role *protocol.SessionRole `json:"role,omitempty"`
}

// delegatedRequestID is the client_request_id of the run StartSession starts
// in the child session; clients attach to it.
func delegatedRequestID(childID string) string { return "child-" + childID + "-task" }

// createAndStartChild creates the child session and starts its run, with the
// role the caller resolved. The caller holds rt.childStart.
func (s *Server) createAndStartChild(ctx context.Context, rt *runtimeSession, runID string, in protocol.PromptRequest, options protocol.RunOptions, args startSessionArgs, initiation string, choice roleChoice) (string, error) {
	// The parent run may have been stopped while the user decided.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	rt.mu.Lock()
	if rt.agent == nil || rt.deleted {
		rt.mu.Unlock()
		return "", errors.New("this conversation is no longer available")
	}
	model := protocol.ModelRef{Provider: rt.agent.Provider, Model: rt.agent.ModelName}
	rt.mu.Unlock()
	// A child created now could not start its run and might outlive Close.
	if s.shuttingDown.Load() {
		return "", errors.New("the backend is closing; no child session was opened")
	}
	// The role's model replaces the parent's; the permissions stay those of
	// childRunOptions, whatever the role.
	role := choice.snapshot
	if choice.model != nil {
		model = *choice.model
	}
	childOptions := childRunOptions(options)
	// childOptions is already persistable, ReadConversation policy included.
	encoded, err := json.Marshal(childOptions)
	if err != nil {
		return "", err
	}
	toolCallID := tools.ToolCallID(ctx)
	var starting []string
	defer func() {
		// Started (active or already settled) or discarded by now.
		for _, id := range starting {
			s.startingChildren.Delete(id)
		}
	}()
	childID, err := s.store.CreateChildWith(rt.id, session.OriginModel, "", model.Model, model.Provider, func(meta *session.Meta) {
		meta.Title = args.Title
		// Written with the session and never changed (session.ErrRoleImmutable).
		meta.Role = role
		// Marked before the session is written, so no reader sees it unmarked.
		starting = append(starting, meta.ID)
		s.startingChildren.Store(meta.ID, true)
		meta.Delegation = &session.Delegation{Brief: args.Brief, Reason: args.Reason, Initiation: initiation, ParentRunID: runID, ParentToolCall: toolCallID, ClientRequestID: delegatedRequestID(meta.ID), State: session.DelegationRunning, StartedAt: time.Now().UTC()}
		meta.LastRun = &session.LastRunOptions{Options: encoded, Model: model.Model, Provider: model.Provider, HookPolicy: in.HookPolicy, HookScopeID: in.HookScopeID}
	})
	switch {
	case errors.Is(err, session.ErrChildDepth):
		return "", errors.New("this conversation is too deep to open another child session")
	case errors.Is(err, session.ErrParentNotFound), errors.Is(err, session.ErrParentHidden):
		return "", errors.New("this conversation cannot open a child session")
	case err != nil:
		// The raw error can carry a local path.
		log.Printf("backend: create child session of %s: %v", rt.id, err)
		return "", errors.New("could not create the child session")
	}
	accepted, err := s.startDelegatedRun(childID, args.Brief, model, childOptions, in)
	if err != nil {
		s.discardChildSession(childID)
		return "", err
	}
	out, err := json.Marshal(startSessionResult{SessionID: childID, Title: args.Title, Status: "started", ClientRequestID: delegatedRequestID(childID), RunID: accepted.RunID, Role: roleView(role)})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// startDelegatedRun starts the child's first run. It is detached from the
// parent run: stopping or ending the parent does not stop the child.
func (s *Server) startDelegatedRun(childID, brief string, model protocol.ModelRef, options protocol.RunOptions, parent protocol.PromptRequest) (protocol.RunAccepted, error) {
	child, err := s.loadRuntimeByID(childID)
	if err != nil {
		log.Printf("backend: load child session %s: %v", childID, err)
		return protocol.RunAccepted{}, errors.New("could not start the child session")
	}
	defer s.releaseRuntime(child)
	accepted, status, err := s.startCanonicalRun(withDelegatedRun(context.Background()), child, protocol.PromptRequest{
		ConversationID:  childID,
		ClientRequestID: delegatedRequestID(childID),
		Prompt:          brief,
		Model:           &model,
		Options:         &options,
		HookPolicy:      parent.HookPolicy,
		HookScopeID:     parent.HookScopeID,
	})
	if err != nil {
		log.Printf("backend: start child session %s (%d): %v", childID, status, err)
		if status >= http.StatusInternalServerError {
			return protocol.RunAccepted{}, errors.New("could not start the child session")
		}
		return protocol.RunAccepted{}, fmt.Errorf("could not start the child session: %v", err)
	}
	return accepted, nil
}

// discardChildSession deletes a child session whose run did not start, the
// same way DELETE /v1/sessions/{id} does. When that handler cannot (the
// backend is closing and loads no runtime) the transcript and the files kept
// beside it are deleted directly, so no child is left with a delegation that
// never ran.
func (s *Server) discardChildSession(id string) {
	req, err := http.NewRequestWithContext(context.Background(), http.MethodDelete, "/v1/sessions/"+id, nil)
	if err == nil {
		w := &discardResponse{header: http.Header{}}
		s.deleteSession(w, req, id)
		if w.status < http.StatusBadRequest {
			return
		}
		log.Printf("backend: discard child session %s: status %d", id, w.status)
	}
	if err := s.store.Delete(id); err != nil && !errors.Is(err, session.ErrNotFound) {
		log.Printf("backend: delete child session %s: %v", id, err)
		return
	}
	if err := s.removeSessionFiles(id); err != nil {
		log.Printf("backend: remove files of child session %s: %v", id, err)
	}
}

// discardResponse collects only the status of an internal handler call.
type discardResponse struct {
	header http.Header
	status int
}

func (w *discardResponse) Header() http.Header { return w.header }
func (w *discardResponse) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(b), nil
}
func (w *discardResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

// childRunOptions derives the delegated run's options from the parent run's
// normalized options. Permissions are capped: the child asks before acting,
// and a parent that denies approvals gives a child that denies them too.
// auto_review stays, with its review settings: as normal it would let the
// sandbox run commands the parent's reviewer sees. The parent's
// ReadConversation policy stays: a child always has the tool.
func childRunOptions(parent protocol.RunOptions) protocol.RunOptions {
	out := parent
	switch parent.PermissionMode {
	case permissions.AutoEdit, permissions.FullAccess, permissions.Always, permissions.Plan:
		out.PermissionMode = permissions.Normal
	}
	out.ApprovalPolicy = "ask"
	if parent.ApprovalPolicy == "deny" {
		out.ApprovalPolicy = "deny"
	}
	out.PlanModeEnabled = false
	// Roles in a child come from its own user's runs, not the parent's client.
	out.AgentRoles = false
	out.WorkspaceRoots = slices.Clone(parent.WorkspaceRoots)
	out.MCPServerIDs = slices.Clone(parent.MCPServerIDs)
	if parent.Sandbox != nil {
		sandbox := *parent.Sandbox
		out.Sandbox = &sandbox
	}
	return persistableRunOptions(out)
}

// persistableRunOptions drops what belongs to one message only: client tools
// (and policies naming them) and referenced conversations. A ReadConversation
// selection stays: once client tools are gone it can only name the backend
// tool, and the session may be (or later become) a family session, where the
// tool exists without references. Whoever starts a run from these options must
// drop the selection when that run will not have the tool.
func persistableRunOptions(options protocol.RunOptions) protocol.RunOptions {
	out := options
	selection := options.Tools
	if selection != nil {
		copied := &protocol.ToolSelection{Policies: map[string]string{}, Enabled: slices.Clone(selection.Enabled), Disabled: slices.Clone(selection.Disabled)}
		for name, policy := range selection.Policies {
			copied.Policies[name] = policy
		}
		isClientTool := func(name string) bool {
			return slices.ContainsFunc(options.ClientTools, func(tool protocol.ClientTool) bool { return tool.Name == name })
		}
		for name := range copied.Policies {
			if isClientTool(name) {
				delete(copied.Policies, name)
			}
		}
		copied.Enabled = slices.DeleteFunc(copied.Enabled, isClientTool)
		copied.Disabled = slices.DeleteFunc(copied.Disabled, isClientTool)
		out.Tools = copied
	}
	// Named roles authorize their own message only; Meta.NamedRoles carries
	// what is left of them, never last_run or a child's options.
	out.ClientTools, out.ReferencedConversations, out.ReferencedRoles = nil, nil, nil
	return out
}

// recordLastRunLocked stores the options of a run the user started, for later
// runs the backend starts on its own. Wake runs, goal rounds, unattended and
// delegated runs are not the user's. It runs under rt.mu after acceptance.
func (s *Server) recordLastRunLocked(ctx context.Context, rt *runtimeSession, in protocol.PromptRequest) {
	if s.store == nil || in.Options == nil || runtimePromptRun(ctx) || isUnattendedRun(ctx) || isDelegatedRun(ctx) || rt.agent == nil {
		return
	}
	encoded, err := json.Marshal(persistableRunOptions(*in.Options))
	if err != nil {
		return
	}
	run := session.LastRunOptions{Options: encoded, Model: rt.agent.ModelName, Provider: rt.agent.Provider, HookPolicy: in.HookPolicy, HookScopeID: in.HookScopeID}
	if err := s.store.SetLastRun(rt.id, run); err != nil && !errors.Is(err, session.ErrNotFound) {
		log.Printf("backend: store last run options of %s: %v", rt.id, err)
	}
}

// finishDelegatedRun marks the child's delegation finished when its delegated
// run ends. Later runs in the child carry other request ids and leave it.
func (s *Server) finishDelegatedRun(ctx context.Context, rt *runtimeSession, clientRequestID string) {
	if s.store == nil || !isDelegatedRun(ctx) {
		return
	}
	if _, err := s.store.FinishDelegation(rt.id, clientRequestID); err != nil && !errors.Is(err, session.ErrNotFound) {
		log.Printf("backend: finish delegation of %s: %v", rt.id, err)
	}
}

// runningChildSessions counts the direct children of parentID with a turn
// running in this backend. It never loads a runtime.
func (s *Server) runningChildSessions(parentID string) int {
	children, err := s.store.ChildrenOf(parentID)
	if err != nil {
		log.Printf("backend: child sessions of %s: %v", parentID, err)
		return 0
	}
	running := 0
	for _, child := range children {
		if s.loadedActiveRun(child.ID) != nil {
			running++
		}
	}
	return running
}

// loadedActiveRun is the active run of id when its runtime is loaded. Lock
// order is rt.mu before s.mu, so s.mu is released before rt.mu is taken.
func (s *Server) loadedActiveRun(id string) *protocol.SessionActiveRun {
	s.mu.Lock()
	rt := s.sessions[id]
	s.mu.Unlock()
	if rt == nil {
		return nil
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.activeRunLocked()
}

// activeRunLocked describes the running turn; a compaction is not one.
func (rt *runtimeSession) activeRunLocked() *protocol.SessionActiveRun {
	if rt.deleted || rt.cancel == nil || rt.runDone || rt.runID == "" {
		return nil
	}
	requestID := ""
	for _, record := range rt.runs {
		if record.RunID == rt.runID {
			if record.Kind == "compact" {
				return nil
			}
			requestID = record.ClientRequestID
			break
		}
	}
	if requestID == "" {
		return nil
	}
	return &protocol.SessionActiveRun{RunID: rt.runID, ClientRequestID: requestID, AwaitingUser: len(rt.permissions)+len(rt.questions)+len(rt.elicitations) > 0}
}

// withRunState fills the run fields of a summary: external_run from the store,
// otherwise active_run from a loaded runtime. Callers must not hold any rt.mu.
func (s *Server) withRunState(out protocol.SessionSummary, external *session.ExternalRun) protocol.SessionSummary {
	// Read before the run: a child leaves startingChildren only once its run
	// is active or its delegation settled.
	_, starting := s.startingChildren.Load(out.ID)
	out.ExternalRun = externalRunView(external)
	out.ActiveRun = nil
	if out.ExternalRun == nil {
		out.ActiveRun = s.loadedActiveRun(out.ID)
	}
	return delegationState(out, starting)
}

// delegationStartGrace is how long a running delegation with no run serving
// it still reads as running: another backend on the same data directory may
// be between creating the child and starting its run.
const delegationStartGrace = 2 * time.Minute

// withDelegationState is delegationState for a summary whose run fields are
// already set.
func (s *Server) withDelegationState(out protocol.SessionSummary) protocol.SessionSummary {
	_, starting := s.startingChildren.Load(out.ID)
	return delegationState(out, starting)
}

// delegationState reports a stored running delegation as interrupted when no
// run serves it: none here, none in another process, the child is not being
// started here, and it is older than delegationStartGrace. Nothing is written:
// the delegated run settles the stored state itself when it ends.
func delegationState(out protocol.SessionSummary, starting bool) protocol.SessionSummary {
	if out.Delegation == nil || out.Delegation.State != session.DelegationRunning || out.ActiveRun != nil || out.ExternalRun != nil || starting {
		return out
	}
	since := out.Delegation.StartedAt
	if since.IsZero() {
		since = out.UpdatedAt
	}
	if time.Since(since) < delegationStartGrace {
		return out
	}
	delegation := *out.Delegation
	delegation.State = session.DelegationInterrupted
	out.Delegation = &delegation
	return out
}

// noteRunStateChanged tells session-change readers that the session's
// active_run changed: it is computed when served, so the stored summary alone
// would not record a change.
func (s *Server) noteRunStateChanged(rt *runtimeSession) {
	if s.store == nil {
		return
	}
	if err := s.store.RepublishSummary(rt.id); err != nil && !errors.Is(err, session.ErrClosed) {
		log.Printf("backend: republish summary of %s: %v", rt.id, err)
	}
}

func delegationView(delegation *session.Delegation) *protocol.SessionDelegation {
	if delegation == nil {
		return nil
	}
	return &protocol.SessionDelegation{Initiation: delegation.Initiation, Reason: delegation.Reason, State: delegation.State, ParentRunID: delegation.ParentRunID, ParentToolCallID: delegation.ParentToolCall, ClientRequestID: delegation.ClientRequestID, StartedAt: delegation.StartedAt}
}
