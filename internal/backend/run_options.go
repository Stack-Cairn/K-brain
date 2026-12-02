package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/permissions"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

var runReasoning = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

// alwaysKnownTools may carry a policy whether or not this session registers
// them. remember and forget are replaced by memory_manager while a memory
// runtime is attached, which the desktop backend always does; clients keep
// policies for them from sessions without one, and a policy for a missing
// tool changes nothing.
var alwaysKnownTools = map[string]bool{
	"ExitPlanMode":          true,
	tools.SSHManagerTool:    true,
	tools.WebSearchToolName: true,
	"remember":              true,
	"forget":                true,
	// StartSession exists only in some runs (options.child_sessions, depth).
	StartSessionToolName: true,
}

// unavailableToolError is the normalization error for a tool selection entry
// naming a tool the run does not have.
type unavailableToolError struct{ name string }

func (e *unavailableToolError) Error() string {
	return fmt.Sprintf("options.tools references unavailable tool %q", e.name)
}

func normalizeRunOptions(in *protocol.RunOptions, cwd string, available []tools.Tool) (protocol.RunOptions, error) {
	return normalizeRunOptionsFor("", in, cwd, available)
}

// normalizeSessionRunOptions normalizes the options of a run in rt. The run gets
// ReadConversation exactly when withSessionReadConversationTool registers it, so
// validation and registration use the same condition.
func (s *Server) normalizeSessionRunOptions(rt *runtimeSession, in *protocol.RunOptions, cwd string) (protocol.RunOptions, error) {
	readable := s.readsReferencedConversations()
	out, err := normalizeRunOptionsWith(rt.id, readable, readable && s.hasConversationFamily(rt.id), in, cwd, rt.agent.KnownTools())
	if err != nil {
		return out, err
	}
	// A role that is gone or disabled is dropped, not refused: the message
	// still goes out, without that role's authorization.
	out.ReferencedRoles = s.usableReferencedRoles(rt.id, out.ReferencedRoles)
	return out, nil
}

// normalizeRunOptionsFor normalizes the options of a run in session sessionID, which
// referenced_conversations may not name (such an entry is dropped).
func normalizeRunOptionsFor(sessionID string, in *protocol.RunOptions, cwd string, available []tools.Tool) (protocol.RunOptions, error) {
	return normalizeRunOptionsWith(sessionID, true, false, in, cwd, available)
}

