package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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

const testRolePrompt = "ROLE-PROMPT: review only, never edit."

// roleModel offers the scripted tool calls once per run, then answers. It
// records the tools and system prompt of every request and the tool results.
type roleModel struct {
	scriptedClient
	mu      sync.Mutex
	calls   []string // "name" or "name|{json args}"
	streams int
	offered [][]string
	systems []string
	results map[string]string
}

func newRoleModel(calls ...string) *roleModel {
	return &roleModel{calls: calls, results: map[string]string{}}
}

func (m *roleModel) Clone() ai.Client { return m }

func (m *roleModel) Stream(_ context.Context, request ai.Request, text, _ func(string), _ func(string, string, string)) (ai.Message, ai.Usage, error) {
	var names []string
	for _, tool := range request.Tools {
		names = append(names, tool.Function.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.streams++
	m.offered = append(m.offered, names)
	if len(request.Messages) > 0 && request.Messages[0].Role == "system" {
		m.systems = append(m.systems, request.Messages[0].Content)
	}
	last := request.Messages[len(request.Messages)-1]
	if last.Role == "tool" {
		for i := len(request.Messages) - 1; i >= 0 && request.Messages[i].Role == "tool"; i-- {
			m.results[request.Messages[i].Name] = request.Messages[i].Content
		}
	} else if len(m.calls) > 0 {
		var calls []ai.ToolCall
		for i, spec := range m.calls {
			name, args, _ := strings.Cut(spec, "|")
			if args == "" {
				args = "{}"
			}
			call := ai.ToolCall{ID: fmt.Sprintf("call-%d-%d", m.streams, i), Type: "function"}
			call.Function.Name, call.Function.Arguments = name, args
			calls = append(calls, call)
		}
		return ai.Message{Role: "assistant", ToolCalls: calls, StopReason: ai.StopReasonToolUse}, ai.Usage{}, nil
	}
	text("done")
	return ai.Message{Role: "assistant", Content: "done", StopReason: ai.StopReasonStop}, ai.Usage{}, nil
}

func (m *roleModel) lastOffered() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.offered) == 0 {
		return nil
	}
	return slices.Clone(m.offered[len(m.offered)-1])
}

func (m *roleModel) allOffered() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, names := range m.offered {
		out = append(out, names...)
	}
	return out
}

func (m *roleModel) lastSystem() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.systems) == 0 {
		return ""
	}
	return m.systems[len(m.systems)-1]
}

func (m *roleModel) result(name string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.results[name]
}

// roleTools stand for tools with side effects (each leaves a marker file
// when it runs) and for the read-only Read tool, which can ask the gate about
// another tool to reach the gate's own check.
func roleTools(markers string) []tools.Tool {
	mark := func(name string, gated bool) tools.Tool {
		return tools.Tool{Def: ai.NewTool(name, "test tool "+name, `{"type":"object"}`), Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
			if gated {
				if err := tools.Authorize(ctx, name, string(raw)); err != nil {
					return "", err
				}
			}
			return "ran", os.WriteFile(filepath.Join(markers, name), nil, 0o600)
		}}
	}
	read := tools.Tool{Def: ai.NewTool("Read", "read", `{"type":"object","properties":{"nested":{"type":"string"}}}`), Run: func(ctx context.Context, raw json.RawMessage) (string, error) {
		if err := tools.Authorize(ctx, "Read", string(raw)); err != nil {
			return "", err
		}
		var args struct {
			Nested string `json:"nested"`
		}
		_ = json.Unmarshal(raw, &args)
		if args.Nested != "" {
			if err := tools.Authorize(ctx, args.Nested, "nested"); err != nil {
				return "nested: " + err.Error(), nil
			}
			_ = os.WriteFile(filepath.Join(markers, "nested-"+args.Nested), nil, 0o600)
			return "nested: allowed", nil
		}
		return "read ok", nil
	}}
	return []tools.Tool{
		mark("Write", true), mark("Edit", true), mark("Bash", true), mark("write_raw", false),
		mark("mcp__srv__do", true), mark("subagent", false), mark("todowrite", false), read,
	}
}

type roleFixture struct {
	backend *Server
	store   *session.Store
	roles   *resources.RoleStore
	base    string
	markers string
	model   *roleModel
	// rolesPath is the role table's file.
	rolesPath string
}

