package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/permissions"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

// startSessionTask prefixes every brief, so the model tells a child's run
// (whose first message is the brief) from the parent's.
const startSessionTask = "TASK: "

// startSessionModel plays the parent and the children of one test. The parent
// calls StartSession with calls, perRound at a time, then answers; a child
// answers at once. Either may wait on a gate first.
type startSessionModel struct {
	scriptedClient
	mu         sync.Mutex
	calls      []string
	perRound   int
	parentGate chan struct{}
	childGate  chan struct{}
	offered    map[string][]string
	results    []string
}

func newStartSessionModel(calls ...string) *startSessionModel {
	return &startSessionModel{calls: calls, perRound: 1, offered: map[string][]string{}}
}

func (m *startSessionModel) Clone() ai.Client { return m }

func (m *startSessionModel) Stream(ctx context.Context, request ai.Request, text, _ func(string), _ func(string, string, string)) (ai.Message, ai.Usage, error) {
	var names []string
	for _, tool := range request.Tools {
		names = append(names, tool.Function.Name)
	}
	first := ""
	var results []string
	for _, message := range request.Messages {
		if message.Role == "user" && first == "" {
			first = message.Content
		}
		if message.Role == "tool" && message.Name == StartSessionToolName {
			results = append(results, message.Content)
		}
	}
	wait := func(gate chan struct{}) error {
		if gate == nil {
			return nil
		}
		select {
		case <-gate:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	if strings.Contains(first, startSessionTask) {
		m.offered["child"] = names
		gate := m.childGate
		m.mu.Unlock()
		if err := wait(gate); err != nil {
			return ai.Message{}, ai.Usage{}, err
		}
		text("child done")
		return ai.Message{Role: "assistant", Content: "child done", StopReason: ai.StopReasonStop}, ai.Usage{}, nil
	}
	m.offered["parent"] = names
	m.results = results
	calls, perRound, gate := m.calls, m.perRound, m.parentGate
	m.mu.Unlock()
	if len(results) < len(calls) {
		end := min(len(results)+perRound, len(calls))
		var toolCalls []ai.ToolCall
		for i := len(results); i < end; i++ {
			call := ai.ToolCall{ID: fmt.Sprintf("start-%d", i), Type: "function"}
			call.Function.Name, call.Function.Arguments = StartSessionToolName, calls[i]
			toolCalls = append(toolCalls, call)
		}
		return ai.Message{Role: "assistant", ToolCalls: toolCalls, StopReason: ai.StopReasonToolUse}, ai.Usage{}, nil
	}
	if err := wait(gate); err != nil {
		return ai.Message{}, ai.Usage{}, err
	}
	text("parent done")
	return ai.Message{Role: "assistant", Content: "parent done", StopReason: ai.StopReasonStop}, ai.Usage{}, nil
}

func (m *startSessionModel) seenResults() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.results)
}

func (m *startSessionModel) offeredTo(who string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.offered[who])
}

func startArgs(title, initiation, reason string) string {
	out, _ := json.Marshal(map[string]string{"title": title, "brief": startSessionTask + title, "initiation": initiation, "reason": reason})
	return string(out)
}

func startRunWithOptions(t *testing.T, base, id, requestID string, options *protocol.RunOptions) protocol.RunAccepted {
	t.Helper()
	var out protocol.RunAccepted
	resp := postJSON(t, http.DefaultClient, base+"/v1/sessions/"+id+"/runs", protocol.PromptRequest{ConversationID: id, ClientRequestID: requestID, Prompt: "please work", Options: options}, &out)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run in %s = %d", id, resp.StatusCode)
	}
	return out
}

func terminalOf(t *testing.T, events []protocol.Event) string {
	t.Helper()
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i].Type {
		case protocol.EventRunCompleted, protocol.EventRunFailed, protocol.EventRunCancelled:
			return events[i].Type
		}
	}
	t.Fatalf("no terminal event in %d events", len(events))
	return ""
}

