package backend

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/permissions"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// driveStartSessionRun waits for the run of id to end, answering every
// permission prompt with answer and returning the prompts it saw.
func driveStartSessionRun(t *testing.T, backend *Server, base, id string, answer func(protocol.PermissionRequest) (string, string)) []protocol.PermissionRequest {
	t.Helper()
	var seen []protocol.PermissionRequest
	answered := map[string]bool{}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		backend.mu.Lock()
		rt := backend.sessions[id]
		backend.mu.Unlock()
		var pending []protocol.PermissionRequest
		if rt != nil {
			rt.mu.Lock()
			for _, waiter := range rt.permissions {
				pending = append(pending, waiter.request)
			}
			rt.mu.Unlock()
		}
		for _, request := range pending {
			if answered[request.PermissionID] {
				continue
			}
			answered[request.PermissionID] = true
			seen = append(seen, request)
			decision, reason := answer(request)
			answerPermission(t, base, id, request.PermissionID, decision, reason)
		}
		if len(pending) == 0 && backend.loadedActiveRun(id) == nil {
			waitForRun(t, base, id, 0)
			return seen
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("run in %s did not end", id)
	return nil
}

func rejectAll(protocol.PermissionRequest) (string, string) { return "reject", "" }

func addSessionRule(t *testing.T, base, sessionID, rule, effect string) {
	t.Helper()
	resp := postJSON(t, http.DefaultClient, base+"/v1/permissions/rules", protocol.PermissionRuleCreate{Rule: rule, Effect: effect, Scope: string(permissions.ScopeSession), SessionID: sessionID}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("add rule %s %s = %d", effect, rule, resp.StatusCode)
	}
}

// A run whose approval policy is "deny" may not act on anything that needs
// approval, so even an instructed StartSession opens no child.
func TestStartSessionPolicyApprovalDenyParentOpensNoChild(t *testing.T) {
	model := newStartSessionModel(startArgs("Edit files", "instructed", ""))
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true, ApprovalPolicy: "deny"})
	prompts := driveStartSessionRun(t, backend, base, parent.ID, rejectAll)
	children := childrenOf(t, store, parent.ID)
	if len(children) == 0 {
		return
	}
	var childOptions protocol.RunOptions
	_ = json.Unmarshal(children[0].LastRun.Options, &childOptions)
	t.Fatalf("approval_policy=deny parent opened child %s (prompts %d) with approval_policy %q; results %q",
		children[0].ID, len(prompts), childOptions.ApprovalPolicy, model.seenResults())
}

// The child's options must not let it do what the parent run could not.
func TestStartSessionPolicyChildOptionsNotWiderThanDenyParent(t *testing.T) {
	parent := protocol.RunOptions{Mode: "agent", ApprovalPolicy: "deny", PermissionMode: permissions.Normal,
		Sandbox: &protocol.RunSandbox{Mode: "workspace"}, ChildSessions: true}
	child := childRunOptions(parent)
	neverAsk := func(tools.GateRequest) (tools.GateDecision, string) { return tools.GateReject, "would ask" }
	for _, tc := range []struct {
		name  string
		req   tools.GateRequest
		rules permissions.Decision
	}{
		{"sandboxed Bash", tools.GateRequest{Tool: "Bash", Command: "rm -rf build"}, permissions.Decision{}},
		{"Edit under an allow rule", tools.GateRequest{Tool: "Edit", Command: "main.go"}, permissions.Decision{Effect: permissions.Allow, Source: permissions.SourceRule, Rule: "Edit"}},
	} {
		parentDecision, _ := runToolGate(parent, tc.req, tc.rules, neverAsk)
		childDecision, childReason := runToolGate(child, tc.req, tc.rules, neverAsk)
		if parentDecision == tools.GateReject && childDecision != tools.GateReject {
			t.Errorf("%s: parent rejects, child decides %v (%s)", tc.name, childDecision, childReason)
		}
	}
}

// A remembered deny rule refuses a tool in every mode (runToolGate). StartSession
// does not go through the gate, so it checks deny rules itself for both
// initiations.
func TestStartSessionPolicyDenyRuleBlocksInstructed(t *testing.T) {
	model := newStartSessionModel(startArgs("Fix typos", "instructed", ""))
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	addSessionRule(t, base, parent.ID, StartSessionToolName, "deny")
	startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true})
	driveStartSessionRun(t, backend, base, parent.ID, rejectAll)
	if children := childrenOf(t, store, parent.ID); len(children) != 0 {
		t.Fatalf("deny rule %q ignored: child %s opened; results %q", StartSessionToolName, children[0].ID, model.seenResults())
	}
}