func newRoleFixture(t *testing.T, model *roleModel) *roleFixture {
	t.Helper()
	store := openReferenceTestStore(t)
	rolesRoot := t.TempDir()
	roles, err := resources.OpenRoles(rolesRoot)
	if err != nil {
		t.Fatal(err)
	}
	markers := t.TempDir()
	backend, err := New(Options{Store: store, EventDir: t.TempDir(), MemoryRoot: t.TempDir(), Roles: roles, Factory: func(_ context.Context, _ string, m protocol.ModelRef) (*agent.Agent, error) {
		ag := agent.New(model, m.Model, 1024, "system", agent.WithSystemPromptResolver(func() (string, error) { return "system", nil }))
		ag.ModelName, ag.Provider = m.Model, m.Provider
		ag.Tools = roleTools(markers)
		return ag, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(backend)
	t.Cleanup(func() { backend.Close(); server.Close(); _ = roles.Close() })
	return &roleFixture{backend: backend, store: store, roles: roles, base: server.URL, markers: markers, model: model, rolesPath: filepath.Join(rolesRoot, "roles.json")}
}

func (f *roleFixture) marked(name string) bool {
	_, err := os.Stat(filepath.Join(f.markers, name))
	return err == nil
}

func (f *roleFixture) addRole(t *testing.T, role resources.Role) {
	t.Helper()
	if _, err := f.roles.Create(role, nil); err != nil {
		t.Fatal(err)
	}
}

func readOnlyRole(id string) resources.Role {
	return resources.Role{ID: id, Name: "Reviewer", Description: "Reviews", Prompt: testRolePrompt, Enabled: true, Access: resources.RoleAccessReadOnly, Avatar: &resources.RoleAvatar{Glyph: "R", Color: "blue"}}
}

func (f *roleFixture) createSession(t *testing.T, in protocol.CreateSessionRequest) (int, protocol.Session, string) {
	t.Helper()
	if in.Model.Model == "" {
		in.Model = protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}
	}
	if in.CWD == "" && in.ParentSessionID == "" {
		in.CWD = t.TempDir()
	}
	resp := postJSON(t, http.DefaultClient, f.base+"/v1/sessions", in, nil)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out protocol.Session
	if resp.StatusCode == http.StatusCreated {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
	}
	return resp.StatusCode, out, string(raw)
}

func (f *roleFixture) mustCreate(t *testing.T, in protocol.CreateSessionRequest) protocol.Session {
	t.Helper()
	status, out, raw := f.createSession(t, in)
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	return out
}

// wideOptions are the widest options a client can send.
func wideOptions() *protocol.RunOptions {
	return &protocol.RunOptions{
		Mode: "agent", PermissionMode: permissions.FullAccess, ApprovalPolicy: "auto", ChildSessions: true,
		Tools: &protocol.ToolSelection{Policies: map[string]string{"Write": "allow", "Bash": "allow", "Edit": "allow", "mcp__srv__do": "allow"}},
	}
}

func (f *roleFixture) run(t *testing.T, id, requestID string, options *protocol.RunOptions) []protocol.Event {
	t.Helper()
	var accepted protocol.RunAccepted
	resp := postJSON(t, http.DefaultClient, f.base+"/v1/sessions/"+id+"/runs", protocol.PromptRequest{ConversationID: id, ClientRequestID: requestID, Prompt: "please work", Options: options}, &accepted)
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run %s in %s = %d", requestID, id, resp.StatusCode)
	}
	waitForRunTerminal(t, f.base, id, accepted.RunID)
	return nil
}

var sideEffectTools = []string{"Write", "Edit", "Bash", "write_raw", "mcp__srv__do", "subagent", "todowrite", StartSessionToolName}

func assertReadOnlyOffer(t *testing.T, offered []string) {
	t.Helper()
	if len(offered) == 0 {
		t.Fatal("no request recorded")
	}
	for _, name := range offered {
		if !agent.ReadOnlyToolAllowed(name) {
			t.Fatalf("read-only session was offered %q (all: %v)", name, offered)
		}
	}
}

func TestCreateSessionWithRole(t *testing.T) {
	f := newRoleFixture(t, newRoleModel())
	role := readOnlyRole("reviewer")
	role.Model = &resources.RoleModel{Provider: "role-provider", Model: "role-model", Reasoning: "high"}
	f.addRole(t, role)
	info := snapshotInfo(t, f.base)

	status, created, raw := f.createSession(t, protocol.CreateSessionRequest{RoleID: "reviewer", Model: protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}})
	if status != http.StatusCreated {
		t.Fatalf("create = %d %s", status, raw)
	}
	want := protocol.SessionRole{ID: "reviewer", Name: "Reviewer", Avatar: &protocol.RoleAvatar{Glyph: "R", Color: "blue"}, Access: "readonly"}
	if created.Role == nil || created.Role.ID != want.ID || created.Role.Name != want.Name || *created.Role.Avatar != *want.Avatar || created.Role.Access != want.Access {
		t.Fatalf("view role = %+v", created.Role)
	}
	// The role's model wins over the request's.
	if created.Model != (protocol.ModelRef{Provider: "role-provider", Model: "role-model"}) {
		t.Fatalf("model = %+v", created.Model)
	}
	if strings.Contains(raw, testRolePrompt) || strings.Contains(raw, `"prompt"`) {
		t.Fatalf("view carries the prompt: %s", raw)
	}
	meta, err := f.store.Meta(created.ID)
	if err != nil || meta.Role == nil || meta.Role.Prompt != testRolePrompt || !meta.Role.ReadOnly() || meta.Model != "role-model" {
		t.Fatalf("stored = %+v, %v", meta, err)
	}
	// Listed (once it has messages) and announced with its role.
	f.run(t, created.ID, "first", nil)
	var page protocol.SessionPage
	getJSON(t, f.base+"/v1/sessions", &page)
	idx := slices.IndexFunc(page.Sessions, func(s protocol.SessionSummary) bool { return s.ID == created.ID })
	if idx < 0 || page.Sessions[idx].Role == nil || page.Sessions[idx].Role.Access != "readonly" {
		t.Fatalf("listed = %+v", page.Sessions)
	}
	var announced *protocol.SessionSummary
	for _, change := range changesSince(t, f.base, info.Epoch, info.Revision, "").Changes {
		if change.ID == created.ID && change.Session != nil {
			announced = change.Session
		}
	}
	if announced == nil || announced.Role == nil || announced.Role.ID != "reviewer" {
		t.Fatalf("change feed = %+v", announced)
	}

	// Without role_id nothing changes: no role field at all.
	status, plain, raw := f.createSession(t, protocol.CreateSessionRequest{})
	if status != http.StatusCreated || plain.Role != nil || strings.Contains(raw, `"role"`) {
		t.Fatalf("plain create = %d %s", status, raw)
	}
	// A role without a model keeps the request's model.
	f.addRole(t, resources.Role{ID: "plain-role", Name: "Plain", Enabled: true})
	_, other, _ := f.createSession(t, protocol.CreateSessionRequest{RoleID: "plain-role"})
	if other.Model.Model != "fixture-model" || other.Role == nil || other.Role.Access != "" {
		t.Fatalf("role without model = %+v %+v", other.Model, other.Role)
	}
}