// waitForPermission polls the loaded runtime of id for a pending prompt.
func waitForPermission(t *testing.T, backend *Server, id string) protocol.PermissionRequest {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		backend.mu.Lock()
		rt := backend.sessions[id]
		backend.mu.Unlock()
		if rt != nil {
			rt.mu.Lock()
			for _, waiter := range rt.permissions {
				request := waiter.request
				rt.mu.Unlock()
				return request
			}
			rt.mu.Unlock()
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("no permission request in %s", id)
	return protocol.PermissionRequest{}
}

func answerPermission(t *testing.T, base, id, permissionID, decision, reason string) {
	t.Helper()
	resp := postJSON(t, http.DefaultClient, base+"/v1/sessions/"+id+"/permissions/"+permissionID, protocol.PermissionDecisionRequest{ConversationID: id, Decision: protocol.PermissionDecision{PermissionID: permissionID, Decision: decision, Reason: reason}}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("answer %s = %d", permissionID, resp.StatusCode)
	}
}

func childrenOf(t *testing.T, store *session.Store, id string) []session.Meta {
	t.Helper()
	children, err := store.ChildrenOf(id)
	if err != nil {
		t.Fatal(err)
	}
	return children
}

func decodeStartResult(t *testing.T, raw string) startSessionResult {
	t.Helper()
	var out startSessionResult
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("StartSession result %q: %v", raw, err)
	}
	return out
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStartSessionInstructedStartsChildWithoutAsking(t *testing.T) {
	model := newStartSessionModel(startArgs("Fix typos", "instructed", ""))
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)

	accepted := startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true})
	events := waitForRun(t, base, parent.ID, 0)
	if got := terminalOf(t, events); got != protocol.EventRunCompleted {
		t.Fatalf("parent run ended with %s", got)
	}
	for _, event := range events {
		if event.Type == protocol.EventPermissionRequest {
			t.Fatalf("an instructed child session asked: %s", event.Payload)
		}
	}
	if !slices.Contains(model.offeredTo("parent"), StartSessionToolName) {
		t.Fatalf("parent tools = %v", model.offeredTo("parent"))
	}
	results := model.seenResults()
	if len(results) != 1 {
		t.Fatalf("results = %v", results)
	}
	result := decodeStartResult(t, results[0])
	children := childrenOf(t, store, parent.ID)
	if len(children) != 1 || children[0].ID != result.SessionID {
		t.Fatalf("children = %+v, result %+v", children, result)
	}
	child := children[0]
	if result.Status != "started" || result.Title != "Fix typos" || result.ClientRequestID != "child-"+child.ID+"-task" || result.RunID == "" {
		t.Fatalf("result = %+v", result)
	}
	if child.Origin != session.OriginModel || child.Title != "Fix typos" || child.Delegation == nil {
		t.Fatalf("child meta = %+v", child)
	}
	delegation := *child.Delegation
	if delegation.Brief != startSessionTask+"Fix typos" || delegation.Initiation != "instructed" || delegation.ParentRunID != accepted.RunID ||
		delegation.ParentToolCall != "start-0" || delegation.ClientRequestID != result.ClientRequestID {
		t.Fatalf("delegation = %+v", delegation)
	}

	childEvents := waitForRun(t, base, child.ID, 0)
	if got := terminalOf(t, childEvents); got != protocol.EventRunCompleted {
		t.Fatalf("child run ended with %s", got)
	}
	var acceptedID string
	var user protocol.Message
	for _, event := range childEvents {
		switch event.Type {
		case protocol.EventRunAccepted:
			var payload map[string]string
			_ = json.Unmarshal(event.Payload, &payload)
			acceptedID = payload["client_request_id"]
		case protocol.EventUserMessage:
			_ = json.Unmarshal(event.Payload, &user)
		}
	}
	if acceptedID != result.ClientRequestID || user.Origin != ai.OriginDelegated {
		t.Fatalf("child run accepted as %q, user origin %q", acceptedID, user.Origin)
	}
	meta, messages, err := store.Load(child.ID)
	if err != nil || len(messages) == 0 || messages[0].Origin != ai.OriginDelegated || messages[0].Authored {
		t.Fatalf("child history = %+v, %v", messages, err)
	}
	// The run's end queued its report for the parent (capability child_reports).
	if meta.Delegation == nil || meta.Delegation.State != session.DelegationReported {
		t.Fatalf("delegation after the run = %+v", meta.Delegation)
	}
	view := getSession(t, base, child.ID)
	if view.Delegation == nil || view.Delegation.State != session.DelegationReported || view.Delegation.Initiation != "instructed" || view.ActiveRun != nil {
		t.Fatalf("child view delegation %+v active %+v", view.Delegation, view.ActiveRun)
	}
	// The second level may still suggest children.
	if !slices.Contains(model.offeredTo("child"), StartSessionToolName) {
		t.Fatalf("child tools = %v", model.offeredTo("child"))
	}
	_ = backend
}

