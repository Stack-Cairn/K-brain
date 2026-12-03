package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/permissions"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/resources"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// dispatchStep is what the model does when the last user message of a
// session (a child's when child is set) contains marker: one round of
// StartSession calls per model request, the calls of a round in parallel.
type dispatchStep struct {
	child  bool
	marker string
	rounds [][]string
}

type dispatchRequest struct {
	first, model, system string
	tools                []string
	startDescription     string
	startSchema          string
}

// dispatchModel plays every session of a test. Each step fires once.
type dispatchModel struct {
	scriptedClient
	mu        sync.Mutex
	steps     []dispatchStep
	fired     map[int]bool
	progress  map[string][2]int
	nextID    int
	childGate chan struct{}
	requests  []dispatchRequest
	seen      map[string]bool
	results   []string
}

func newDispatchModel(steps ...dispatchStep) *dispatchModel {
	return &dispatchModel{steps: steps, fired: map[int]bool{}, progress: map[string][2]int{}, seen: map[string]bool{}}
}

func (m *dispatchModel) Clone() ai.Client { return m }

func (m *dispatchModel) Stream(ctx context.Context, request ai.Request, text, _ func(string), _ func(string, string, string)) (ai.Message, ai.Usage, error) {
	req := dispatchRequest{model: request.Model}
	for _, tool := range request.Tools {
		req.tools = append(req.tools, tool.Function.Name)
		if tool.Function.Name == StartSessionToolName {
			req.startDescription, req.startSchema = tool.Function.Description, string(tool.Function.Parameters)
		}
	}
	for _, message := range request.Messages {
		if message.Role == "system" && req.system == "" {
			req.system = message.Content
		}
		if message.Role == "user" && req.first == "" {
			req.first = message.Content
		}
	}
	child := strings.Contains(req.first, startSessionTask)
	last := request.Messages[len(request.Messages)-1]
	m.mu.Lock()
	m.requests = append(m.requests, req)
	for _, message := range request.Messages {
		key := message.ToolCallID + "\x00" + message.Content
		if message.Role == "tool" && message.Name == StartSessionToolName && !m.seen[key] {
			m.seen[key] = true
			m.results = append(m.results, message.Content)
		}
	}
	var round []string
	if last.Role == "tool" {
		if p, ok := m.progress[req.first]; ok && p[1]+1 < len(m.steps[p[0]].rounds) {
			p[1]++
			m.progress[req.first] = p
			round = m.steps[p[0]].rounds[p[1]]
		}
	} else {
		for i, step := range m.steps {
			if !m.fired[i] && step.child == child && strings.Contains(last.Content, step.marker) {
				m.fired[i] = true
				m.progress[req.first] = [2]int{i, 0}
				round = step.rounds[0]
				break
			}
		}
	}
	var calls []ai.ToolCall
	for _, args := range round {
		m.nextID++
		call := ai.ToolCall{ID: fmt.Sprintf("dispatch-%d", m.nextID), Type: "function"}
		call.Function.Name, call.Function.Arguments = StartSessionToolName, args
		calls = append(calls, call)
	}
	gate := m.childGate
	m.mu.Unlock()
	if len(calls) > 0 {
		return ai.Message{Role: "assistant", ToolCalls: calls, StopReason: ai.StopReasonToolUse}, ai.Usage{}, nil
	}
	if child && gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return ai.Message{}, ai.Usage{}, ctx.Err()
		}
	}
	text("done")
	return ai.Message{Role: "assistant", Content: "done", StopReason: ai.StopReasonStop}, ai.Usage{}, nil
}

// requestsOf are the requests whose first user message contains marker.
func (m *dispatchModel) requestsOf(marker string) []dispatchRequest {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []dispatchRequest
	for _, req := range m.requests {
		if strings.Contains(req.first, marker) {
			out = append(out, req)
		}
	}
	return out
}

func (m *dispatchModel) startResults() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.results)
}

type dispatchFixture struct {
	backend *Server
	store   *session.Store
	roles   *resources.RoleStore
	base    string
	model   *dispatchModel
}

func newDispatchFixture(t *testing.T, model *dispatchModel) *dispatchFixture {
	t.Helper()
	store := openReferenceTestStore(t)
	roles, err := resources.OpenRoles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = roles.Close() })
	f := &dispatchFixture{store: store, roles: roles, model: model}
	f.backend, f.base = newDispatchBackend(t, store, roles, model)
	return f
}