func TestStartSessionPolicyUnreadableRules(t *testing.T) {
	for _, initiation := range []string{startSessionInstructed, startSessionSuggested} {
		t.Run(initiation, func(t *testing.T) {
			model := newStartSessionModel(startArgs("Review", initiation, "Independent review."))
			backend, store, base := childSessionFixture(t, model)
			parent := createTestSession(t, base)
			addSessionRule(t, base, parent.ID, "Edit", "deny")
			invalidateRules := func() {
				t.Helper()
				if err := os.WriteFile(backend.sessionRulesPath(parent.ID), []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if initiation == startSessionInstructed {
				invalidateRules()
			}
			startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true})
			prompts := driveStartSessionRun(t, backend, base, parent.ID, func(request protocol.PermissionRequest) (string, string) {
				if initiation != startSessionSuggested || request.Detail == nil || request.Detail.Kind != "start_session" {
					t.Fatalf("unexpected permission request: %+v", request)
				}
				invalidateRules()
				return "allow_once", ""
			})
			if initiation == startSessionSuggested && len(prompts) != 1 {
				t.Fatalf("suggestion produced %d prompts", len(prompts))
			}
			if children := childrenOf(t, store, parent.ID); len(children) != 0 {
				t.Fatalf("opened %d children with unreadable permission rules", len(children))
			}
			if results := model.seenResults(); len(results) != 1 || !strings.Contains(results[0], "could not check permission rules") {
				t.Fatalf("tool results = %q", results)
			}
		})
	}
}

func TestStartSessionPendingApprovalChecksProjectDeny(t *testing.T) {
	model := newStartSessionModel(startArgs("Survey", "suggested", "Separable."))
	backend, store, base := childSessionFixture(t, model)
	backend.permissionDir = t.TempDir()
	parent := createTestSession(t, base)
	workspace := t.TempDir()
	options := protocol.RunOptions{ChildSessions: true, WorkspaceRoots: []protocol.WorkspaceRoot{{Path: workspace, Access: "write"}}}
	run := startRunWithOptions(t, base, parent.ID, "pending-card", &options)
	prompt := waitForPermission(t, backend, parent.ID)
	rule := protocol.PermissionRuleCreate{Rule: StartSessionToolName, Effect: "deny", Scope: "project", Workspace: workspace}
	if code := doJSON(t, http.MethodPost, base+"/v1/permissions/rules", rule, nil); code != http.StatusCreated {
		t.Fatalf("create workspace deny: %d", code)
	}
	url := base + "/v1/sessions/" + parent.ID + "/permissions/" + prompt.PermissionID
	answer := protocol.PermissionDecisionRequest{ConversationID: parent.ID, RunID: run.RunID,
		Decision: protocol.PermissionDecision{PermissionID: prompt.PermissionID, Decision: "allow_once"}}
	if code := doJSON(t, http.MethodPost, url, answer, nil); code != http.StatusForbidden {
		t.Fatalf("allow after workspace deny: %d", code)
	}
	waitForRunTerminal(t, base, parent.ID, run.RunID)
	if children := childrenOf(t, store, parent.ID); len(children) != 0 {
		t.Fatalf("denied approval opened a child: %+v", children)
	}
}

func TestStartSessionPolicyDenyRuleBlocksSuggested(t *testing.T) {
	model := newStartSessionModel(startArgs("Survey", "suggested", "Separable."))
	backend, _, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	addSessionRule(t, base, parent.ID, StartSessionToolName, "deny")
	startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true})
	if prompts := driveStartSessionRun(t, backend, base, parent.ID, rejectAll); len(prompts) != 0 {
		t.Fatalf("deny rule %q ignored: the user was asked %d time(s): %+v", StartSessionToolName, len(prompts), prompts[0].Detail)
	}
}

// The parent run denies ReadConversation. The child (which can read its family)
// keeps the policy even though the parent had referenced conversations.
func TestStartSessionPolicyChildKeepsReadConversationDeny(t *testing.T) {
	model := newStartSessionModel(startArgs("Look around", "instructed", ""))
	model.childGate = make(chan struct{})
	backend, store, base := childSessionFixture(t, model)
	other := createTestSession(t, base)
	parent := createTestSession(t, base)
	startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{
		ChildSessions:           true,
		ReferencedConversations: []protocol.ReferencedConversation{{ID: "o", SessionID: other.ID, Title: "other"}},
		Tools:                   &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "deny"}},
	})
	driveStartSessionRun(t, backend, base, parent.ID, rejectAll)
	if slices.Contains(model.offeredTo("parent"), tools.ReadConversationToolName) {
		t.Fatalf("parent was offered ReadConversation despite deny: %v", model.offeredTo("parent"))
	}
	children := childrenOf(t, store, parent.ID)
	if len(children) != 1 {
		t.Fatalf("children = %d, results %q", len(children), model.seenResults())
	}
	waitUntil(t, "child run reaches the model", func() bool { return len(model.offeredTo("child")) > 0 })
	offered := model.offeredTo("child")
	close(model.childGate)
	waitForRun(t, base, children[0].ID, 0)
	if slices.Contains(offered, tools.ReadConversationToolName) {
		var childOptions protocol.RunOptions
		_ = json.Unmarshal(children[0].LastRun.Options, &childOptions)
		t.Fatalf("child of a ReadConversation=deny run is offered ReadConversation; child policies %v", childOptions.Tools)
	}
}