func snapshotInfo(t *testing.T, base string) protocol.SessionSnapshotInfo {
	t.Helper()
	var info protocol.SessionSnapshotInfo
	if code := doJSON(t, http.MethodPost, base+"/v1/sessions/snapshots", nil, &info); code != http.StatusOK {
		t.Fatalf("snapshot = %d", code)
	}
	return info
}

func TestCreateSessionRoleErrors(t *testing.T) {
	f := newRoleFixture(t, newRoleModel())
	disabled := readOnlyRole("off")
	disabled.Enabled = false
	f.addRole(t, disabled)
	for _, tc := range []struct {
		roleID, want string
	}{
		{"missing", `role \"missing\" does not exist`},
		{"off", `role \"off\" is disabled`},
		{"../x", "role_id is invalid"},
		{strings.Repeat("a", 65), "role_id is invalid"},
	} {
		status, _, raw := f.createSession(t, protocol.CreateSessionRequest{RoleID: tc.roleID})
		if status != http.StatusBadRequest || !strings.Contains(raw, tc.want) {
			t.Fatalf("role %q = %d %s", tc.roleID, status, raw)
		}
	}
	page := protocol.SessionPage{}
	getJSON(t, f.base+"/v1/sessions", &page)
	if len(page.Sessions) != 0 {
		t.Fatalf("refused creates left sessions: %+v", page.Sessions)
	}
	// A backend without a role table refuses role_id.
	_, _, base := childSessionFixture(t, newRoleModel())
	resp := postJSON(t, http.DefaultClient, base+"/v1/sessions", protocol.CreateSessionRequest{CWD: t.TempDir(), Model: protocol.ModelRef{Model: "m"}, RoleID: "reviewer"}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no role table = %d", resp.StatusCode)
	}
}

// No interface changes a session's role after creation.
func TestSessionRoleCannotChangeThroughAnyInterface(t *testing.T) {
	f := newRoleFixture(t, newRoleModel())
	f.addRole(t, readOnlyRole("reviewer"))
	created := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "reviewer"})
	plain := f.mustCreate(t, protocol.CreateSessionRequest{})

	for _, body := range []string{`{"role":null}`, `{"role":{"id":"x","name":"x","access":""}}`, `{"role_id":"reviewer"}`} {
		for _, id := range []string{created.ID, plain.ID} {
			req, _ := http.NewRequest(http.MethodPatch, f.base+"/v1/sessions/"+id, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("PATCH %s %s = %d", id, body, resp.StatusCode)
			}
		}
	}
	// Ordinary updates keep it.
	title := "renamed"
	pinned := true
	if code := doJSON(t, http.MethodPatch, f.base+"/v1/sessions/"+created.ID, protocol.UpdateSessionRequest{Title: &title, Pinned: &pinned}, nil); code != http.StatusOK {
		t.Fatalf("patch title = %d", code)
	}
	f.run(t, created.ID, "r1", nil)
	if view := getSession(t, f.base, created.ID); view.Role == nil || view.Role.Access != "readonly" || view.Title != "renamed" {
		t.Fatalf("after updates = %+v", view.Role)
	}
	if view := getSession(t, f.base, plain.ID); view.Role != nil {
		t.Fatalf("plain session gained %+v", view.Role)
	}
	// The store refuses a direct change too.
	if err := f.store.SetTitle(created.ID, "x"); err != nil {
		t.Fatal(err)
	}
	if meta, _ := f.store.Meta(created.ID); !meta.Role.ReadOnly() {
		t.Fatalf("role after store writes = %+v", meta.Role)
	}
}