func TestStartSessionSuggestedAsksAndStartsOnApproval(t *testing.T) {
	model := newStartSessionModel(startArgs("Survey tests", "suggested", "The survey is separable."))
	// Hold the child until the parent's own run is checked: the child's
	// report would otherwise start the parent's follow-up run at any time.
	model.childGate = make(chan struct{})
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)

	startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true})
	request := waitForPermission(t, backend, parent.ID)
	if request.Tool != StartSessionToolName || request.ToolCallID != "start-0" || request.Detail == nil {
		t.Fatalf("request = %+v", request)
	}
	if *request.Detail != (protocol.PermissionDetail{Kind: "start_session", Title: "Survey tests", Brief: startSessionTask + "Survey tests", Reason: "The survey is separable."}) {
		t.Fatalf("detail = %+v", *request.Detail)
	}
	var ids []string
	for _, option := range request.Options {
		ids = append(ids, option.ID+"/"+option.Kind)
	}
	if !slices.Equal(ids, []string{"allow_once/allow_once", "do_here/reject_once", "reject/reject_once"}) {
		t.Fatalf("options = %v", ids)
	}
	// The parent waits on the user: its view says so.
	view := getSession(t, base, parent.ID)
	if view.ActiveRun == nil || !view.ActiveRun.AwaitingUser || view.ActiveRun.ClientRequestID != "parent-run" {
		t.Fatalf("parent active run while asking = %+v", view.ActiveRun)
	}
	if len(childrenOf(t, store, parent.ID)) != 0 {
		t.Fatal("a child session exists before the answer")
	}
	answerPermission(t, base, parent.ID, request.PermissionID, "allow_once", "")
	if got := terminalOf(t, waitForRun(t, base, parent.ID, 0)); got != protocol.EventRunCompleted {
		t.Fatalf("parent ended with %s", got)
	}
	children := childrenOf(t, store, parent.ID)
	if len(children) != 1 || children[0].Delegation == nil || children[0].Delegation.Initiation != "suggested" || children[0].Delegation.Reason != "The survey is separable." {
		t.Fatalf("children = %+v", children)
	}
	if result := decodeStartResult(t, model.seenResults()[0]); result.SessionID != children[0].ID {
		t.Fatalf("result = %+v", result)
	}
	if view := getSession(t, base, parent.ID); view.ActiveRun != nil {
		t.Fatalf("finished parent still has active run %+v", view.ActiveRun)
	}
	// The approved child really runs once released.
	close(model.childGate)
	if got := terminalOf(t, waitForRun(t, base, children[0].ID, 0)); got != protocol.EventRunCompleted {
		t.Fatalf("child ended with %s", got)
	}
}

func TestStartSessionSuggestedDeclined(t *testing.T) {
	for _, tc := range []struct {
		name, reason, want string
	}{
		{"do here", startSessionDoHere, startSessionDoHereText},
		{"skip", "", startSessionDeclinedText},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := newStartSessionModel(startArgs("Refactor", "suggested", "It is large."))
			backend, store, base := childSessionFixture(t, model)
			parent := createTestSession(t, base)
			startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true})
			request := waitForPermission(t, backend, parent.ID)
			answerPermission(t, base, parent.ID, request.PermissionID, "reject", tc.reason)
			if got := terminalOf(t, waitForRun(t, base, parent.ID, 0)); got != protocol.EventRunCompleted {
				t.Fatalf("parent ended with %s", got)
			}
			if results := model.seenResults(); len(results) != 1 || results[0] != tc.want {
				t.Fatalf("results = %q", results)
			}
			if children := childrenOf(t, store, parent.ID); len(children) != 0 {
				t.Fatalf("children = %+v", children)
			}
		})
	}
}