// newDispatchBackend serves store and roles; the model "broken-model" cannot
// be loaded, so a run on it is refused.
func newDispatchBackend(t *testing.T, store *session.Store, roles *resources.RoleStore, model *dispatchModel) (*Server, string) {
	t.Helper()
	markers := t.TempDir()
	backend, err := New(Options{Store: store, EventDir: t.TempDir(), MemoryRoot: t.TempDir(), Roles: roles, Factory: func(_ context.Context, _ string, m protocol.ModelRef) (*agent.Agent, error) {
		if m.Model == "broken-model" {
			return nil, errors.New("model unavailable")
		}
		ag := agent.New(model, m.Model, 1024, "system", agent.WithSystemPromptResolver(func() (string, error) { return "system", nil }))
		ag.ModelName, ag.Provider = m.Model, m.Provider
		ag.Tools = roleTools(markers)
		return ag, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(backend)
	t.Cleanup(func() { backend.Close(); server.Close() })
	return backend, server.URL
}

func (f *dispatchFixture) addRole(t *testing.T, role resources.Role) {
	t.Helper()
	if _, err := f.roles.Create(role, nil); err != nil {
		t.Fatal(err)
	}
}

// addRoles adds enabled roles alpha, beta and gamma; alpha has its own model.
func (f *dispatchFixture) addRoles(t *testing.T) {
	t.Helper()
	f.addRole(t, resources.Role{ID: "alpha", Name: "Alpha Lead", Description: "Plans the work", Prompt: "ALPHA PROMPT", Enabled: true,
		Avatar: &resources.RoleAvatar{Glyph: "A", Color: "blue"}, Model: &resources.RoleModel{Provider: "role-provider", Model: "alpha-model"}})
	f.addRole(t, resources.Role{ID: "beta", Name: "Beta Builder", Description: "Builds the backend", Prompt: "BETA PROMPT", Enabled: true})
	f.addRole(t, resources.Role{ID: "gamma", Name: "Gamma Checker", Description: "Checks", Prompt: "GAMMA PROMPT", Enabled: true})
}

func referenced(ids ...string) []protocol.ReferencedRole {
	var out []protocol.ReferencedRole
	for _, id := range ids {
		out = append(out, protocol.ReferencedRole{ID: id})
	}
	return out
}

func dispatchOptions(ids ...string) *protocol.RunOptions {
	return &protocol.RunOptions{ChildSessions: true, AgentRoles: true, ReferencedRoles: referenced(ids...)}
}

func roleArgs(title, initiation, role string) string {
	args := map[string]string{"title": title, "brief": startSessionTask + title, "initiation": initiation}
	if initiation == startSessionSuggested {
		args["reason"] = "It fits the role."
	}
	if role != "" {
		args["role"] = role
	}
	out, _ := json.Marshal(args)
	return string(out)
}

func (f *dispatchFixture) post(t *testing.T, id, requestID, prompt string, options *protocol.RunOptions) (int, protocol.RunAccepted, string) {
	t.Helper()
	var accepted protocol.RunAccepted
	resp := postJSON(t, http.DefaultClient, f.base+"/v1/sessions/"+id+"/runs", protocol.PromptRequest{ConversationID: id, ClientRequestID: requestID, Prompt: prompt, Options: options}, nil)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusAccepted {
		_ = json.Unmarshal(raw, &accepted)
	}
	return resp.StatusCode, accepted, string(raw)
}

func (f *dispatchFixture) start(t *testing.T, id, requestID, prompt string, options *protocol.RunOptions) protocol.RunAccepted {
	t.Helper()
	status, accepted, raw := f.post(t, id, requestID, prompt, options)
	if status != http.StatusAccepted {
		t.Fatalf("run %s = %d %s", requestID, status, raw)
	}
	return accepted
}

func (f *dispatchFixture) namedRoles(t *testing.T, id string) []string {
	t.Helper()
	meta, err := f.store.Meta(id)
	if err != nil {
		t.Fatal(err)
	}
	return meta.NamedRoles
}

// waitChildren waits for n children of parentID and fails at once when the
// parent asks the user anything.
func (f *dispatchFixture) waitChildren(t *testing.T, parentID string, n int) []session.Meta {
	t.Helper()
	var children []session.Meta
	waitUntil(t, fmt.Sprintf("%d children", n), func() bool {
		if request, asked := pendingPermission(f.backend, parentID); asked {
			t.Fatalf("the user was asked: %+v %+v", request, request.Detail)
		}
		children = childrenOf(t, f.store, parentID)
		return len(children) >= n
	})
	return children
}

func childWithRole(children []session.Meta, roleID string) (session.Meta, bool) {
	for _, child := range children {
		if child.Role != nil && child.Role.ID == roleID {
			return child, true
		}
	}
	return session.Meta{}, false
}

// directStart calls StartSession of a run in id as the model would, outside
// a run: a call that has to ask fails (no active run to ask in).
func (f *dispatchFixture) directStart(t *testing.T, ctx context.Context, id, callID string, in *protocol.RunOptions, args string) (string, error) {
	t.Helper()
	rt, err := f.backend.loadRuntimeByID(id)
	if err != nil {
		t.Fatal(err)
	}
	defer f.backend.releaseRuntime(rt)
	if in == nil {
		in = &protocol.RunOptions{ChildSessions: true, AgentRoles: true}
	}
	options, err := f.backend.normalizeSessionRunOptions(rt, in, rt.agent.WorkingDir)
	if err != nil {
		t.Fatal(err)
	}
	extra, _ := f.backend.withStartSessionToolIn(ctx, nil, rt, "run-direct", protocol.PromptRequest{}, options)
	for _, tool := range extra {
		if tool.Def.Function.Name == StartSessionToolName {
			return tool.Run(tools.WithToolCallID(ctx, callID), json.RawMessage(args))
		}
	}
	t.Fatalf("no StartSession in %s", id)
	return "", nil
}

func (f *dispatchFixture) setNamed(t *testing.T, id string, roles ...string) {
	t.Helper()
	if _, err := f.store.SetNamedRoles(id, roles); err != nil {
		t.Fatal(err)
	}
}

func TestRoleDispatchStartSessionWithRole(t *testing.T) {
	model := newDispatchModel(dispatchStep{marker: "please work", rounds: [][]string{{
		roleArgs("Alpha task", startSessionInstructed, "alpha"), roleArgs("Beta task", startSessionInstructed, "beta"),
	}}})
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	f.start(t, parent.ID, "user-1", "please work", dispatchOptions("alpha", "beta"))
	children := f.waitChildren(t, parent.ID, 2)
	settle(t, f.backend)

	alpha, ok := childWithRole(children, "alpha")
	if !ok || alpha.Role.Name != "Alpha Lead" || alpha.Role.Prompt != "ALPHA PROMPT" || alpha.Model != "alpha-model" || alpha.Provider != "role-provider" {
		t.Fatalf("alpha child = %+v role %+v", alpha, alpha.Role)
	}
	beta, ok := childWithRole(children, "beta")
	if !ok || beta.Model != "fixture-model" || beta.Provider != "fixture" {
		t.Fatalf("beta child (no role model) = %+v", beta)
	}
	for _, child := range []session.Meta{alpha, beta} {
		if child.Origin != session.OriginModel || child.Delegation == nil || child.Delegation.Initiation != startSessionInstructed {
			t.Fatalf("child = %+v %+v", child, child.Delegation)
		}
	}
	// The child runs on the role's model with the role's prompt.
	alphaRuns := model.requestsOf(startSessionTask + "Alpha task")
	if len(alphaRuns) == 0 || alphaRuns[0].model != "alpha-model" || !strings.Contains(alphaRuns[0].system, "ALPHA PROMPT") || !strings.Contains(alphaRuns[0].system, `"Alpha Lead"`) {
		t.Fatalf("alpha child requests = %+v", alphaRuns)
	}
	if betaRuns := model.requestsOf(startSessionTask + "Beta task"); len(betaRuns) == 0 || betaRuns[0].model != "fixture-model" || !strings.Contains(betaRuns[0].system, "BETA PROMPT") {
		t.Fatalf("beta child requests = %+v", betaRuns)
	}
	results := model.startResults()
	if len(results) != 2 {
		t.Fatalf("results = %q", results)
	}
	for _, raw := range results {
		result := decodeStartResult(t, raw)
		if result.Status != "started" || result.Role == nil || (result.Role.ID != "alpha" && result.Role.ID != "beta") {
			t.Fatalf("result = %s", raw)
		}
	}
	if named := f.namedRoles(t, parent.ID); len(named) != 0 {
		t.Fatalf("named roles left = %v", named)
	}
	// The summary carries the child's role (phase 4), so the change feed has it.
	if view := getSession(t, f.base, alpha.ID); view.Role == nil || view.Role.ID != "alpha" {
		t.Fatalf("alpha view role = %+v", view.Role)
	}
}

func TestRoleDispatchUnknownOrDisabledRole(t *testing.T) {
	model := newDispatchModel(dispatchStep{marker: "please work", rounds: [][]string{
		{roleArgs("Ghost", startSessionInstructed, "ghost")},
		{roleArgs("Off", startSessionInstructed, "off")},
	}})
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	f.addRole(t, resources.Role{ID: "off", Name: "Off Duty", Prompt: "OFF", Enabled: false})
	parent := createTestSession(t, f.base)
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions("off"))
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	results := model.startResults()
	if len(results) != 2 {
		t.Fatalf("results = %q", results)
	}
	if !strings.Contains(results[0], `role "ghost" does not exist`) || !strings.Contains(results[1], `role "off" is disabled`) {
		t.Fatalf("results = %q", results)
	}
	for _, result := range results {
		if !strings.Contains(result, "available roles: alpha, beta, gamma") {
			t.Fatalf("result does not list the roles: %q", result)
		}
	}
	if children := childrenOf(t, f.store, parent.ID); len(children) != 0 {
		t.Fatalf("children = %+v", children)
	}
	// "off" is disabled, so naming it authorized nothing.
	if named := f.namedRoles(t, parent.ID); len(named) != 0 {
		t.Fatalf("named = %v", named)
	}
}

func TestRoleDispatchRoster(t *testing.T) {
	model := newDispatchModel()
	f := newDispatchFixture(t, model)
	parent := createTestSession(t, f.base)
	// No roles: no roster and no role argument.
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions())
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	first := model.requestsOf("please work")
	if len(first) == 0 || strings.Contains(first[0].startDescription, "Roles you can assign") || strings.Contains(first[0].startSchema, `"role"`) || first[0].startDescription != startSessionDescription {
		t.Fatalf("roster without roles: %+v", first)
	}
	if strings.Contains(first[0].system, roleDispatchNote) {
		t.Fatal("role dispatch instructions advertised a roster on a role-less StartSession tool")
	}

	f.addRoles(t)
	f.addRole(t, resources.Role{ID: "off", Name: "Off Duty", Description: "Never listed", Prompt: "OFF", Enabled: false})
	accepted = f.start(t, parent.ID, "user-2", "please work again", dispatchOptions("beta"))
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	second := model.requestsOf("please work")
	got := second[len(second)-1]
	for _, want := range []string{"Roles you can assign", "- alpha: Alpha Lead — Plans the work", "- beta: Beta Builder — Builds the backend [named by the user", "- gamma: Gamma Checker — Checks"} {
		if !strings.Contains(got.startDescription, want) {
			t.Fatalf("roster lacks %q:\n%s", want, got.startDescription)
		}
	}
	for _, unwanted := range []string{"- off:", "Off Duty", "Never listed", "ALPHA PROMPT", "BETA PROMPT"} {
		if strings.Contains(got.startDescription, unwanted) {
			t.Fatalf("roster has %q:\n%s", unwanted, got.startDescription)
		}
	}
	if strings.Contains(got.startDescription, "alpha: Alpha Lead — Plans the work [named") {
		t.Fatalf("alpha marked as named:\n%s", got.startDescription)
	}
	if !strings.Contains(got.startSchema, `"role"`) {
		t.Fatalf("schema = %s", got.startSchema)
	}
	// Named roles come first.
	if strings.Index(got.startDescription, "- beta:") > strings.Index(got.startDescription, "- alpha:") {
		t.Fatalf("named role not first:\n%s", got.startDescription)
	}
}

func TestRoleRosterIsBoundedAndClean(t *testing.T) {
	var roles []resources.Role
	for i := range 40 {
		roles = append(roles, resources.Role{ID: fmt.Sprintf("r%02d", i), Name: fmt.Sprintf("Role %02d", i), Description: strings.Repeat("d", 300), Prompt: "SECRET PROMPT"})
	}
	roles[0].Name = "Bad\u200b\u202eName\nTwo"
	roles[0].Description = "line one\nline two\u2066x\u2069\x07"
	roles[39].Name = "Zulu"
	roster := roleRoster(roles, []string{"r39"})
	lines := strings.Split(strings.TrimSpace(roster), "\n")
	listed := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "- ") {
			listed++
			if len([]rune(line)) > 400 {
				t.Fatalf("line too long: %d", len([]rune(line)))
			}
		}
	}
	if listed != maxRosterRoles || !strings.Contains(roster, "(10 more roles are not listed.)") {
		t.Fatalf("listed %d:\n%s", listed, roster)
	}
	if !strings.HasPrefix(lines[1], "- r39: Zulu") || !strings.Contains(lines[1], "[named by the user") {
		t.Fatalf("named role is not first: %q", lines[1])
	}
	if !strings.Contains(roster, "- r00: BadName Two — line one line twox") {
		t.Fatalf("role text not cleaned:\n%s", roster)
	}
	if strings.Contains(roster, "SECRET PROMPT") || strings.ContainsAny(roster, "\u200b\u202e\u2066\u2069\x07") {
		t.Fatalf("roster leaks prompt or control characters:\n%q", roster)
	}
	if strings.Contains(roster, strings.Repeat("d", resources.MaxRoleDescriptionChars+1)) {
		t.Fatal("description not bounded")
	}
}