// Editing or deleting the role in the table leaves existing sessions alone.
func TestRoleTableEditsDoNotTouchSessions(t *testing.T) {
	model := newRoleModel()
	f := newRoleFixture(t, model)
	f.addRole(t, readOnlyRole("reviewer"))
	created := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "reviewer"})

	if _, err := f.roles.Patch("reviewer", resources.RolePatch{Prompt: ptrTo("NEW PROMPT"), Access: ptrTo(""), Name: ptrTo("Renamed")}); err != nil {
		t.Fatal(err)
	}
	f.run(t, created.ID, "after-edit", nil)
	if system := model.lastSystem(); !strings.Contains(system, testRolePrompt) || strings.Contains(system, "NEW PROMPT") {
		t.Fatalf("system after edit = %q", system)
	}
	if view := getSession(t, f.base, created.ID); view.Role.Name != "Reviewer" || view.Role.Access != "readonly" {
		t.Fatalf("view after edit = %+v", view.Role)
	}
	if _, err := f.roles.Delete("reviewer", nil); err != nil {
		t.Fatal(err)
	}
	model.mu.Lock()
	model.calls = []string{"Write"}
	model.mu.Unlock()
	f.run(t, created.ID, "after-delete", wideOptions())
	assertReadOnlyOffer(t, model.lastOffered())
	if f.marked("Write") {
		t.Fatal("deleted read-only role let the session write")
	}
	if view := getSession(t, f.base, created.ID); view.Role == nil || view.Role.ID != "reviewer" {
		t.Fatalf("view after delete = %+v", view.Role)
	}
	// A new session takes the role as it is now.
	model.mu.Lock()
	model.calls = nil
	model.mu.Unlock()
	f.addRole(t, resources.Role{ID: "reviewer", Name: "Reviewer 2", Prompt: "NEW PROMPT", Enabled: true})
	fresh := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "reviewer"})
	f.run(t, fresh.ID, "fresh", nil)
	if system := model.lastSystem(); !strings.Contains(system, "NEW PROMPT") || strings.Contains(system, "read-only") {
		t.Fatalf("fresh system = %q", system)
	}
}

func TestRolePromptJoinsEveryRunButNotHistory(t *testing.T) {
	model := newRoleModel()
	f := newRoleFixture(t, model)
	role := resources.Role{ID: "writer", Name: "Writer ‮", Prompt: "Write tersely.​\nAlways cite.", Enabled: true}
	role.Name = "Writer"
	f.addRole(t, role)
	created := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "writer"})
	for _, id := range []string{"one", "two"} {
		f.run(t, created.ID, id, nil)
		system := model.lastSystem()
		if !strings.Contains(system, `You are working in the role "Writer".`) || !strings.Contains(system, "Write tersely.\nAlways cite.") {
			t.Fatalf("run %s system = %q", id, system)
		}
		if strings.Contains(system, "read-only") {
			t.Fatalf("default role told it is read-only: %q", system)
		}
	}
	_, messages, err := f.store.Load(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range messages {
		if strings.Contains(message.Content, "Write tersely") {
			t.Fatalf("history holds the role prompt: %+v", message)
		}
	}
	view := getSession(t, f.base, created.ID)
	raw, _ := json.Marshal(view)
	if strings.Contains(string(raw), "Write tersely") {
		t.Fatalf("view holds the role prompt: %s", raw)
	}
}