func TestStartSessionSuggestedAsksInFullAccessAndChildIsCapped(t *testing.T) {
	model := newStartSessionModel(startArgs("Write docs", "suggested", "Docs are separate."))
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	options := &protocol.RunOptions{ChildSessions: true, PermissionMode: permissions.FullAccess, ApprovalPolicy: "auto"}
	startRunWithOptions(t, base, parent.ID, "parent-run", options)
	request := waitForPermission(t, backend, parent.ID)
	answerPermission(t, base, parent.ID, request.PermissionID, "allow_once", "")
	waitForRun(t, base, parent.ID, 0)
	children := childrenOf(t, store, parent.ID)
	if len(children) != 1 || children[0].LastRun == nil {
		t.Fatalf("children = %+v", children)
	}
	var childOptions protocol.RunOptions
	if err := json.Unmarshal(children[0].LastRun.Options, &childOptions); err != nil {
		t.Fatal(err)
	}
	if childOptions.PermissionMode != permissions.Normal || childOptions.ApprovalPolicy != "ask" || !childOptions.ChildSessions {
		t.Fatalf("child options = %+v", childOptions)
	}
}

func TestStartSessionChildOfFullAccessParentRunsInNormalMode(t *testing.T) {
	model := newStartSessionModel(startArgs("Edit files", "instructed", ""))
	_, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true, PermissionMode: permissions.FullAccess})
	waitForRun(t, base, parent.ID, 0)
	children := childrenOf(t, store, parent.ID)
	if len(children) != 1 {
		t.Fatalf("children = %+v", children)
	}
	var childOptions protocol.RunOptions
	if err := json.Unmarshal(children[0].LastRun.Options, &childOptions); err != nil {
		t.Fatal(err)
	}
	if childOptions.PermissionMode != permissions.Normal {
		t.Fatalf("child permission mode = %q", childOptions.PermissionMode)
	}
	if children[0].LastRun.Model != "fixture-model" || children[0].LastRun.Provider != "fixture" {
		t.Fatalf("child last run model = %+v", children[0].LastRun)
	}
}

func TestChildRunOptionsCapPermissions(t *testing.T) {
	parent := protocol.RunOptions{
		Mode: "agent", ApprovalPolicy: "auto", PermissionMode: permissions.AutoEdit, PlanModeEnabled: true,
		Sandbox:                 &protocol.RunSandbox{Mode: "workspace"},
		ClientTools:             []protocol.ClientTool{{Name: "Browser", Description: "b", Parameters: json.RawMessage(`{"type":"object"}`)}},
		ReferencedConversations: []protocol.ReferencedConversation{{ID: "c", SessionID: "s", Title: "t"}},
		Tools:                   &protocol.ToolSelection{Policies: map[string]string{"Browser": "allow", "Bash": "ask"}},
		ChildSessions:           true, ChildSessionLimit: 3,
	}
	for mode, want := range map[string]string{permissions.AutoEdit: permissions.Normal, permissions.FullAccess: permissions.Normal, permissions.Always: permissions.Normal, permissions.AutoReview: permissions.AutoReview, permissions.Normal: permissions.Normal, "": ""} {
		parent.PermissionMode = mode
		out := childRunOptions(parent)
		if out.PermissionMode != want {
			t.Fatalf("%q -> %q", mode, out.PermissionMode)
		}
		if out.ApprovalPolicy != "ask" || out.PlanModeEnabled || out.ClientTools != nil || out.ReferencedConversations != nil ||
			out.Sandbox == nil || out.Sandbox == parent.Sandbox || !out.ChildSessions || out.ChildSessionLimit != 3 {
			t.Fatalf("child options = %+v", out)
		}
		if _, kept := out.Tools.Policies["Browser"]; kept || out.Tools.Policies["Bash"] != "ask" {
			t.Fatalf("child policies = %v", out.Tools.Policies)
		}
	}
	if _, kept := parent.Tools.Policies["Browser"]; !kept {
		t.Fatal("the parent's policies were changed")
	}
}

func TestStartSessionInModelOpenedChildAsks(t *testing.T) {
	model := newStartSessionModel(startArgs("Nested", "instructed", ""))
	backend, store, base := childSessionFixture(t, model)
	root := createTestSession(t, base)
	child, err := store.CreateChildWith(root.ID, session.OriginModel, "", "fixture-model", "fixture", nil)
	if err != nil {
		t.Fatal(err)
	}
	startRunWithOptions(t, base, child, "child-run", &protocol.RunOptions{ChildSessions: true})
	request := waitForPermission(t, backend, child)
	if request.Detail == nil || request.Detail.Kind != "start_session" {
		t.Fatalf("request = %+v", request)
	}
	answerPermission(t, base, child, request.PermissionID, "reject", startSessionDoHere)
	waitForRun(t, base, child, 0)
	if results := model.seenResults(); len(results) != 1 || results[0] != startSessionDoHereText {
		t.Fatalf("results = %q", results)
	}
	if grandchildren := childrenOf(t, store, child); len(grandchildren) != 0 {
		t.Fatalf("grandchildren = %+v", grandchildren)
	}
}