func TestReferencedRolesNormalization(t *testing.T) {
	out, err := normalizeReferencedRoles(referenced("alpha", "beta", "alpha", "beta"))
	if err != nil || len(out) != 2 || out[0].ID != "alpha" || out[1].ID != "beta" {
		t.Fatalf("dedupe = %+v %v", out, err)
	}
	if _, err := normalizeReferencedRoles(referenced("a", "b", "c", "d", "e", "f", "g", "h", "i")); err == nil {
		t.Fatal("nine roles accepted")
	}
	if out, err := normalizeReferencedRoles(referenced("a", "b", "c", "d", "e", "f", "g", "h", "a")); err != nil || len(out) != 8 {
		t.Fatalf("eight with a duplicate = %+v %v", out, err)
	}
	for _, bad := range []string{"", "has space", "x/../y", strings.Repeat("a", 65), "名"} {
		if _, err := normalizeReferencedRoles(referenced(bad)); err == nil {
			t.Fatalf("id %q accepted", bad)
		}
	}
	many := make([]protocol.ReferencedRole, maxReferencedRoleEntries+1)
	for i := range many {
		many[i].ID = "alpha"
	}
	if _, err := normalizeReferencedRoles(many); err == nil {
		t.Fatal("unbounded raw list accepted")
	}

	model := newDispatchModel()
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	f.addRole(t, resources.Role{ID: "off", Name: "Off", Prompt: "OFF", Enabled: false})
	parent := createTestSession(t, f.base)
	if status, _, raw := f.post(t, parent.ID, "nine", "please work", dispatchOptions("a", "b", "c", "d", "e", "f", "g", "h", "i")); status != http.StatusBadRequest {
		t.Fatalf("nine roles = %d %s", status, raw)
	}
	if status, _, raw := f.post(t, parent.ID, "bad-id", "please work", dispatchOptions("no such/role")); status != http.StatusBadRequest || strings.Contains(raw, "\\") {
		t.Fatalf("bad id = %d %s", status, raw)
	}
	unknownField := map[string]any{"conversation_id": parent.ID, "client_request_id": "unknown-field", "prompt": "please work",
		"options": map[string]any{"child_sessions": true, "agent_roles": true, "referenced_roles": []map[string]string{{"id": "beta", "name": "Beta"}}}}
	if resp := postJSON(t, http.DefaultClient, f.base+"/v1/sessions/"+parent.ID+"/runs", unknownField, nil); resp.StatusCode != http.StatusBadRequest {
		resp.Body.Close()
		t.Fatalf("unknown field = %d", resp.StatusCode)
	} else {
		resp.Body.Close()
	}
	// Missing and disabled roles are dropped; the message still runs.
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions("ghost", "off", "beta", "beta"))
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	if named := f.namedRoles(t, parent.ID); !slices.Equal(named, []string{"beta"}) {
		t.Fatalf("named = %v", named)
	}
	// last_run never carries them.
	meta, err := f.store.Meta(parent.ID)
	if err != nil || meta.LastRun == nil || strings.Contains(string(meta.LastRun.Options), "referenced_roles") {
		t.Fatalf("last_run = %+v %v", meta.LastRun, err)
	}
	// Nor does the wake template.
	f.backend.mu.Lock()
	rt := f.backend.sessions[parent.ID]
	f.backend.mu.Unlock()
	if rt != nil {
		rt.wake.mu.Lock()
		template := rt.wake.template.options
		rt.wake.mu.Unlock()
		if template != nil && len(template.ReferencedRoles) > 0 {
			t.Fatalf("wake template keeps %+v", template.ReferencedRoles)
		}
	}
	// Without StartSession in the run, naming authorizes nothing.
	for i, options := range []*protocol.RunOptions{
		{AgentRoles: true, ReferencedRoles: referenced("beta")},
		{ChildSessions: true, AgentRoles: true, Mode: "chat", ReferencedRoles: referenced("beta")},
		{ChildSessions: true, AgentRoles: true, PlanModeEnabled: true, ReferencedRoles: referenced("beta")},
		{ChildSessions: true, AgentRoles: true, PermissionMode: permissions.Plan, ReferencedRoles: referenced("beta")},
	} {
		accepted := f.start(t, parent.ID, fmt.Sprintf("no-tool-%d", i), "please work", options)
		waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
		if named := f.namedRoles(t, parent.ID); len(named) != 0 {
			t.Fatalf("options %d left named %v", i, named)
		}
		f.setNamed(t, parent.ID, "beta")
	}
}