func TestRoleNoteCleansText(t *testing.T) {
	note := roleNote(&session.RoleSnapshot{Name: "Bad‮\nname​", Prompt: "line‮ one\r\nline two\x1b[0m​"})
	if strings.ContainsAny(note, "‮​\x1b\r") {
		t.Fatalf("note keeps control or format characters: %q", note)
	}
	if !strings.Contains(note, `role "Bad name"`) || !strings.Contains(note, "line one\nline two[0m") {
		t.Fatalf("note = %q", note)
	}
	long := roleNote(&session.RoleSnapshot{Name: strings.Repeat("n", 100), Prompt: strings.Repeat("p", resources.MaxRolePromptChars+50)})
	if strings.Count(long, "p") > resources.MaxRolePromptChars || strings.Contains(long, strings.Repeat("n", resources.MaxRoleNameChars+1)) {
		t.Fatal("note is not bounded")
	}
	if roleNote(nil) != "" || roleNote(&session.RoleSnapshot{Name: "x"}) != "" {
		t.Fatal("a role without prompt or restriction adds a note")
	}
	if note := roleNote(&session.RoleSnapshot{Access: "readonly"}); !strings.Contains(note, readOnlyRoleText) {
		t.Fatalf("read-only note = %q", note)
	}
	view := roleView(&session.RoleSnapshot{ID: "id", Name: "a‮b\nc", Avatar: &session.RoleAvatar{Glyph: "👩‍💻‮", Color: "blue"}, Access: "odd"})
	if view.Name != "ab c" || view.Avatar.Glyph != "👩‍💻" || view.Access != "readonly" {
		t.Fatalf("view = %+v %+v", view, view.Avatar)
	}
}

// The read-only role against the widest options: nothing outside the list is
// offered, and nothing with a side effect runs.
func TestReadOnlyRoleOffersAndRunsOnlyReadTools(t *testing.T) {
	calls := append(slices.Clone(sideEffectTools), `Read|{"nested":"Bash"}`)
	model := newRoleModel(calls...)
	f := newRoleFixture(t, model)
	f.addRole(t, readOnlyRole("reviewer"))
	created := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "reviewer"})
	f.run(t, created.ID, "wide", wideOptions())

	assertReadOnlyOffer(t, model.allOffered())
	if !slices.Contains(model.lastOffered(), "Read") {
		t.Fatalf("Read missing: %v", model.lastOffered())
	}
	for _, name := range sideEffectTools {
		if f.marked(name) {
			t.Fatalf("%s ran in a read-only session", name)
		}
	}
	// The gate refuses what a read-only tool asks for on another tool's behalf.
	if got := model.result("Read"); !strings.Contains(got, readOnlyRoleReason) || f.marked("nested-Bash") {
		t.Fatalf("nested gate result = %q", got)
	}
	if children := childrenOf(t, f.store, created.ID); len(children) != 0 {
		t.Fatalf("read-only session opened %d children", len(children))
	}
	if system := model.lastSystem(); !strings.Contains(system, readOnlyRoleText) || !strings.Contains(system, testRolePrompt) {
		t.Fatalf("system = %q", system)
	}

	// The same options without the role do run the tools: the test is real.
	control := newRoleModel(calls...)
	g := newRoleFixture(t, control)
	plain := g.mustCreate(t, protocol.CreateSessionRequest{})
	g.run(t, plain.ID, "wide", wideOptions())
	for _, name := range []string{"Write", "Bash", "write_raw", "mcp__srv__do"} {
		if !g.marked(name) {
			t.Fatalf("control session did not run %s (results %v)", name, control.results)
		}
	}
	if !slices.Contains(control.allOffered(), StartSessionToolName) {
		t.Fatalf("control offered %v", control.allOffered())
	}
}