// In auto_review the AI review leaves StartSession alone: no action review (which
// could add a second prompt) and no output review (which could withhold the
// child's session id from the model).
func TestStartSessionPolicyAutoReviewKeepsChildResult(t *testing.T) {
	model := newStartSessionModel(startArgs("Task", "suggested", "Reason."))
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true, PermissionMode: permissions.AutoReview, ReviewScope: "per_run"})
	prompts := driveStartSessionRun(t, backend, base, parent.ID, func(protocol.PermissionRequest) (string, string) { return "allow_once", "" })
	children := childrenOf(t, store, parent.ID)
	results := model.seenResults()
	if len(children) != 1 || len(results) != 1 {
		t.Fatalf("children %d, results %q", len(children), results)
	}
	if len(prompts) != 1 {
		t.Errorf("user asked %d times for one suggestion (first: %q)", len(prompts), prompts[0].Description)
	}
	var result startSessionResult
	if err := json.Unmarshal([]byte(results[0]), &result); err != nil || result.SessionID != children[0].ID {
		t.Errorf("child %s was opened but the model got %q", children[0].ID, results[0])
	}
}

// The priority table of run policies, modes and initiations.
func TestStartSessionPolicyMatrix(t *testing.T) {
	type outcome struct {
		offered  bool
		prompts  int
		children int
	}
	for _, tc := range []struct {
		name       string
		initiation string
		options    protocol.RunOptions
		answer     string
		want       outcome
	}{
		{"run deny policy, instructed", "instructed", protocol.RunOptions{ChildSessions: true, Tools: &protocol.ToolSelection{Policies: map[string]string{StartSessionToolName: "deny"}}}, "allow_once", outcome{false, 0, 0}},
		{"run allow policy, suggested still asks", "suggested", protocol.RunOptions{ChildSessions: true, Tools: &protocol.ToolSelection{Policies: map[string]string{StartSessionToolName: "allow"}}}, "allow_once", outcome{true, 1, 1}},
		{"run allow policy, instructed", "instructed", protocol.RunOptions{ChildSessions: true, Tools: &protocol.ToolSelection{Policies: map[string]string{StartSessionToolName: "allow"}}}, "allow_once", outcome{true, 0, 1}},
		{"run ask policy, instructed asks once", "instructed", protocol.RunOptions{ChildSessions: true, Tools: &protocol.ToolSelection{Policies: map[string]string{StartSessionToolName: "ask"}}}, "allow_once", outcome{true, 1, 1}},
		{"run ask policy, suggested asks twice", "suggested", protocol.RunOptions{ChildSessions: true, Tools: &protocol.ToolSelection{Policies: map[string]string{StartSessionToolName: "ask"}}}, "allow_once", outcome{true, 2, 1}},
		{"always mode, suggested asks", "suggested", protocol.RunOptions{ChildSessions: true, PermissionMode: permissions.Always}, "allow_once", outcome{true, 1, 1}},
		{"approval deny, suggested fails without asking", "suggested", protocol.RunOptions{ChildSessions: true, ApprovalPolicy: "deny"}, "allow_once", outcome{true, 0, 0}},
		{"approval auto, suggested asks", "suggested", protocol.RunOptions{ChildSessions: true, ApprovalPolicy: "auto"}, "allow_once", outcome{true, 1, 1}},
		{"chat mode", "instructed", protocol.RunOptions{ChildSessions: true, Mode: "chat"}, "allow_once", outcome{false, 0, 0}},
		{"plan mode", "instructed", protocol.RunOptions{ChildSessions: true, PermissionMode: permissions.Plan}, "allow_once", outcome{false, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := newStartSessionModel(startArgs("Task", tc.initiation, "Reason."))
			backend, store, base := childSessionFixture(t, model)
			parent := createTestSession(t, base)
			options := tc.options
			startRunWithOptions(t, base, parent.ID, "parent-run", &options)
			prompts := driveStartSessionRun(t, backend, base, parent.ID, func(protocol.PermissionRequest) (string, string) { return tc.answer, "" })
			got := outcome{slices.Contains(model.offeredTo("parent"), StartSessionToolName), len(prompts), len(childrenOf(t, store, parent.ID))}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v; results %q", got, tc.want, model.seenResults())
			}
		})
	}
}

// Bidi controls in the title and reason would reorder the permission card and
// the sidebar; they are dropped, and a title of only such characters is empty.
func TestParseStartSessionArgsDropsBidiControls(t *testing.T) {
	args, err := parseStartSessionArgs(json.RawMessage(`{"title":"Fix \u202Egnp.exe\u202C \u2066x\u2069","brief":"b","initiation":"suggested","reason":"r\u202Ae\u202Bason\u202D"}`))
	if err != nil || args.Title != "Fix gnp.exe x" || args.Reason != "reason" {
		t.Fatalf("args = %+q, %v", args, err)
	}
	if _, err := parseStartSessionArgs(json.RawMessage(`{"title":"\u202E\u2067","brief":"b","initiation":"instructed"}`)); err == nil {
		t.Fatal("a title of only bidi controls was accepted")
	}
	// Joiners that emoji need are kept.
	args, err = parseStartSessionArgs(json.RawMessage(`{"title":"a\u200Db","brief":"b","initiation":"instructed"}`))
	if err != nil || args.Title != "a\u200Db" {
		t.Fatalf("args = %+q, %v", args, err)
	}
}