func TestRoleDispatchWithoutMentionExplainsToolChoice(t *testing.T) {
	model := newDispatchModel()
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	const prompt = "这些全部交给Agent去做，你可以找内置的几个职位的Agent去做。"
	accepted := f.start(t, parent.ID, "choose-roles", prompt, dispatchOptions())
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	requests := model.requestsOf(prompt)
	if len(requests) != 1 {
		t.Fatalf("model requests after assignment = %d, want 1", len(requests))
	}
	first := requests[0]
	if !strings.Contains(first.system, roleDispatchNote) || !strings.Contains(first.startDescription, "Beta Builder") || !slices.Contains(first.tools, StartSessionToolName) {
		t.Fatal("role selection requires both routing instructions and the roster tool")
	}
	if slices.Contains(first.tools, "subagent") {
		t.Fatal("role assignment offered a private subagent")
	}
	if strings.Contains(first.startDescription, "[named by the user:") || len(f.namedRoles(t, parent.ID)) != 0 {
		t.Fatal("choosing roles from plain text must not grant direct assignment")
	}
	accepted = f.start(t, parent.ID, "ordinary-worker", "请用普通子代理检查职位配置", dispatchOptions())
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	requests = model.requestsOf(prompt)
	if len(requests) != 2 {
		t.Fatalf("model requests after next turn = %d, want 2", len(requests))
	}
	if !slices.Contains(requests[1].tools, "subagent") {
		t.Fatal("the next turn cannot use an ordinary subagent to inspect role configuration")
	}
}

func TestRoleDispatchPrivateWorkerChoice(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		private      bool
	}{
		{"quoted example", `Use a private subagent to explain the phrase "choose a role".`, true},
		{"explicit refusal", "不要开子会话。请用普通子代理检查配置。", true},
		{"declines private worker", "Choose a built-in role for the documentation. Do not use a private subagent.", false},
		{"declines private worker in Chinese", "请选一个内置职位整理文档。不要使用私有子代理。", false},
		{"refusal first", "Don't use a subagent but choose a role for the docs.", false},
		{"refusal first in Chinese", "不要用子代理而是选一个内置职位整理文档。", false},
		{"negated role", "Review the docs but do not choose a role.", true},
		{"negated role in Chinese", "请整理文档但不要选一个内置职位。", true},
		{"requests a different worker", "Choose a role for the docs. Do not use a subagent for writing but use a private worker for testing.", true},
		{"requests a different worker in Chinese", "请选一个内置职位整理文档。不要用子代理写文档但请用子代理检查测试。", true},
		{"separate tasks", "Choose a role for the documentation. Use a private subagent to review the tests separately.", true},
		{"negated task result", "Choose a role for the documentation. Use a private subagent to verify that the build does not fail.", true},
		{"negated separate action", "Choose a role for the docs. Do not edit the tests yourself but use a private subagent to review them.", true},
		{"bilingual assignment", "请挑一个合适的 built-in role 来整理文档。", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			model := newDispatchModel()
			f := newDispatchFixture(t, model)
			f.addRoles(t)
			parent := createTestSession(t, f.base)
			accepted := f.start(t, parent.ID, "route", tc.prompt, dispatchOptions())
			waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
			requests := model.requestsOf(tc.prompt)
			if len(requests) != 1 {
				t.Fatalf("model requests = %d, want 1", len(requests))
			}
			if !slices.Contains(requests[0].tools, StartSessionToolName) {
				t.Fatalf("prompt %q lost the enabled StartSession tool", tc.prompt)
			}
			if got := slices.Contains(requests[0].tools, "subagent"); got != tc.private {
				t.Fatalf("prompt %q offered tools %v, want subagent available = %t", tc.prompt, requests[0].tools, tc.private)
			}
		})
	}
}

func TestRoleDispatchClientToolWithStartSessionName(t *testing.T) {
	model := newDispatchModel()
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	const prompt = "Choose a role for the documentation."
	const description = "Open a local timer in the client."
	options := &protocol.RunOptions{
		AgentRoles: true,
		ClientTools: []protocol.ClientTool{{
			Name: StartSessionToolName, Description: description, Parameters: json.RawMessage(`{"type":"object"}`),
		}},
	}
	accepted := f.start(t, parent.ID, "client-tool", prompt, options)
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	requests := model.requestsOf(prompt)
	if len(requests) != 1 {
		t.Fatalf("model requests = %d, want 1", len(requests))
	}
	if requests[0].startDescription != description {
		t.Fatalf("client tool description = %q", requests[0].startDescription)
	}
	if strings.Contains(requests[0].system, roleDispatchNote) {
		t.Fatal("role dispatch instructions directed the model to a client tool")
	}
}

func TestRoleDispatchUserRunNoteAndNamedRoles(t *testing.T) {
	model := newDispatchModel()
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions("gamma", "alpha"))
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	requests := model.requestsOf("please work")
	if len(requests) == 0 {
		t.Fatal("no request")
	}
	system := requests[0].system
	if !strings.Contains(system, `The user named these roles in this message: "Gamma Checker" (id gamma), "Alpha Lead" (id alpha).`) ||
		!strings.Contains(system, `role set to its id and initiation "instructed"`) {
		t.Fatalf("system = %q", system)
	}
	if named := f.namedRoles(t, parent.ID); !slices.Equal(named, []string{"gamma", "alpha"}) {
		t.Fatalf("named = %v", named)
	}
	// The note is not saved to the history.
	_, messages, err := f.store.Load(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if strings.Contains(message.Content, "The user named these roles") {
			t.Fatalf("note saved: %+v", message)
		}
	}
	// A later user message without names clears them and has no note.
	accepted = f.start(t, parent.ID, "user-2", "please work more", &protocol.RunOptions{ChildSessions: true, AgentRoles: true})
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	if named := f.namedRoles(t, parent.ID); len(named) != 0 {
		t.Fatalf("named after the next message = %v", named)
	}
	all := model.requestsOf("please work")
	if strings.Contains(all[len(all)-1].system, "The user named these roles") {
		t.Fatal("note repeated in the next run")
	}
}

// continuationFixture runs "please work" naming roles; the parent opens a
// role-less warm-up child at once, which reports only after the user run
// ended, so the next steps run in child report runs.
func continuationFixture(t *testing.T, named []string, steps ...dispatchStep) (*dispatchFixture, protocol.Session, chan struct{}) {
	t.Helper()
	model := newDispatchModel(append([]dispatchStep{{marker: "please work", rounds: [][]string{{roleArgs("Warm up", startSessionInstructed, "")}}}}, steps...)...)
	gate := make(chan struct{})
	model.childGate = gate
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions(named...))
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	close(gate)
	return f, parent, gate
}

func TestRoleDispatchContinuationOpensNamedRoleOnce(t *testing.T) {
	f, parent, _ := continuationFixture(t, []string{"alpha"},
		dispatchStep{marker: "Warm up", rounds: [][]string{{roleArgs("Alpha task", startSessionInstructed, "alpha")}}},
		dispatchStep{marker: "Alpha task", rounds: [][]string{
			{roleArgs("Alpha again", startSessionInstructed, "alpha")},
			{roleArgs("Beta task", startSessionInstructed, "beta")},
		}},
	)
	// The second start of the same role asks, with the role on the card; so
	// does a role the user did not name.
	for i, want := range []string{"alpha", "beta"} {
		var request protocol.PermissionRequest
		waitUntil(t, "a start-session prompt for "+want, func() bool {
			var asked bool
			request, asked = pendingPermission(f.backend, parent.ID)
			return asked
		})
		if request.Detail == nil || request.Detail.Kind != "start_session" || request.Detail.Role == nil || request.Detail.Role.ID != want {
			t.Fatalf("prompt for %s = %+v %+v", want, request, request.Detail)
		}
		if i == 0 {
			// By now the follow-up opened alpha directly and used the role up.
			alpha, ok := childWithRole(childrenOf(t, f.store, parent.ID), "alpha")
			if !ok || alpha.Delegation == nil || alpha.Delegation.Initiation != startSessionInstructed {
				t.Fatalf("alpha child = %+v", alpha)
			}
			if len(childReportRunIDs(f.backend, parent.ID)) == 0 {
				t.Fatal("alpha was not opened in a child report run")
			}
			if named := f.namedRoles(t, parent.ID); len(named) != 0 {
				t.Fatalf("named after use = %v", named)
			}
		}
		if want == "alpha" && (request.Detail.Role.Name != "Alpha Lead" || request.Detail.Role.Avatar == nil || request.Detail.Role.Avatar.Glyph != "A") {
			t.Fatalf("role on the card = %+v", request.Detail.Role)
		}
		answerPermission(t, f.base, parent.ID, request.PermissionID, "reject", "")
		waitUntil(t, "the prompt to close", func() bool {
			next, asked := pendingPermission(f.backend, parent.ID)
			return !asked || next.PermissionID != request.PermissionID
		})
	}
	settle(t, f.backend)
	if children := childrenOf(t, f.store, parent.ID); len(children) != 2 {
		t.Fatalf("children = %d", len(children))
	}
}