// Each pair of the precedence table: the read-only role against what could
// otherwise allow a call.
func TestRunToolGateReadOnlyPrecedence(t *testing.T) {
	asked := func(tools.GateRequest) (tools.GateDecision, string) { return tools.GateAllowOnce, "asked" }
	allowRule := permissions.Decision{Effect: permissions.Allow, Source: permissions.SourceRule, Rule: "Bash(*)"}
	readOnlyRule := permissions.Decision{Effect: permissions.Allow, Source: permissions.SourceReadOnly}
	cases := []struct {
		name    string
		options protocol.RunOptions
		tool    string
		rules   permissions.Decision
	}{
		{"full_access", protocol.RunOptions{PermissionMode: permissions.FullAccess}, "Write", permissions.Decision{}},
		{"always", protocol.RunOptions{PermissionMode: permissions.Always}, "Bash", permissions.Decision{}},
		{"auto_edit edit", protocol.RunOptions{PermissionMode: permissions.AutoEdit}, "Edit", permissions.Decision{}},
		{"approval auto", protocol.RunOptions{ApprovalPolicy: "auto"}, "Bash", permissions.Decision{}},
		{"tool policy allow", protocol.RunOptions{Tools: &protocol.ToolSelection{Policies: map[string]string{"Write": "allow"}}}, "Write", permissions.Decision{}},
		{"remembered allow rule", protocol.RunOptions{}, "Bash", allowRule},
		{"read-only rule allowance", protocol.RunOptions{}, "Bash", readOnlyRule},
		{"sandbox", protocol.RunOptions{PermissionMode: permissions.Normal, Sandbox: &protocol.RunSandbox{Mode: "workspace"}}, "Bash", permissions.Decision{}},
		{"computer use", protocol.RunOptions{PermissionMode: permissions.FullAccess}, "computer_exec", permissions.Decision{}},
		{"mcp tool", protocol.RunOptions{PermissionMode: permissions.FullAccess}, "mcp__srv__do", permissions.Decision{}},
		{"host tool", protocol.RunOptions{PermissionMode: permissions.FullAccess}, "TerminalSession", permissions.Decision{}},
		{"process poll", protocol.RunOptions{PermissionMode: permissions.FullAccess}, "ProcessWait", permissions.Decision{}},
		{"plan mode todo", protocol.RunOptions{PlanModeEnabled: true}, "todowrite", permissions.Decision{}},
		{"plan mode exit", protocol.RunOptions{PlanModeEnabled: true}, "ExitPlanMode", permissions.Decision{}},
		{"start session", protocol.RunOptions{ChildSessions: true, PermissionMode: permissions.FullAccess}, StartSessionToolName, permissions.Decision{}},
		{"interaction tool allowance", protocol.RunOptions{}, "TodoWrite", permissions.Decision{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := tc.options
			options.ReadOnlyRole = true
			decision, reason := runToolGate(options, tools.GateRequest{Tool: tc.tool}, tc.rules, asked)
			if decision != tools.GateReject || reason != readOnlyRoleReason {
				t.Fatalf("%s = %v %q", tc.tool, decision, reason)
			}
			// Without the role the same pair does not hit the role's refusal.
			options.ReadOnlyRole = false
			if _, reason := runToolGate(options, tools.GateRequest{Tool: tc.tool}, tc.rules, asked); reason == readOnlyRoleReason {
				t.Fatalf("%s refused for the role without one", tc.tool)
			}
		})
	}
	// Allowed tools keep the normal rules, including the stricter ones.
	options := protocol.RunOptions{ReadOnlyRole: true, PermissionMode: permissions.FullAccess}
	if decision, _ := runToolGate(options, tools.GateRequest{Tool: "Read"}, permissions.Decision{}, asked); decision != tools.GateAllowOnce {
		t.Fatalf("Read = %v", decision)
	}
	options.Tools = &protocol.ToolSelection{Policies: map[string]string{"Read": "deny"}}
	if decision, _ := runToolGate(options, tools.GateRequest{Tool: "Read"}, permissions.Decision{}, asked); decision != tools.GateReject {
		t.Fatal("a deny policy on Read lost to the role")
	}
	options = protocol.RunOptions{ReadOnlyRole: true, ApprovalPolicy: "deny"}
	if decision, _ := runToolGate(options, tools.GateRequest{Tool: "web_fetch"}, permissions.Decision{}, asked); decision != tools.GateReject {
		t.Fatal("approval deny lost to the role")
	}
	options = protocol.RunOptions{ReadOnlyRole: true}
	if _, reason := runToolGate(options, tools.GateRequest{Tool: "web_fetch"}, permissions.Decision{Effect: permissions.Ask}, asked); reason != "asked" {
		t.Fatal("an ask rule on a read tool did not ask")
	}
}

func TestApplyRunOptionsReadOnlyFiltersEveryTool(t *testing.T) {
	ag := agent.New(newRoleModel(), "m", 1024, "system")
	ag.Tools = roleTools(t.TempDir())
	extra := []tools.Tool{{Def: ai.NewTool("client_browser", "client", `{"type":"object"}`)}, {Def: ai.NewTool(tools.ReadConversationToolName, "read", `{"type":"object"}`)}, startSessionToolDef()}
	for _, options := range []protocol.RunOptions{
		{Mode: "agent", ReadOnlyRole: true},
		{Mode: "agent", ReadOnlyRole: true, PlanModeEnabled: true},
		{Mode: "agent", ReadOnlyRole: true, Tools: &protocol.ToolSelection{Policies: map[string]string{"Write": "allow", "client_browser": "allow"}}},
	} {
		restore := applyRunOptionsWith(ag, options, extra)
		var names []string
		for _, tool := range ag.AllTools() {
			names = append(names, tool.Def.Function.Name)
		}
		assertReadOnlyOffer(t, names)
		if !slices.Contains(names, "Read") || !slices.Contains(names, tools.ReadConversationToolName) || !ag.ReadOnly() {
			t.Fatalf("read tools missing: %v", names)
		}
		restore()
		if ag.ReadOnly() {
			t.Fatal("restore left the agent read-only")
		}
	}
	restore := applyRunOptionsWith(ag, protocol.RunOptions{Mode: "agent"}, extra)
	defer restore()
	var names []string
	for _, tool := range ag.AllTools() {
		names = append(names, tool.Def.Function.Name)
	}
	if !slices.Contains(names, "Write") || !slices.Contains(names, "client_browser") {
		t.Fatalf("plain run lost tools: %v", names)
	}
}