// Three instructed calls in one round with a limit of two: two start, the
// third asks. Run with -count=20; the calls may execute in parallel.
func TestStartSessionLimitTurnsInstructedIntoSuggested(t *testing.T) {
	model := newStartSessionModel(startArgs("One", "instructed", ""), startArgs("Two", "instructed", ""), startArgs("Three", "instructed", ""))
	model.perRound = 3
	model.childGate = make(chan struct{})
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true, ChildSessionLimit: 2})
	request := waitForPermission(t, backend, parent.ID)
	if request.Tool != StartSessionToolName || request.Detail == nil {
		t.Fatalf("request = %+v", request)
	}
	if running := backend.runningChildSessions(parent.ID); running != 2 {
		t.Fatalf("running children while asking = %d", running)
	}
	answerPermission(t, base, parent.ID, request.PermissionID, "reject", "")
	close(model.childGate)
	waitForRun(t, base, parent.ID, 0)
	started, declined := 0, 0
	for _, result := range model.seenResults() {
		switch {
		case result == startSessionDeclinedText:
			declined++
		case strings.Contains(result, `"status":"started"`):
			started++
		}
	}
	if started != 2 || declined != 1 {
		t.Fatalf("results = %q", model.seenResults())
	}
	if children := childrenOf(t, store, parent.ID); len(children) != 2 {
		t.Fatalf("children = %d", len(children))
	}
}