func TestRoleDispatchNextUserMessageEndsTheAuthorization(t *testing.T) {
	model := newDispatchModel(
		dispatchStep{marker: "second message", rounds: [][]string{{roleArgs("Warm up", startSessionInstructed, "")}}},
		dispatchStep{marker: "Warm up", rounds: [][]string{{roleArgs("Alpha task", startSessionInstructed, "alpha")}}},
	)
	gate := make(chan struct{})
	model.childGate = gate
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	accepted := f.start(t, parent.ID, "user-1", "first message", dispatchOptions("alpha"))
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	if named := f.namedRoles(t, parent.ID); !slices.Equal(named, []string{"alpha"}) {
		t.Fatalf("named = %v", named)
	}
	accepted = f.start(t, parent.ID, "user-2", "second message", &protocol.RunOptions{ChildSessions: true, AgentRoles: true})
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	if named := f.namedRoles(t, parent.ID); len(named) != 0 {
		t.Fatalf("named after a message without names = %v", named)
	}
	close(gate)
	var request protocol.PermissionRequest
	waitUntil(t, "the continuation to ask", func() bool {
		var asked bool
		request, asked = pendingPermission(f.backend, parent.ID)
		return asked
	})
	if request.Detail == nil || request.Detail.Role == nil || request.Detail.Role.ID != "alpha" {
		t.Fatalf("prompt = %+v", request.Detail)
	}
	answerPermission(t, f.base, parent.ID, request.PermissionID, "reject", "")
	settle(t, f.backend)
	if _, ok := childWithRole(childrenOf(t, f.store, parent.ID), "alpha"); ok {
		t.Fatal("alpha opened from the previous message's authorization")
	}
}

func TestRoleDispatchModelOpenedChildDoesNotInherit(t *testing.T) {
	model := newDispatchModel(
		dispatchStep{marker: "please work", rounds: [][]string{{roleArgs("Warm up", startSessionInstructed, "")}}},
		dispatchStep{child: true, marker: "Warm up", rounds: [][]string{{roleArgs("Sub alpha", startSessionInstructed, "alpha")}}},
	)
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	f.start(t, parent.ID, "user-1", "please work", dispatchOptions("alpha"))
	children := f.waitChildren(t, parent.ID, 1)
	child := children[0]
	// A model-opened child's options never carry agent_roles: its StartSession
	// has no role argument, so the call is refused and nobody is asked.
	waitUntil(t, "the child's call to be refused", func() bool {
		if request, asked := pendingPermission(f.backend, child.ID); asked {
			t.Fatalf("the child asked: %+v", request.Detail)
		}
		return slices.ContainsFunc(model.startResults(), func(r string) bool { return strings.Contains(r, `unknown argument "role"`) })
	})
	settle(t, f.backend)
	if meta, err := f.store.Meta(child.ID); err != nil || meta.LastRun == nil || strings.Contains(string(meta.LastRun.Options), "agent_roles") {
		t.Fatalf("child last_run = %+v %v", meta.LastRun, err)
	}
	if grandchildren := childrenOf(t, f.store, child.ID); len(grandchildren) != 0 {
		t.Fatalf("grandchild opened: %+v", grandchildren)
	}
	// The parent's own authorization is untouched.
	if named := f.namedRoles(t, parent.ID); !slices.Equal(named, []string{"alpha"}) {
		t.Fatalf("parent named = %v", named)
	}
}

func TestRoleDispatchReadOnlyRoleChild(t *testing.T) {
	model := newDispatchModel(dispatchStep{marker: "please work", rounds: [][]string{{roleArgs("Review", startSessionInstructed, "rev")}}})
	f := newDispatchFixture(t, model)
	f.addRole(t, readOnlyRole("rev"))
	parent := createTestSession(t, f.base)
	f.start(t, parent.ID, "user-1", "please work", dispatchOptions("rev"))
	children := f.waitChildren(t, parent.ID, 1)
	settle(t, f.backend)
	if children[0].Role == nil || !children[0].Role.ReadOnly() {
		t.Fatalf("child role = %+v", children[0].Role)
	}
	requests := model.requestsOf(startSessionTask + "Review")
	if len(requests) == 0 {
		t.Fatal("child never ran")
	}
	for _, req := range requests {
		assertReadOnlyOffer(t, req.tools)
		if slices.Contains(req.tools, StartSessionToolName) || !strings.Contains(req.system, readOnlyRoleText) || !strings.Contains(req.system, testRolePrompt) {
			t.Fatalf("read-only child request = %+v", req)
		}
	}
}

// The example from the post: one message names three roles, each hands over
// to the next, and all three children open without a single prompt.
func TestRoleDispatchChainOfThree(t *testing.T) {
	model := newDispatchModel(
		dispatchStep{marker: "please work", rounds: [][]string{{roleArgs("Alpha task", startSessionInstructed, "alpha")}}},
		dispatchStep{marker: "Alpha task", rounds: [][]string{{roleArgs("Beta task", startSessionInstructed, "beta")}}},
		dispatchStep{marker: "Beta task", rounds: [][]string{{roleArgs("Gamma task", startSessionInstructed, "gamma")}}},
	)
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	f.start(t, parent.ID, "user-1", "please work", dispatchOptions("alpha", "beta", "gamma"))
	children := f.waitChildren(t, parent.ID, 3)
	settle(t, f.backend)
	for _, id := range []string{"alpha", "beta", "gamma"} {
		child, ok := childWithRole(children, id)
		if !ok || child.Delegation == nil || child.Delegation.Initiation != startSessionInstructed {
			t.Fatalf("child for %s = %+v", id, children)
		}
	}
	if len(childReportRunIDs(f.backend, parent.ID)) == 0 {
		t.Fatal("no child report run: the chain never left the user run")
	}
	if named := f.namedRoles(t, parent.ID); len(named) != 0 {
		t.Fatalf("named left = %v", named)
	}
}