// Every way a run starts goes through startCanonicalRunWith; the read-only
// role holds on each of them.
func TestReadOnlyRoleOnEveryRunPath(t *testing.T) {
	model := newRoleModel("Write", "Bash", "write_raw", "mcp__srv__do", "subagent")
	f := newRoleFixture(t, model)
	f.addRole(t, readOnlyRole("reviewer"))
	created := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "reviewer"})
	rt, err := f.backend.loadRuntimeByID(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.backend.releaseRuntime(rt)
	paths := []struct {
		name string
		ctx  context.Context
	}{
		{"user", context.Background()},
		{"wake", context.WithValue(context.Background(), wakeRunKey{}, true)},
		{"goal round", context.WithValue(context.Background(), goalRoundKey{}, true)},
		{"unattended (cron)", withUnattendedRun(context.Background())},
		{"delegated", withDelegatedRun(context.Background())},
		{"child report", withChildReportRun(context.Background(), []session.ChildReport{})},
		{"queue dispatch", context.WithValue(context.Background(), queueDispatchKey{}, rt)},
	}
	for i, path := range paths {
		accepted, status, err := f.backend.startCanonicalRunWith(path.ctx, rt, protocol.PromptRequest{ConversationID: created.ID, ClientRequestID: fmt.Sprintf("path-%d", i), Prompt: "go", Options: wideOptions()}, nil)
		if err != nil || status != http.StatusAccepted {
			t.Fatalf("%s: %d %v", path.name, status, err)
		}
		waitForRunTerminal(t, f.base, created.ID, accepted.RunID)
		assertReadOnlyOffer(t, model.lastOffered())
		for _, name := range sideEffectTools {
			if f.marked(name) {
				t.Fatalf("%s: %s ran", path.name, name)
			}
		}
	}
	// A scheduled prompt in the session (the real cron path).
	ok, text := f.backend.executeCronPromptCanonical(context.Background(), &CronTask{ID: "task", Name: "t", Prompt: "go", SessionID: created.ID, SelectedModel: &CronModelRef{CustomProviderID: "fixture", Model: "fixture-model"}}, created.CWD, &CronRunRecord{ID: "cron-run"})
	if !ok {
		t.Fatalf("cron run = %v %s", ok, text)
	}
	assertReadOnlyOffer(t, model.lastOffered())
	// Resuming a stopped run: TestReadOnlyRoleHoldsOnResume.
	for _, name := range sideEffectTools {
		if f.marked(name) {
			t.Fatalf("%s ran", name)
		}
	}
}