// normalizeRunOptionsWith also takes whether the server can read referenced
// conversations. Where it cannot, the references are checked and then dropped:
// the run has no ReadConversation tool, so a policy naming it is refused as an
// unknown tool. family reports that the session has a parent or child session,
// which also gives the run ReadConversation.
func normalizeRunOptionsWith(sessionID string, readable, family bool, in *protocol.RunOptions, cwd string, available []tools.Tool) (protocol.RunOptions, error) {
	out := protocol.RunOptions{Mode: "agent", Search: "disabled", ApprovalPolicy: "ask"}
	if in != nil {
		out = *in
		if in.Tools != nil {
			out.Tools = &protocol.ToolSelection{
				Policies: maps.Clone(in.Tools.Policies),
				Enabled:  slices.Clone(in.Tools.Enabled),
				Disabled: slices.Clone(in.Tools.Disabled),
			}
		}
		out.WorkspaceRoots = slices.Clone(in.WorkspaceRoots)
		out.MCPServerIDs = slices.Clone(in.MCPServerIDs)
		if in.Sandbox != nil {
			sandbox := *in.Sandbox
			out.Sandbox = &sandbox
		}
	}
	if out.Sandbox != nil {
		out.Sandbox.Mode = strings.TrimSpace(out.Sandbox.Mode)
		if out.Sandbox.Mode == "" {
			out.Sandbox.Mode = "workspace"
		}
		if out.Sandbox.Mode != "workspace" {
			return protocol.RunOptions{}, fmt.Errorf("options.sandbox.mode must be workspace")
		}
	}
	if out.Mode == "" {
		out.Mode = "agent"
	}
	if out.Search == "" {
		out.Search = "disabled"
	}
	if out.ApprovalPolicy == "" {
		out.ApprovalPolicy = "ask"
	}
	if out.Mode != "agent" && out.Mode != "chat" {
		return protocol.RunOptions{}, fmt.Errorf("options.mode must be agent or chat")
	}
	if out.Search != "disabled" && out.Search != "enabled" {
		return protocol.RunOptions{}, fmt.Errorf("options.search must be disabled or enabled")
	}
	if out.ApprovalPolicy != "ask" && out.ApprovalPolicy != "auto" && out.ApprovalPolicy != "deny" {
		return protocol.RunOptions{}, fmt.Errorf("options.approval_policy is invalid")
	}
	if err := permissions.Validate(out.PermissionMode); err != nil {
		return protocol.RunOptions{}, fmt.Errorf("options.permission_mode: %w", err)
	}
	if out.ReviewScope != "" && out.ReviewScope != "per_run" {
		return protocol.RunOptions{}, fmt.Errorf("options.review_scope must be per_run")
	}
	if out.PermissionMode == permissions.Plan {
		out.PlanModeEnabled = true
	}
	if out.ChildSessionLimit < 0 {
		return protocol.RunOptions{}, fmt.Errorf("options.child_session_limit must not be negative")
	}
	if out.PlanModeEnabled {
		// A planning turn only reads; StartSession would act on the plan.
		out.ChildSessions = false
	}
	if out.Reasoning != "" && !slices.Contains(runReasoning, out.Reasoning) {
		return protocol.RunOptions{}, fmt.Errorf("options.reasoning is invalid")
	}
	if filepath.Clean(cwd) != cwd && cwd != "" {
		cwd = filepath.Clean(cwd)
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	if !filepath.IsAbs(cwd) {
		return protocol.RunOptions{}, fmt.Errorf("workspace root must be absolute")
	}
	if len(out.WorkspaceRoots) == 0 {
		out.WorkspaceRoots = []protocol.WorkspaceRoot{{Path: cwd, Access: "write"}}
	}
	for i := range out.WorkspaceRoots {
		r := &out.WorkspaceRoots[i]
		r.Path = filepath.Clean(strings.TrimSpace(r.Path))
		if !filepath.IsAbs(r.Path) || r.Path == "." {
			return protocol.RunOptions{}, fmt.Errorf("options.workspace_roots[%d].path must be absolute", i)
		}
		if r.Access != "read" && r.Access != "write" {
			return protocol.RunOptions{}, fmt.Errorf("options.workspace_roots[%d].access is invalid", i)
		}
		if info, err := os.Stat(r.Path); err != nil || !info.IsDir() {
			return protocol.RunOptions{}, fmt.Errorf("workspace root %q is unavailable", r.Path)
		}
	}
	refs, err := normalizeReferencedConversations(out.ReferencedConversations, sessionID)
	if err != nil {
		return protocol.RunOptions{}, err
	}
	if !readable {
		refs = nil
	}
	out.ReferencedConversations = refs
	if len(refs) > 0 || family {
		// The run gets ReadConversation: policies may name it and a client tool may not.
		available = append(append([]tools.Tool(nil), available...), readConversationToolDef())
	}
	if !out.AgentRoles {
		// A client that cannot show roles names none; the list is ignored.
		out.ReferencedRoles = nil
	}
	roles, err := normalizeReferencedRoles(out.ReferencedRoles)
	if err != nil {
		return protocol.RunOptions{}, err
	}
	if !out.ChildSessions || out.Mode != "agent" {
		// No StartSession in this run: naming a role authorizes nothing.
		roles = nil
	}
	out.ReferencedRoles = roles
	if out.ChildSessions {
		// The run may get StartSession: policies may name it and a client tool may not.
		available = append(append([]tools.Tool(nil), available...), startSessionToolDef())
	}
	clientTools, err := normalizeClientTools(out.ClientTools, available)
	if err != nil {
		return protocol.RunOptions{}, err
	}
	out.ClientTools = clientTools
	available = append(append([]tools.Tool(nil), available...), clientToolDefs(clientTools)...)
	if out.Tools != nil {
		if out.Tools.Policies == nil && (len(out.Tools.Enabled) > 0 || len(out.Tools.Disabled) > 0) {
			out.Tools.Policies = map[string]string{}
		}
		seen := map[string]bool{}
		check := func(name string) error {
			if name != strings.TrimSpace(name) {
				return fmt.Errorf("tool names must be exact")
			}
			if name == "" || seen[name] {
				return fmt.Errorf("options.tools contains duplicate or empty tool")
			}
			seen[name] = true
			if !alwaysKnownTools[name] && !slices.ContainsFunc(available, func(t tools.Tool) bool { return t.Def.Function.Name == name }) {
				return &unavailableToolError{name: name}
			}
			return nil
		}
		for name, policy := range out.Tools.Policies {
			if err := check(name); err != nil {
				return protocol.RunOptions{}, err
			}
			if policy != "ask" && policy != "allow" && policy != "deny" {
				return protocol.RunOptions{}, fmt.Errorf("options.tools policy for %q is invalid", name)
			}
		}
		for _, name := range out.Tools.Enabled {
			if err := check(name); err != nil {
				return protocol.RunOptions{}, err
			}
			out.Tools.Policies[name] = "allow"
		}
		for _, name := range out.Tools.Disabled {
			if err := check(name); err != nil {
				return protocol.RunOptions{}, err
			}
			out.Tools.Policies[name] = "deny"
		}
		out.Tools.Enabled, out.Tools.Disabled = nil, nil
	}
	return out, nil
}

func applyRunOptions(a *agent.Agent, options protocol.RunOptions) func() {
	return applyRunOptionsWith(a, options, nil)
}

// applyRunOptionsWith also offers run-scoped extra tools (client tools) alongside the agent's
// own, under the same policy filtering.
func applyRunOptionsWith(a *agent.Agent, options protocol.RunOptions, extra []tools.Tool) func() {
	oldTools := append([]tools.Tool(nil), a.RunTools...)
	oldToolsSet, oldEffort, oldSearch, oldPlan := a.RunToolsSet, a.Effort, a.NativeWebSearch, a.PlanMode()
	a.SetPlanMode(options.PlanModeEnabled)
	available := append(a.AvailableTools(), extra...)

	if options.PlanModeEnabled {
		available = append(available, exitPlanModeTool())
	}
	if options.Tools != nil {
		filtered := make([]tools.Tool, 0, len(available))
		for _, tool := range available {
			name := tool.Def.Function.Name
			policy := options.Tools.Policies[name]
			if policy == "deny" {
				continue
			}
			if policy == "allow" || policy == "ask" {
				run := tool.Run
				tool.Run = func(ctx context.Context, args json.RawMessage) (string, error) {
					if err := tools.Authorize(ctx, name, string(args)); err != nil {
						return "", err
					}
					authorized := tools.WithGate(ctx, func(req tools.GateRequest) (tools.GateDecision, string) {
						if req.Tool == name {
							return tools.GateAllowOnce, "per-call authorization"
						}
						if err := tools.Authorize(ctx, req.Tool, req.Command); err != nil {
							return tools.GateReject, err.Error()
						}
						return tools.GateAllowOnce, ""
					})
					return run(authorized, args)
				}
			}
			filtered = append(filtered, tool)
		}
		available = filtered
	}
	if options.Mode == "chat" {
		available = nil
	}
	oldReadOnly := a.ReadOnly()
	a.SetReadOnly(options.ReadOnlyRole)
	a.NativeWebSearch = options.Search == "enabled"
	// Where the model's API cannot search natively, the configured search
	// service serves the run's web search through the web_search tool, in chat
	// mode as well, unless a per-tool policy denies it. The tool asks the
	// permission gate itself, which applies the allow and ask policies.
	if search, ok := a.WebSearchFallbackTool(); ok && (options.Tools == nil || options.Tools.Policies[tools.WebSearchToolName] != "deny") &&
		!slices.ContainsFunc(available, func(t tools.Tool) bool { return t.Def.Function.Name == tools.WebSearchToolName }) {
		available = append(available, search)
	}
	if options.ReadOnlyRole {
		// A read-only role offers only the read-only tools, whatever the
		// options allow. Client tools never get here (executeRun drops
		// them by source); this filters the other extra tools by name.
		available = slices.DeleteFunc(available, func(t tools.Tool) bool { return !agent.ReadOnlyToolAllowed(t.Def.Function.Name) })
	}
	a.RunTools = available
	a.RunToolsSet = true
	if options.Reasoning != "" {
		a.Effort = options.Reasoning
	}
	return func() {
		a.RunTools = oldTools
		a.RunToolsSet = oldToolsSet
		a.Effort = oldEffort
		a.NativeWebSearch = oldSearch
		a.SetPlanMode(oldPlan)
		a.SetReadOnly(oldReadOnly)
	}
}

func exitPlanModeTool() tools.Tool {
	return tools.Tool{
		Def: ai.NewTool("ExitPlanMode", "Submit the complete markdown plan for user approval. This ends the planning turn; implementation requires a subsequent approved turn.", `{"type":"object","additionalProperties":false,"properties":{"plan":{"type":"string"}},"required":["plan"]}`),
		Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			if err := ctx.Err(); err != nil {
				return "", err
			}
			var args struct {
				Plan string `json:"plan"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return "", err
			}
			if strings.TrimSpace(args.Plan) == "" {
				return "", fmt.Errorf("plan is required")
			}
			if err := tools.Authorize(ctx, "ExitPlanMode", args.Plan); err != nil {
				return "", err
			}
			return "Plan submitted; this turn ends here. The user will reply with approval or feedback.\n\n" + args.Plan, nil
		},
	}
}

// runToolGate decides a gated call. rules is the remembered-rule decision for req:
// deny rules refuse in every mode, Ask forces a prompt in every mode, and an allow
// (a rule or the read-only allowance) counts after explicit per-tool policies.
const sandboxAllowReason = "confined by the run sandbox"

// readOnlyRoleReason refuses a tool outside the read-only list.
const readOnlyRoleReason = "this session's role is read-only; this tool is not available"

// sandboxedCommandTools run their command through the run's sandbox policy. In
// a sandboxed run the OS fence is the boundary for these, so the normal and
// auto_edit modes stop asking for each command. Deny and ask rules, per-tool
// policies, plan mode, auto_review and AI review still apply; in-process tools
// (file edits, MCP, computer use) are not confined and keep the mode's rules.
var sandboxedCommandTools = map[string]bool{
	"Bash":            true,
	"bash":            true,
	"ManagedProcess":  true,
	"TerminalSession": true,
}

func runToolGate(options protocol.RunOptions, req tools.GateRequest, rules permissions.Decision, ask func(tools.GateRequest) (tools.GateDecision, string)) (tools.GateDecision, string) {
	// A read-only role comes before everything that could allow a call:
	// permission modes, per-tool policies, remembered rules and the sandbox.
	if options.ReadOnlyRole && !agent.ReadOnlyToolAllowed(req.Tool) {
		return tools.GateReject, readOnlyRoleReason
	}
	if (options.PlanModeEnabled || options.PermissionMode == permissions.Plan) && req.Tool != "Read" && req.Tool != "Image" && req.Tool != "List" && req.Tool != "Glob" && req.Tool != "Grep" && req.Tool != "ExitPlanMode" && req.Tool != "read" && req.Tool != "lsp" && req.Tool != "question" && req.Tool != "AskUserQuestion" && req.Tool != "todowrite" && req.Tool != tools.WebSearchToolName && req.Tool != tools.ReadConversationToolName {
		return tools.GateReject, "plan mode blocks this tool until ExitPlanMode is approved"
	}
	if options.ApprovalPolicy == "deny" {
		return tools.GateReject, "approval policy denies this action"
	}
	if options.Tools != nil && options.Tools.Policies[req.Tool] == "deny" {
		return tools.GateReject, "per-tool policy denies this action"
	}
	switch rules.Effect {
	case permissions.Deny:
		return tools.GateReject, "denied by permission rule " + rules.Rule
	case permissions.Ask:
		return ask(req)
	}
	if options.Tools != nil {
		switch options.Tools.Policies[req.Tool] {
		case "allow":
			return tools.GateAllowOnce, "per-tool policy allows this action"
		case "ask":
			if options.PermissionMode != permissions.Always {
				return ask(req)
			}
		}
	}
	if permissions.IsInteractionTool(req.Tool) {
		return tools.GateAllowOnce, interactionAllowReason
	}
	switch options.PermissionMode {
	case permissions.FullAccess, permissions.Always:
		return tools.GateAllowOnce, "per-run permission mode"
	}
	if rules.Effect == permissions.Allow {
		if rules.Source == permissions.SourceReadOnly {
			return tools.GateAllowOnce, readOnlyAllowReason
		}
		return tools.GateAllowOnce, ruleAllowReason
	}
	if options.Sandbox != nil && sandboxedCommandTools[req.Tool] {
		switch options.PermissionMode {
		case "", permissions.Normal, permissions.AutoEdit:
			return tools.GateAllowOnce, sandboxAllowReason
		}
	}
	switch options.PermissionMode {
	case permissions.Normal, permissions.Plan, permissions.AutoReview:
		if req.Tool != "ExitPlanMode" {
			return ask(req)
		}
	case permissions.AutoEdit:
		if permissions.IsEdit(req.Tool) {
			return tools.GateAllowOnce, "auto-edit permission mode"
		}
		return ask(req)
	}
	if req.Tool == "ExitPlanMode" || options.ApprovalPolicy == "auto" {
		return tools.GateAllowOnce, "per-run approval policy"
	}
	return ask(req)
}