// Two children report at the same time; the follow-up opens two named roles
// at once, each once.
func TestRoleDispatchTwoReportsOpenTwoNamedRoles(t *testing.T) {
	model := newDispatchModel(
		dispatchStep{marker: "please work", rounds: [][]string{{roleArgs("Warm one", startSessionInstructed, ""), roleArgs("Warm two", startSessionInstructed, "")}}},
		dispatchStep{marker: "Warm", rounds: [][]string{{
			roleArgs("Alpha task", startSessionInstructed, "alpha"), roleArgs("Beta task", startSessionInstructed, "beta"),
			roleArgs("Alpha twice", startSessionInstructed, "alpha"),
		}}},
	)
	gate := make(chan struct{})
	model.childGate = gate
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions("alpha", "beta"))
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	close(gate)
	// alpha and beta open; the second alpha asks.
	var request protocol.PermissionRequest
	waitUntil(t, "the second alpha to ask", func() bool {
		var asked bool
		request, asked = pendingPermission(f.backend, parent.ID)
		return asked
	})
	if request.Detail == nil || request.Detail.Role == nil || request.Detail.Role.ID != "alpha" {
		t.Fatalf("prompt = %+v", request.Detail)
	}
	answerPermission(t, f.base, parent.ID, request.PermissionID, "reject", "")
	settle(t, f.backend)
	children := childrenOf(t, f.store, parent.ID)
	alphas := 0
	for _, child := range children {
		if child.Role != nil && child.Role.ID == "alpha" {
			alphas++
		}
	}
	if _, ok := childWithRole(children, "beta"); !ok || alphas != 1 || len(children) != 4 {
		t.Fatalf("children = %d, alpha %d", len(children), alphas)
	}
}

// Lesson 1: only options.referenced_roles authorizes. A mention in the text,
// a role the client did not send, or the model's own "instructed" does not.
func TestRoleDispatchOnlyReferencedRolesAuthorize(t *testing.T) {
	cases := []struct {
		name, prompt string
		options      *protocol.RunOptions
	}{
		{"mention in the text", "please ask @Alpha [role: Alpha Lead](role:alpha) to work", &protocol.RunOptions{ChildSessions: true, AgentRoles: true}},
		{"another role named", "please work", dispatchOptions("beta")},
		{"nothing named", "please work", &protocol.RunOptions{ChildSessions: true, AgentRoles: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := newDispatchModel(dispatchStep{marker: "please", rounds: [][]string{{roleArgs("Alpha task", startSessionInstructed, "alpha")}}})
			f := newDispatchFixture(t, model)
			f.addRoles(t)
			parent := createTestSession(t, f.base)
			f.start(t, parent.ID, "user-1", tc.prompt, tc.options)
			var request protocol.PermissionRequest
			waitUntil(t, "the call to ask", func() bool {
				var asked bool
				request, asked = pendingPermission(f.backend, parent.ID)
				return asked
			})
			if request.Detail == nil || request.Detail.Role == nil || request.Detail.Role.ID != "alpha" {
				t.Fatalf("prompt = %+v", request.Detail)
			}
			answerPermission(t, f.base, parent.ID, request.PermissionID, "reject", "")
			settle(t, f.backend)
			if children := childrenOf(t, f.store, parent.ID); len(children) != 0 {
				t.Fatalf("children = %+v", children)
			}
		})
	}
}

func TestStartSessionInitiationWithRoles(t *testing.T) {
	bg := context.Background()
	named := session.Meta{NamedRoles: []string{"alpha"}}
	args := func(initiation, role string) startSessionArgs {
		return startSessionArgs{Title: "t", Brief: "b", Initiation: initiation, Role: role}
	}
	nine := session.Meta{NamedRoles: []string{"a", "b", "c", "d", "e", "f", "g", "h", "alpha"}}
	cases := []struct {
		name string
		ctx  context.Context
		meta session.Meta
		args startSessionArgs
		want string
	}{
		{"user run, named", bg, named, args("instructed", "alpha"), startSessionInstructed},
		{"child report run, named", withChildReportRun(bg, nil), named, args("instructed", "alpha"), startSessionInstructed},
		{"model-opened session's own user run, named", bg, session.Meta{Origin: session.OriginModel, NamedRoles: []string{"alpha"}}, args("instructed", "alpha"), startSessionInstructed},
		{"named but suggested", bg, named, args("suggested", "alpha"), startSessionSuggested},
		{"not named", bg, named, args("instructed", "beta"), startSessionSuggested},
		{"nothing named", bg, session.Meta{}, args("instructed", "alpha"), startSessionSuggested},
		{"wake run", context.WithValue(bg, wakeRunKey{}, true), named, args("instructed", "alpha"), startSessionSuggested},
		{"goal round", context.WithValue(bg, goalRoundKey{}, true), named, args("instructed", "alpha"), startSessionSuggested},
		{"unattended", withUnattendedRun(bg), named, args("instructed", "alpha"), startSessionSuggested},
		{"unattended child report run", withUnattendedRun(withChildReportRun(bg, nil)), named, args("instructed", "alpha"), startSessionSuggested},
		{"delegated run", withDelegatedRun(bg), named, args("instructed", "alpha"), startSessionSuggested},
		{"must ask", context.WithValue(bg, startSessionMustAskKey{}, true), named, args("instructed", "alpha"), startSessionSuggested},
		{"stored list read no wider", bg, session.Meta{NamedRoles: []string{"bad id!", "x/y"}}, args("instructed", "bad id!"), startSessionSuggested},
		{"stored list capped", bg, nine, args("instructed", "alpha"), startSessionSuggested},
		// Role-less calls keep the phase 2 rules.
		{"no role, user run", bg, session.Meta{}, args("instructed", ""), startSessionInstructed},
		{"no role, child report run", withChildReportRun(bg, nil), named, args("instructed", ""), startSessionSuggested},
		{"no role, model-opened session", bg, session.Meta{Origin: session.OriginModel}, args("instructed", ""), startSessionSuggested},
	}
	for _, tc := range cases {
		if got := startSessionInitiation(tc.ctx, tc.meta, tc.args); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}

// Lesson 2: a named role opens one child directly, whatever the timing.
func TestRoleDispatchNamedRoleIsUsedOnce(t *testing.T) {
	t.Run("second call asks", func(t *testing.T) {
		f := newDispatchFixture(t, newDispatchModel())
		f.addRoles(t)
		parent := createTestSession(t, f.base)
		f.setNamed(t, parent.ID, "alpha")
		out, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, roleArgs("One", startSessionInstructed, "alpha"))
		if err != nil || decodeStartResult(t, out).Status != "started" {
			t.Fatalf("first = %s %v", out, err)
		}
		if _, err := f.directStart(t, context.Background(), parent.ID, "call-2", nil, roleArgs("Two", startSessionInstructed, "alpha")); err == nil || !strings.Contains(err.Error(), "interactive approval") {
			t.Fatalf("second call did not have to ask: %v", err)
		}
		if children := childrenOf(t, f.store, parent.ID); len(children) != 1 {
			t.Fatalf("children = %d", len(children))
		}
	})
	t.Run("retried call", func(t *testing.T) {
		f := newDispatchFixture(t, newDispatchModel())
		f.addRoles(t)
		parent := createTestSession(t, f.base)
		f.setNamed(t, parent.ID, "alpha")
		first, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, roleArgs("One", startSessionInstructed, "alpha"))
		if err != nil {
			t.Fatal(err)
		}
		again, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, roleArgs("One", startSessionInstructed, "alpha"))
		if err != nil || decodeStartResult(t, again).Status != "already_started" || decodeStartResult(t, again).SessionID != decodeStartResult(t, first).SessionID {
			t.Fatalf("retry = %s %v", again, err)
		}
		if children := childrenOf(t, f.store, parent.ID); len(children) != 1 {
			t.Fatalf("children = %d", len(children))
		}
	})
	for _, sameID := range []bool{false, true} {
		t.Run(fmt.Sprintf("concurrent same id %v", sameID), func(t *testing.T) {
			f := newDispatchFixture(t, newDispatchModel())
			f.addRoles(t)
			parent := createTestSession(t, f.base)
			f.setNamed(t, parent.ID, "alpha")
			var wg sync.WaitGroup
			var mu sync.Mutex
			started := 0
			for i := range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					id := fmt.Sprintf("call-%d", i)
					if sameID {
						id = "call-same"
					}
					out, err := f.directStart(t, context.Background(), parent.ID, id, nil, roleArgs("Race", startSessionInstructed, "alpha"))
					if err == nil && decodeStartResult(t, out).Status == "started" {
						mu.Lock()
						started++
						mu.Unlock()
					}
				}()
			}
			wg.Wait()
			if children := childrenOf(t, f.store, parent.ID); started != 1 || len(children) != 1 {
				t.Fatalf("started %d, children %d", started, len(children))
			}
			if named := f.namedRoles(t, parent.ID); len(named) != 0 {
				t.Fatalf("named = %v", named)
			}
		})
	}
	t.Run("failed start is not refunded", func(t *testing.T) {
		f := newDispatchFixture(t, newDispatchModel())
		f.addRole(t, resources.Role{ID: "broken", Name: "Broken", Prompt: "P", Enabled: true, Model: &resources.RoleModel{Provider: "fixture", Model: "broken-model"}})
		parent := createTestSession(t, f.base)
		f.setNamed(t, parent.ID, "broken")
		if out, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, roleArgs("Fails", startSessionInstructed, "broken")); err == nil {
			t.Fatalf("started on a broken model: %s", out)
		}
		if children := childrenOf(t, f.store, parent.ID); len(children) != 0 {
			t.Fatalf("failed child left: %+v", children)
		}
		if named := f.namedRoles(t, parent.ID); len(named) != 0 {
			t.Fatalf("authorization given back: %v", named)
		}
	})
	t.Run("closing backend is not refunded", func(t *testing.T) {
		f := newDispatchFixture(t, newDispatchModel())
		f.addRoles(t)
		parent := createTestSession(t, f.base)
		f.setNamed(t, parent.ID, "alpha")
		f.backend.shuttingDown.Store(true)
		_, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, roleArgs("Late", startSessionInstructed, "alpha"))
		f.backend.shuttingDown.Store(false)
		if err == nil || !strings.Contains(err.Error(), "closing") {
			t.Fatalf("err = %v", err)
		}
		if named := f.namedRoles(t, parent.ID); len(named) != 0 {
			t.Fatalf("authorization given back: %v", named)
		}
	})
	t.Run("role removed before the call uses nothing", func(t *testing.T) {
		f := newDispatchFixture(t, newDispatchModel())
		f.addRoles(t)
		parent := createTestSession(t, f.base)
		f.setNamed(t, parent.ID, "alpha")
		if _, err := f.roles.Patch("alpha", resources.RolePatch{Enabled: ptrTo(false)}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, roleArgs("Off", startSessionInstructed, "alpha")); err == nil || !strings.Contains(err.Error(), "available roles: beta, gamma") {
			t.Fatalf("err = %v", err)
		}
		if children := childrenOf(t, f.store, parent.ID); len(children) != 0 {
			t.Fatalf("children = %+v", children)
		}
	})
}