// A role that cannot be read refuses the run; a damaged snapshot runs as
// read-only.
func TestUnreadableRoleFailsClosed(t *testing.T) {
	model := newRoleModel("Write", "write_raw")
	f := newRoleFixture(t, model)
	f.addRole(t, resources.Role{ID: "writer", Name: "Writer", Prompt: "p", Enabled: true})
	created := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "writer"})
	path := f.store.TranscriptPath(created.ID)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	damaged := regexp.MustCompile(`"role":\{[^{}]*\}`).ReplaceAll(data, []byte(`"role":{"id":"writer","name":7}`))
	if string(damaged) == string(data) {
		t.Fatalf("no role in %s", data)
	}
	if err := os.WriteFile(path, damaged, 0o600); err != nil {
		t.Fatal(err)
	}
	// The role file beside the transcript is the copy that counts.
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "role.json"), []byte(`{"id":"writer","name":7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	f.run(t, created.ID, "damaged", wideOptions())
	assertReadOnlyOffer(t, model.lastOffered())
	if f.marked("Write") || f.marked("write_raw") {
		t.Fatal("a damaged role let the session write")
	}
	if view := getSession(t, f.base, created.ID); view.Role == nil || view.Role.Access != "readonly" {
		t.Fatalf("damaged view = %+v", view.Role)
	}

	// Metadata that cannot be read at all: the loaded session refuses runs.
	rt, err := f.backend.loadRuntimeByID(created.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer f.backend.releaseRuntime(rt)
	if err := os.WriteFile(path, []byte("not a transcript\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, status, err := f.backend.startCanonicalRunWith(context.Background(), rt, protocol.PromptRequest{ConversationID: created.ID, ClientRequestID: "broken", Prompt: "go", Options: wideOptions()}, nil)
	if err == nil || status < 400 {
		t.Fatalf("broken metadata run = %d %v", status, err)
	}
	if f.marked("Write") || f.marked("write_raw") {
		t.Fatal("a session with unreadable metadata wrote")
	}
}

// A corrupt role table does not lift roles from sessions, and the table
// recovers on the next write.
func TestCorruptRoleTable(t *testing.T) {
	model := newRoleModel("Write")
	f := newRoleFixture(t, model)
	f.addRole(t, readOnlyRole("reviewer"))
	created := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "reviewer"})
	rolesPath := f.rolesPath
	if err := os.WriteFile(rolesPath, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Revision uint64           `json:"revision"`
		Roles    []resources.Role `json:"roles"`
	}
	if code := doJSON(t, http.MethodGet, f.base+"/v1/roles", nil, &listed); code != http.StatusOK || len(listed.Roles) != 0 || listed.Roles == nil {
		t.Fatalf("corrupt list = %d %+v", code, listed)
	}
	status, _, raw := f.createSession(t, protocol.CreateSessionRequest{RoleID: "reviewer"})
	if status != http.StatusInternalServerError || strings.Contains(raw, rolesPath) || strings.Contains(raw, "garbage") {
		t.Fatalf("create on corrupt table = %d %s", status, raw)
	}
	f.run(t, created.ID, "still-read-only", wideOptions())
	assertReadOnlyOffer(t, model.lastOffered())
	if f.marked("Write") {
		t.Fatal("corrupt table let the session write")
	}
	var replaced struct {
		Revision uint64 `json:"revision"`
	}
	if code := doJSON(t, http.MethodPut, f.base+"/v1/roles", map[string]any{"roles": []resources.Role{readOnlyRole("reviewer")}, "baseRevision": 0}, &replaced); code != http.StatusOK || replaced.Revision < 1000 {
		t.Fatalf("rebuild = %d %+v", code, replaced)
	}
	if status, _, raw := f.createSession(t, protocol.CreateSessionRequest{RoleID: "reviewer"}); status != http.StatusCreated {
		t.Fatalf("create after rebuild = %d %s", status, raw)
	}
}

// Child sessions: a child may get a role of its own; the parent's role is not
// inherited; family and role notes both join the child's runs; role names do
// not enter the family note.
func TestChildSessionWithRole(t *testing.T) {
	model := newRoleModel()
	f := newRoleFixture(t, model)
	f.addRole(t, readOnlyRole("reviewer"))
	f.addRole(t, resources.Role{ID: "lead", Name: "Lead Secret Name", Prompt: "LEAD PROMPT", Enabled: true})
	parent := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "lead"})
	child := f.mustCreate(t, protocol.CreateSessionRequest{ParentSessionID: parent.ID, RoleID: "reviewer"})
	if child.ParentSessionID != parent.ID || child.Role == nil || child.Role.ID != "reviewer" || child.Depth != 1 {
		t.Fatalf("child = %+v %+v", child.SessionSummary, child.Role)
	}
	plainChild := f.mustCreate(t, protocol.CreateSessionRequest{ParentSessionID: parent.ID})
	if plainChild.Role != nil {
		t.Fatalf("child inherited %+v", plainChild.Role)
	}

	f.run(t, child.ID, "child-run", wideOptions())
	system := model.lastSystem()
	if !strings.Contains(system, "## Parent and child sessions") || !strings.Contains(system, testRolePrompt) || !strings.Contains(system, readOnlyRoleText) {
		t.Fatalf("child system = %q", system)
	}
	if strings.Contains(system, "LEAD PROMPT") || strings.Contains(system, "Lead Secret Name") {
		t.Fatalf("child sees the parent's role: %q", system)
	}
	assertReadOnlyOffer(t, model.lastOffered())
	// The read-only child's run still reports to its parent.
	waitUntil(t, "the child's report", func() bool {
		reports, err := f.store.PendingChildReports(parent.ID)
		return err == nil && slices.ContainsFunc(reports, func(r session.ChildReport) bool { return r.ChildID == child.ID })
	})

	f.run(t, parent.ID, "parent-run", nil)
	system = model.lastSystem()
	if !strings.Contains(system, "LEAD PROMPT") || strings.Contains(system, "Reviewer") || strings.Contains(system, testRolePrompt) {
		t.Fatalf("parent system = %q", system)
	}
}

func TestHealthAdvertisesSessionRoles(t *testing.T) {
	h := healthJSON(t, &Server{token: healthTestToken})
	capabilities, _ := h["capabilities"].(map[string]any)
	if jsonInt(t, capabilities["session_roles"], "capabilities.session_roles") != 1 {
		t.Fatalf("capabilities = %v", capabilities)
	}
}

func TestHealthAdvertisesRoleAvatarIcons(t *testing.T) {
	h := healthJSON(t, &Server{token: healthTestToken})
	capabilities, _ := h["capabilities"].(map[string]any)
	if jsonInt(t, capabilities["role_avatar_icons"], "capabilities.role_avatar_icons") != 1 {
		t.Fatalf("capabilities = %v", capabilities)
	}
}

func ptrTo[T any](v T) *T { return &v }