func TestStartSessionOnlyWhereAllowed(t *testing.T) {
	backend, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	root := createTestSession(t, base)
	child := mustCreateChild(t, base, root.ID)
	grandchild := mustCreateChild(t, base, child.ID)
	subagent, err := store.SaveSubagentTranscript(root.ID, "task1", []ai.Message{{Role: "user", Content: "subtask"}}, "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	on := protocol.RunOptions{Mode: "agent", ChildSessions: true}
	mount := func(id string, options protocol.RunOptions) []string {
		var names []string
		for _, tool := range backend.withStartSessionTool(nil, &runtimeSession{id: id}, "run", protocol.PromptRequest{}, options) {
			if !tool.NoInherit {
				t.Fatalf("StartSession is inheritable by subagents")
			}
			names = append(names, tool.Def.Function.Name)
		}
		return names
	}
	if got := mount(root.ID, on); !slices.Equal(got, []string{StartSessionToolName}) {
		t.Fatalf("top level = %v", got)
	}
	if got := mount(child.ID, on); len(got) != 1 {
		t.Fatalf("child = %v", got)
	}
	plan := on
	plan.PlanModeEnabled = true
	chat := on
	chat.Mode = "chat"
	off := on
	off.ChildSessions = false
	for name, tc := range map[string]struct {
		id      string
		options protocol.RunOptions
	}{
		"grandchild": {grandchild.ID, on},
		"plan mode":  {root.ID, plan},
		"chat mode":  {root.ID, chat},
		"no option":  {root.ID, off},
		"subagent":   {subagent, on},
	} {
		if got := mount(tc.id, tc.options); len(got) != 0 {
			t.Fatalf("%s got %v", name, got)
		}
	}

	// Normalization: plan mode turns the option off; a negative limit is refused;
	// a policy may name the tool and a client tool may not.
	rt := &runtimeSession{id: root.ID, agent: agent.New(nil, "model", 100, "system")}
	normalized, err := backend.normalizeSessionRunOptions(rt, &protocol.RunOptions{ChildSessions: true, PermissionMode: permissions.Plan}, t.TempDir())
	if err != nil || normalized.ChildSessions {
		t.Fatalf("plan mode options = %+v, %v", normalized, err)
	}
	if _, err := backend.normalizeSessionRunOptions(rt, &protocol.RunOptions{ChildSessionLimit: -1}, t.TempDir()); err == nil {
		t.Fatal("a negative child_session_limit was accepted")
	}
	policy := &protocol.ToolSelection{Policies: map[string]string{StartSessionToolName: "deny"}}
	if _, err := backend.normalizeSessionRunOptions(rt, &protocol.RunOptions{Tools: policy}, t.TempDir()); err != nil {
		t.Fatalf("StartSession policy: %v", err)
	}
	clientTool := []protocol.ClientTool{{Name: StartSessionToolName, Description: "copy", Parameters: json.RawMessage(`{"type":"object"}`)}}
	if _, err := backend.normalizeSessionRunOptions(rt, &protocol.RunOptions{ChildSessions: true, ClientTools: clientTool}, t.TempDir()); err == nil {
		t.Fatal("a client StartSession was accepted")
	}
}

func TestStartSessionWithoutOptionIsNotOffered(t *testing.T) {
	model := newStartSessionModel()
	_, _, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	startRunWithOptions(t, base, parent.ID, "plain-run", nil)
	waitForRun(t, base, parent.ID, 0)
	if slices.Contains(model.offeredTo("parent"), StartSessionToolName) {
		t.Fatalf("tools without child_sessions = %v", model.offeredTo("parent"))
	}
}

func TestParseStartSessionArgs(t *testing.T) {
	long := strings.Repeat("x", maxStartSessionBriefChars+1)
	for name, raw := range map[string]string{
		"not an object":       `[]`,
		"missing title":       `{"brief":"b","initiation":"instructed"}`,
		"blank brief":         `{"title":"t","brief":"  ","initiation":"instructed"}`,
		"long brief":          `{"title":"t","brief":"` + long + `","initiation":"instructed"}`,
		"bad initiation":      `{"title":"t","brief":"b","initiation":"maybe"}`,
		"suggested no reason": `{"title":"t","brief":"b","initiation":"suggested"}`,
		"number title":        `{"title":1,"brief":"b","initiation":"instructed"}`,
	} {
		if _, err := parseStartSessionArgs(json.RawMessage(raw)); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	args, err := parseStartSessionArgs(json.RawMessage(`{"title":" Two\nlines ","brief":"do it","initiation":"suggested","reason":"why"}`))
	if err != nil || args.Title != "Two lines" || args.Reason != "why" {
		t.Fatalf("args = %+v, %v", args, err)
	}
}

// Stopping the parent run leaves the child's run running; while it runs, the
// list and the view carry active_run, and the changes feed reports its end.
func TestStartSessionChildOutlivesStoppedParent(t *testing.T) {
	model := newStartSessionModel(startArgs("Long task", "instructed", ""))
	model.parentGate = make(chan struct{})
	model.childGate = make(chan struct{})
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	accepted := startRunWithOptions(t, base, parent.ID, "parent-run", &protocol.RunOptions{ChildSessions: true})
	waitUntil(t, "the StartSession result", func() bool { return len(model.seenResults()) == 1 })
	result := decodeStartResult(t, model.seenResults()[0])

	if code := doJSON(t, http.MethodPost, base+"/v1/sessions/"+parent.ID+"/runs/"+accepted.RunID+"/cancel", nil, nil); code != http.StatusOK {
		t.Fatalf("cancel parent = %d", code)
	}
	if got := terminalOf(t, waitForRun(t, base, parent.ID, 0)); got != protocol.EventRunCancelled {
		t.Fatalf("parent ended with %s", got)
	}
	active := backend.loadedActiveRun(result.SessionID)
	if active == nil || active.ClientRequestID != result.ClientRequestID || active.RunID != result.RunID {
		t.Fatalf("child active run after the parent stopped = %+v", active)
	}

	// The task was saved when the run began, so the child is listed.
	var page protocol.SessionPage
	getJSON(t, base+"/v1/sessions", &page)
	idx := slices.IndexFunc(page.Sessions, func(s protocol.SessionSummary) bool { return s.ID == result.SessionID })
	if idx < 0 || page.Sessions[idx].ActiveRun == nil || page.Sessions[idx].ActiveRun.ClientRequestID != result.ClientRequestID || page.Sessions[idx].ActiveRun.AwaitingUser {
		t.Fatalf("listed child = %+v", page.Sessions)
	}
	if view := getSession(t, base, result.SessionID); view.ActiveRun == nil || view.Delegation == nil || view.Delegation.State != session.DelegationRunning {
		t.Fatalf("child view active %+v delegation %+v", view.ActiveRun, view.Delegation)
	}
	var info protocol.SessionSnapshotInfo
	if code := doJSON(t, http.MethodPost, base+"/v1/sessions/snapshots", nil, &info); code != http.StatusOK {
		t.Fatal(code)
	}

	close(model.childGate)
	if got := terminalOf(t, waitForRun(t, base, result.SessionID, 0)); got != protocol.EventRunCompleted {
		t.Fatalf("child ended with %s", got)
	}
	waitUntil(t, "the child's run to end", func() bool { return backend.loadedActiveRun(result.SessionID) == nil })
	changes := changesSince(t, base, info.Epoch, info.Revision, "")
	var last *protocol.SessionSummary
	for _, change := range changes.Changes {
		if change.ID == result.SessionID && change.Session != nil {
			last = change.Session
		}
	}
	if last == nil || last.ActiveRun != nil || last.Delegation == nil || last.Delegation.State != session.DelegationReported {
		t.Fatalf("changes feed for the child = %+v (all: %+v)", last, changes.Changes)
	}
	if meta, _ := store.Meta(result.SessionID); meta.Delegation.State != session.DelegationReported {
		t.Fatalf("delegation = %+v", meta.Delegation)
	}
	close(model.parentGate)
}

func TestLastRunRecordsOnlyUserRuns(t *testing.T) {
	backend, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	parent := createTestSession(t, base)
	other := createTestSession(t, base)
	clientTool := []protocol.ClientTool{{Name: "Browser", Description: "b", Parameters: json.RawMessage(`{"type":"object"}`)}}
	options := &protocol.RunOptions{
		Mode: "agent", PermissionMode: permissions.AutoEdit, ChildSessions: true, ChildSessionLimit: 4, ClientTools: clientTool,
		ReferencedConversations: []protocol.ReferencedConversation{{ID: "o", SessionID: other.ID, Title: "other"}},
		Tools:                   &protocol.ToolSelection{Policies: map[string]string{"Browser": "allow"}},
	}
	startRunWithOptions(t, base, parent.ID, "user-run", options)
	waitForRun(t, base, parent.ID, 0)
	meta, err := store.Meta(parent.ID)
	if err != nil || meta.LastRun == nil {
		t.Fatalf("last run = %+v, %v", meta.LastRun, err)
	}
	var stored protocol.RunOptions
	if err := json.Unmarshal(meta.LastRun.Options, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.PermissionMode != permissions.AutoEdit || !stored.ChildSessions || stored.ChildSessionLimit != 4 || stored.ClientTools != nil || stored.ReferencedConversations != nil {
		t.Fatalf("stored options = %+v", stored)
	}
	if stored.Tools != nil && stored.Tools.Policies["Browser"] != "" {
		t.Fatalf("stored policies = %+v", stored.Tools.Policies)
	}
	if meta.LastRun.Model != "fixture-model" || meta.LastRun.Provider != "fixture" {
		t.Fatalf("last run model = %+v", meta.LastRun)
	}

	// Runs the backend starts on its own leave it.
	rt, err := backend.loadRuntimeByID(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.releaseRuntime(rt)
	other2 := &protocol.RunOptions{Mode: "agent", PermissionMode: permissions.Normal}
	for name, ctx := range map[string]context.Context{
		"delegated":  withDelegatedRun(context.Background()),
		"wake":       context.WithValue(context.Background(), wakeRunKey{}, true),
		"goal round": withGoalRound(context.Background()),
		"unattended": withUnattendedRun(context.Background()),
	} {
		rt.mu.Lock()
		backend.recordLastRunLocked(ctx, rt, protocol.PromptRequest{Options: other2})
		rt.mu.Unlock()
		after, _ := store.Meta(parent.ID)
		if string(after.LastRun.Options) != string(meta.LastRun.Options) {
			t.Fatalf("a %s run changed the last run: %s", name, after.LastRun.Options)
		}
	}
}

func TestHealthAdvertisesModelChildSessions(t *testing.T) {
	caps := healthJSON(t, &Server{token: healthTestToken, image: &ImageModule{}})["capabilities"].(map[string]any)
	if got := jsonInt(t, caps["model_child_sessions"], "model_child_sessions"); got != 1 {
		t.Fatalf("model_child_sessions = %d", got)
	}
}