// Named roles are stored with the session: after a restart the follow-up
// still has them, once.
func TestRoleDispatchNamedRolesSurviveRestart(t *testing.T) {
	store := openReferenceTestStore(t)
	roles, err := resources.OpenRoles(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer roles.Close()
	model := newDispatchModel()
	first := &dispatchFixture{store: store, roles: roles, model: model}
	first.backend, first.base = newDispatchBackend(t, store, roles, model)
	first.addRoles(t)
	parent := createTestSession(t, first.base)
	accepted := first.start(t, parent.ID, "user-1", "please work", dispatchOptions("alpha"))
	waitForRunTerminal(t, first.base, parent.ID, accepted.RunID)
	first.backend.Close()

	second := &dispatchFixture{store: store, roles: roles, model: model}
	second.backend, second.base = newDispatchBackend(t, store, roles, model)
	if named := second.namedRoles(t, parent.ID); !slices.Equal(named, []string{"alpha"}) {
		t.Fatalf("named after restart = %v", named)
	}
	followUp := withChildReportRun(context.Background(), nil)
	if out, err := second.directStart(t, followUp, parent.ID, "call-1", nil, roleArgs("After restart", startSessionInstructed, "alpha")); err != nil || decodeStartResult(t, out).Status != "started" {
		t.Fatalf("after restart = %s %v", out, err)
	}
	if _, err := second.directStart(t, followUp, parent.ID, "call-2", nil, roleArgs("Again", startSessionInstructed, "alpha")); err == nil {
		t.Fatal("second start after restart did not have to ask")
	}
}

// Lesson 3: naming a role only skips the question to the user. Every other
// limit on StartSession still applies, and none of them uses the role up.
func TestRoleDispatchPrecedence(t *testing.T) {
	named := func(t *testing.T) (*dispatchFixture, protocol.Session) {
		f := newDispatchFixture(t, newDispatchModel())
		f.addRoles(t)
		parent := createTestSession(t, f.base)
		f.setNamed(t, parent.ID, "alpha")
		return f, parent
	}
	call := roleArgs("Named", startSessionInstructed, "alpha")
	unused := func(t *testing.T, f *dispatchFixture, id string) {
		t.Helper()
		if got := f.namedRoles(t, id); !slices.Equal(got, []string{"alpha"}) {
			t.Fatalf("named role used: %v", got)
		}
		if child, ok := childWithRole(childrenOf(t, f.store, id), "alpha"); ok {
			t.Fatalf("alpha child opened: %+v", child)
		}
	}
	refused := []struct {
		name    string
		prepare func(t *testing.T, f *dispatchFixture, parent protocol.Session) (string, context.Context, *protocol.RunOptions)
		want    string
	}{
		{"approval policy deny", func(t *testing.T, f *dispatchFixture, parent protocol.Session) (string, context.Context, *protocol.RunOptions) {
			return parent.ID, context.Background(), &protocol.RunOptions{ChildSessions: true, AgentRoles: true, ApprovalPolicy: "deny"}
		}, "approval policy denies"},
		{"remembered deny rule", func(t *testing.T, f *dispatchFixture, parent protocol.Session) (string, context.Context, *protocol.RunOptions) {
			addSessionRule(t, f.base, parent.ID, StartSessionToolName, "deny")
			return parent.ID, context.Background(), nil
		}, "denied by permission rule"},
		{"ancestor deny rule", func(t *testing.T, f *dispatchFixture, parent protocol.Session) (string, context.Context, *protocol.RunOptions) {
			var child protocol.Session
			resp := postJSON(t, http.DefaultClient, f.base+"/v1/sessions", protocol.CreateSessionRequest{ParentSessionID: parent.ID, Model: protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}}, &child)
			resp.Body.Close()
			addSessionRule(t, f.base, parent.ID, StartSessionToolName, "deny")
			f.setNamed(t, child.ID, "alpha")
			return child.ID, context.Background(), nil
		}, "denied by permission rule"},
		{"unattended run", func(t *testing.T, f *dispatchFixture, parent protocol.Session) (string, context.Context, *protocol.RunOptions) {
			return parent.ID, withUnattendedRun(context.Background()), nil
		}, "unattended"},
		{"wake run", func(t *testing.T, f *dispatchFixture, parent protocol.Session) (string, context.Context, *protocol.RunOptions) {
			return parent.ID, context.WithValue(context.Background(), wakeRunKey{}, true), nil
		}, "interactive approval"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			f, parent := named(t)
			id, ctx, options := tc.prepare(t, f, parent)
			_, err := f.directStart(t, ctx, id, "call-1", options, call)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
			unused(t, f, id)
		})
	}
	t.Run("child session limit", func(t *testing.T) {
		model := newDispatchModel()
		gate := make(chan struct{})
		model.childGate = gate
		defer close(gate)
		f := newDispatchFixture(t, model)
		f.addRoles(t)
		parent := createTestSession(t, f.base)
		limit := &protocol.RunOptions{ChildSessions: true, AgentRoles: true, ChildSessionLimit: 1}
		if _, err := f.directStart(t, context.Background(), parent.ID, "busy", limit, roleArgs("Busy", startSessionInstructed, "")); err != nil {
			t.Fatal(err)
		}
		waitUntil(t, "the busy child to run", func() bool { return f.backend.runningChildSessions(parent.ID) == 1 })
		f.setNamed(t, parent.ID, "alpha")
		if _, err := f.directStart(t, context.Background(), parent.ID, "call-1", limit, call); err == nil || !strings.Contains(err.Error(), "interactive approval") {
			t.Fatalf("err = %v", err)
		}
		if got := f.namedRoles(t, parent.ID); !slices.Equal(got, []string{"alpha"}) {
			t.Fatalf("named role used at the limit: %v", got)
		}
		if _, ok := childWithRole(childrenOf(t, f.store, parent.ID), "alpha"); ok {
			t.Fatal("alpha opened past the limit")
		}
	})
	// Runs without the tool: no StartSession at all.
	t.Run("no tool", func(t *testing.T) {
		f, parent := named(t)
		var child, grandchild protocol.Session
		resp := postJSON(t, http.DefaultClient, f.base+"/v1/sessions", protocol.CreateSessionRequest{ParentSessionID: parent.ID, Model: protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}}, &child)
		resp.Body.Close()
		resp = postJSON(t, http.DefaultClient, f.base+"/v1/sessions", protocol.CreateSessionRequest{ParentSessionID: child.ID, Model: protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}}, &grandchild)
		resp.Body.Close()
		cases := []struct {
			name    string
			id      string
			options protocol.RunOptions
		}{
			{"chat mode", parent.ID, protocol.RunOptions{ChildSessions: true, Mode: "chat"}},
			{"plan mode", parent.ID, protocol.RunOptions{ChildSessions: true, PlanModeEnabled: true}},
			{"read-only role", parent.ID, protocol.RunOptions{ChildSessions: true, Mode: "agent", ReadOnlyRole: true}},
			{"third level", grandchild.ID, protocol.RunOptions{ChildSessions: true, Mode: "agent"}},
		}
		for _, tc := range cases {
			rt, err := f.backend.loadRuntimeByID(tc.id)
			if err != nil {
				t.Fatal(err)
			}
			extra, _ := f.backend.withStartSessionToolIn(context.Background(), nil, rt, "run", protocol.PromptRequest{}, tc.options)
			f.backend.releaseRuntime(rt)
			if offersTool(extra, StartSessionToolName) {
				t.Fatalf("%s offers StartSession", tc.name)
			}
		}
		// A tool policy deny removes it from the run.
		rt, err := f.backend.loadRuntimeByID(parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer f.backend.releaseRuntime(rt)
		options := protocol.RunOptions{ChildSessions: true, Mode: "agent", Tools: &protocol.ToolSelection{Policies: map[string]string{StartSessionToolName: "deny"}}}
		rt.mu.Lock()
		extra, _ := f.backend.withStartSessionToolIn(context.Background(), nil, rt, "run", protocol.PromptRequest{}, options)
		restore := applyRunOptionsWith(rt.agent, options, extra)
		offered := offersTool(rt.agent.RunTools, StartSessionToolName)
		restore()
		rt.mu.Unlock()
		if offered {
			t.Fatal("a deny policy kept StartSession")
		}
		unused(t, f, parent.ID)
	})
	// AI review: the direct start is reviewed like any action; a call that
	// asks the user is not.
	t.Run("ai review", func(t *testing.T) {
		f, parent := named(t)
		rt, err := f.backend.loadRuntimeByID(parent.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer f.backend.releaseRuntime(rt)
		options := protocol.RunOptions{ChildSessions: true, AgentRoles: true, Mode: "agent"}
		for _, tc := range []struct {
			ctx  context.Context
			args string
			asks bool
		}{
			{context.Background(), call, false},
			{withChildReportRun(context.Background(), nil), call, false},
			{context.Background(), roleArgs("Other", startSessionInstructed, "beta"), true},
			{withDelegatedRun(context.Background()), call, true},
		} {
			if got := f.backend.startSessionAsksUser(tc.ctx, rt, options, json.RawMessage(tc.args)); got != tc.asks {
				t.Fatalf("asks for %s = %v", tc.args, got)
			}
		}
		reviewed := 0
		hooks := withoutStartSessionReview(tools.ReviewHooks{
			Before: func(ctx context.Context, _ string, _ json.RawMessage) (context.Context, error) {
				reviewed++
				return ctx, nil
			},
			After: func(_ context.Context, _ string, _ json.RawMessage, r tools.Result) tools.Result { return r },
		}, func(ctx context.Context, raw json.RawMessage) bool {
			return f.backend.startSessionAsksUser(ctx, rt, options, raw)
		})
		if _, err := hooks.Before(context.Background(), StartSessionToolName, json.RawMessage(call)); err != nil || reviewed != 1 {
			t.Fatalf("named start not reviewed: %d %v", reviewed, err)
		}
		ctx, _ := hooks.Before(context.Background(), StartSessionToolName, json.RawMessage(roleArgs("Other", startSessionInstructed, "beta")))
		if reviewed != 1 || !startSessionMustAsk(ctx) {
			t.Fatal("an asking call was reviewed or may skip the question")
		}
		unused(t, f, parent.ID)
	})
}

// Lesson 4: a role changes the child's model and prompt, never its
// permissions: the child's options are childRunOptions of the parent's.
func TestRoleDispatchChildOptionsNotWiderThanParent(t *testing.T) {
	f := newDispatchFixture(t, newDispatchModel())
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	f.setNamed(t, parent.ID, "alpha")
	// No sandbox here: this machine may not enforce one (childRunOptions
	// keeps it, see TestChildRunOptionsInheritPermissions).
	in := &protocol.RunOptions{
		ChildSessions: true, AgentRoles: true, PermissionMode: permissions.FullAccess, ApprovalPolicy: "auto",
		Tools: &protocol.ToolSelection{Policies: map[string]string{"Bash": "deny"}},
	}
	out, err := f.directStart(t, context.Background(), parent.ID, "call-1", in, roleArgs("Capped", startSessionInstructed, "alpha"))
	if err != nil {
		t.Fatal(err)
	}
	child, err := f.store.Meta(decodeStartResult(t, out).SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if child.Model != "alpha-model" || child.Role == nil || child.Role.ID != "alpha" || child.LastRun == nil || child.LastRun.Model != "alpha-model" {
		t.Fatalf("child = %+v", child)
	}
	var stored protocol.RunOptions
	if err := json.Unmarshal(child.LastRun.Options, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.PermissionMode != permissions.FullAccess || stored.ApprovalPolicy != "auto" || stored.Tools == nil ||
		stored.Tools.Policies["Bash"] != "deny" || len(stored.ReferencedRoles) != 0 || !stored.ChildSessions {
		t.Fatalf("child options = %+v", stored)
	}
	if !slices.Equal(mustJSON(t, stored), mustJSON(t, childRunOptions(stored))) {
		t.Fatalf("deriving child options again changed the stored options: %+v", stored)
	}
	// The role is fixed at creation (phase 4): no write may change it.
	if err := f.store.SetTitle(child.ID, "renamed"); err != nil {
		t.Fatal(err)
	}
	if after, _ := f.store.Meta(child.ID); after.Role == nil || after.Role.ID != "alpha" {
		t.Fatalf("role changed to %+v", after.Role)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	out, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestHealthAdvertisesAgentRoles(t *testing.T) {
	h := healthJSON(t, &Server{token: healthTestToken})
	capabilities, _ := h["capabilities"].(map[string]any)
	if jsonInt(t, capabilities["agent_roles"], "capabilities.agent_roles") != 1 {
		t.Fatalf("capabilities = %v", capabilities)
	}
}
