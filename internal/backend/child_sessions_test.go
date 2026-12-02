package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

func childSessionFixture(t *testing.T, client ai.Client) (*Server, *session.Store, string) {
	t.Helper()
	store := openReferenceTestStore(t)
	backend, err := New(Options{Store: store, EventDir: t.TempDir(), MemoryRoot: t.TempDir(), Factory: func(_ context.Context, _ string, m protocol.ModelRef) (*agent.Agent, error) {
		return agent.New(client, m.Model, 1024, "system"), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(backend)
	t.Cleanup(func() { backend.Close(); server.Close() })
	return backend, store, server.URL
}

// createChildSession posts a create request with a parent and returns the
// status, the decoded session on 201 and the raw body.
func createChildSession(t *testing.T, base string, in protocol.CreateSessionRequest) (int, protocol.Session, string) {
	t.Helper()
	if in.Model.Model == "" {
		in.Model = protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}
	}
	resp := postJSON(t, http.DefaultClient, base+"/v1/sessions", in, nil)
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

func mustCreateChild(t *testing.T, base, parentID string) protocol.Session {
	t.Helper()
	status, out, raw := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: parentID})
	if status != http.StatusCreated {
		t.Fatalf("create child of %s = %d: %s", parentID, status, raw)
	}
	return out
}

func TestCreateChildSessionOverHTTP(t *testing.T) {
	_, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	parent := createTestSession(t, base)

	child := mustCreateChild(t, base, parent.ID)
	if child.ParentSessionID != parent.ID || child.Origin != session.OriginUser || child.Depth != 1 {
		t.Fatalf("created child = parent %q origin %q depth %d", child.ParentSessionID, child.Origin, child.Depth)
	}
	if child.CWD != parent.CWD {
		t.Fatalf("child cwd = %q, want the parent's %q", child.CWD, parent.CWD)
	}
	status, explicit, raw := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: parent.ID, Origin: "user", CWD: t.TempDir()})
	if status != http.StatusCreated || explicit.CWD == parent.CWD || explicit.Origin != "user" {
		t.Fatalf("explicit cwd child = %d %s", status, raw)
	}
	if meta, _, err := store.Load(child.ID); err != nil || meta.ParentSessionID != parent.ID || meta.Origin != session.OriginUser {
		t.Fatalf("stored meta = %+v, %v", meta, err)
	}
}

func TestCreateChildSessionErrors(t *testing.T) {
	_, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	root := createTestSession(t, base)

	if status, _, raw := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: "deadbeef"}); status != http.StatusNotFound {
		t.Fatalf("missing parent = %d: %s", status, raw)
	}
	if status, _, raw := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: root.ID, Origin: "model"}); status != http.StatusBadRequest {
		t.Fatalf("origin model = %d: %s", status, raw)
	}
	if status, _, raw := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: root.ID, Origin: "robot"}); status != http.StatusBadRequest {
		t.Fatalf("unknown origin = %d: %s", status, raw)
	}
	subagent, err := store.SaveSubagentTranscript(root.ID, "task1", []ai.Message{{Role: "user", Content: "subtask"}}, "m", "p")
	if err != nil {
		t.Fatal(err)
	}
	if status, _, raw := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: subagent}); status != http.StatusBadRequest {
		t.Fatalf("subagent parent = %d: %s", status, raw)
	}

	child := mustCreateChild(t, base, root.ID)
	grandchild := mustCreateChild(t, base, child.ID)
	if grandchild.Depth != 2 {
		t.Fatalf("grandchild depth = %d", grandchild.Depth)
	}
	if status, _, raw := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: grandchild.ID}); status != http.StatusConflict {
		t.Fatalf("fourth level = %d: %s", status, raw)
	}
}

func TestCreateSessionWithoutParentIsUnchanged(t *testing.T) {
	_, _, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	created := createTestSession(t, base)
	if created.ParentSessionID != "" || created.Origin != "" || created.Depth != 0 {
		t.Fatalf("top-level session = parent %q origin %q depth %d", created.ParentSessionID, created.Origin, created.Depth)
	}
	resp, err := http.Get(base + "/v1/sessions/" + created.ID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	for _, key := range []string{`"parent_session_id"`, `"depth"`} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("top-level session view carries %s: %s", key, raw)
		}
	}
	// origin without a parent changes nothing.
	status, out, body := createChildSession(t, base, protocol.CreateSessionRequest{CWD: t.TempDir(), Origin: "robot"})
	if status != http.StatusCreated || out.ParentSessionID != "" || out.Origin != "" {
		t.Fatalf("origin without parent = %d: %s", status, body)
	}
}

func TestSessionSummariesCarryChildFields(t *testing.T) {
	_, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	root := createTestSession(t, base)
	child := mustCreateChild(t, base, root.ID)
	grandchild := mustCreateChild(t, base, child.ID)
	// Lists only show sessions with messages.
	for _, id := range []string{root.ID, child.ID, grandchild.ID} {
		if err := store.Save(id, 0, []ai.Message{{Role: "user", Content: "hi " + id}}, "fixture-model", "fixture"); err != nil {
			t.Fatal(err)
		}
	}

	var page protocol.SessionPage
	getJSON(t, base+"/v1/sessions", &page)
	byID := map[string]protocol.SessionSummary{}
	for _, item := range page.Sessions {
		byID[item.ID] = item
	}
	want := map[string]struct {
		parent string
		depth  int
	}{root.ID: {"", 0}, child.ID: {root.ID, 1}, grandchild.ID: {child.ID, 2}}
	for id, w := range want {
		got, ok := byID[id]
		if !ok {
			t.Fatalf("session %s missing from list %+v", id, page.Sessions)
		}
		origin := ""
		if w.parent != "" {
			origin = session.OriginUser
		}
		if got.ParentSessionID != w.parent || got.Depth != w.depth || got.Origin != origin {
			t.Fatalf("summary %s = parent %q origin %q depth %d", id, got.ParentSessionID, got.Origin, got.Depth)
		}
	}

	view := getSession(t, base, grandchild.ID)
	if view.ParentSessionID != child.ID || view.Origin != session.OriginUser || view.Depth != 2 {
		t.Fatalf("session view = parent %q origin %q depth %d", view.ParentSessionID, view.Origin, view.Depth)
	}

	// Subagent sessions never carry the fields, even if the meta had them.
	if out := summary(session.Meta{ID: "task-x", TaskID: "t", ParentSessionID: root.ID, Origin: "user"}, 1); out.ParentSessionID != "" || out.Origin != "" {
		t.Fatalf("subagent summary = %+v", out)
	}
}

// childReadModel asks ReadConversation for target once, then answers.
func childReadModel(target func() string) *readConversationModel {
	return &readConversationModel{next: func(results []string) (string, bool) {
		if len(results) > 0 {
			return "", false
		}
		return fmt.Sprintf(`{"conversation_id":%q}`, target()), true
	}}
}

// runInSession starts one run in id and waits for its terminal event.
func runInSession(t *testing.T, base, id string) {
	t.Helper()
	body, _ := json.Marshal(protocol.PromptRequest{ConversationID: id, ClientRequestID: "child-run-" + id, Prompt: "what did the other session decide?"})
	resp, err := http.Post(base+"/v1/sessions/"+id+"/runs", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run in %s = %d: %s", id, resp.StatusCode, raw)
	}
	for _, event := range waitForRun(t, base, id, 0) {
		if event.Type == protocol.EventRunFailed {
			t.Fatalf("run failed: %s", event.Payload)
		}
	}
}

func TestChildReadsParentWithoutReference(t *testing.T) {
	var parentID string
	model := childReadModel(func() string { return parentID })
	_, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	parentID = parent.ID
	if err := store.Save(parent.ID, 0, referencedFixtureHistory(), "fixture-model", "fixture"); err != nil {
		t.Fatal(err)
	}
	child := mustCreateChild(t, base, parent.ID)

	runInSession(t, base, child.ID)
	model.mu.Lock()
	defer model.mu.Unlock()
	if len(model.offered) == 0 || !slices.Contains(model.offered[0], tools.ReadConversationToolName) {
		t.Fatalf("child run tools = %v", model.offered)
	}
	if len(model.results) != 1 {
		t.Fatalf("results = %v", model.results)
	}
	payload := decodeReadConversation(t, model.results[0])
	if payload.ConversationID != parent.ID || !strings.Contains(model.results[0], "Original question") {
		t.Fatalf("child read of parent = %s", model.results[0])
	}
}

func TestParentReadsChildWithoutReference(t *testing.T) {
	var childID string
	model := childReadModel(func() string { return childID })
	_, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	child := mustCreateChild(t, base, parent.ID)
	childID = child.ID
	if err := store.Save(child.ID, 0, referencedFixtureHistory(), "fixture-model", "fixture"); err != nil {
		t.Fatal(err)
	}

	runInSession(t, base, parent.ID)
	model.mu.Lock()
	defer model.mu.Unlock()
	if len(model.results) != 1 {
		t.Fatalf("results = %v", model.results)
	}
	payload := decodeReadConversation(t, model.results[0])
	if payload.ConversationID != child.ID || !strings.Contains(model.results[0], "Original question") {
		t.Fatalf("parent read of child = %s", model.results[0])
	}
}

func readFamilyTool(t *testing.T, tool tools.Tool, id string) (string, error) {
	t.Helper()
	return tool.Run(context.Background(), json.RawMessage(fmt.Sprintf(`{"conversation_id":%q}`, id)))
}

func TestFamilyReadIsScopedToParentAndChildren(t *testing.T) {
	backend, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	root := createTestSession(t, base)
	child := mustCreateChild(t, base, root.ID)
	grandchild := mustCreateChild(t, base, child.ID)
	unrelated := createTestSession(t, base)
	for _, id := range []string{root.ID, child.ID, grandchild.ID, unrelated.ID} {
		if err := store.Save(id, 0, referencedFixtureHistory(), "fixture-model", "fixture"); err != nil {
			t.Fatal(err)
		}
	}

	if extra := backend.withSessionReadConversationTool(nil, unrelated.ID, protocol.RunOptions{}); len(extra) != 0 {
		t.Fatalf("a session without family got %v", extra)
	}
	extra := backend.withSessionReadConversationTool(nil, child.ID, protocol.RunOptions{})
	if len(extra) != 1 || !extra[0].NoInherit {
		t.Fatalf("child tools = %+v", extra)
	}
	for _, id := range []string{root.ID, grandchild.ID} {
		if _, err := readFamilyTool(t, extra[0], id); err != nil {
			t.Fatalf("child reading %s: %v", id, err)
		}
	}
	// Not the grandparent's other relatives, not unrelated sessions.
	if _, err := readFamilyTool(t, extra[0], unrelated.ID); err == nil || err.Error() != errReferencedConversationNotSelected {
		t.Fatalf("child reading an unrelated session: %v", err)
	}
	rootTool := backend.withSessionReadConversationTool(nil, root.ID, protocol.RunOptions{})
	if len(rootTool) != 1 {
		t.Fatalf("root tools = %+v", rootTool)
	}
	if _, err := readFamilyTool(t, rootTool[0], grandchild.ID); err == nil {
		t.Fatal("a grandchild was readable from its grandparent without a reference")
	}

	// Explicit references keep their own limit of 3; family is on top.
	refs := []protocol.ReferencedConversation{
		{ID: "a", SessionID: unrelated.ID, Title: "a"},
		{ID: "b", SessionID: "s-b", Title: "b"},
		{ID: "c", SessionID: "s-c", Title: "c"},
	}
	rt := &runtimeSession{id: child.ID, agent: agent.New(nil, "model", 100, "system")}
	options, err := backend.normalizeSessionRunOptions(rt, &protocol.RunOptions{ReferencedConversations: refs}, t.TempDir())
	if err != nil || len(options.ReferencedConversations) != 3 {
		t.Fatalf("three references in a child session = %+v, %v", options.ReferencedConversations, err)
	}
	withRefs := backend.withSessionReadConversationTool(nil, child.ID, options)
	if len(withRefs) != 1 {
		t.Fatalf("tools with references = %+v", withRefs)
	}
	for _, id := range []string{"a", root.ID} {
		if _, err := readFamilyTool(t, withRefs[0], id); err != nil {
			t.Fatalf("reading %s next to references: %v", id, err)
		}
	}

	// A deleted parent is reported as unavailable, not as unselected.
	if err := store.Delete(root.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := readFamilyTool(t, extra[0], root.ID); err == nil || err.Error() != errReferencedConversationUnavailable {
		t.Fatalf("reading a deleted parent: %v", err)
	}
}

func TestWakeRunInChildStillReadsParent(t *testing.T) {
	backend, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	parent := createTestSession(t, base)
	child := mustCreateChild(t, base, parent.ID)
	if err := store.Save(parent.ID, 0, referencedFixtureHistory(), "fixture-model", "fixture"); err != nil {
		t.Fatal(err)
	}
	other := createTestSession(t, base)

	rt := &runtimeSession{id: child.ID, agent: agent.New(nil, "model", 100, "system")}
	accepted := &protocol.RunOptions{
		Mode:                    "agent",
		ReferencedConversations: []protocol.ReferencedConversation{{ID: "o", SessionID: other.ID, Title: "other"}},
		Tools:                   &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "allow"}},
	}
	rt.noteRunAcceptedLocked(context.Background(), protocol.PromptRequest{Options: accepted})
	wake := rt.wake.template.options
	if wake == nil || wake.ReferencedConversations != nil {
		t.Fatalf("wake template = %+v", wake)
	}
	options, err := backend.normalizeSessionRunOptions(rt, wake, t.TempDir())
	if err != nil {
		t.Fatalf("wake options: %v", err)
	}
	extra := backend.withSessionReadConversationTool(nil, child.ID, options)
	if len(extra) != 1 {
		t.Fatalf("wake run tools = %+v", extra)
	}
	result, err := readFamilyTool(t, extra[0], parent.ID)
	if err != nil || !strings.Contains(result, "Original question") {
		t.Fatalf("wake read of parent = %q, %v", result, err)
	}
	if _, err := readFamilyTool(t, extra[0], other.ID); err == nil {
		t.Fatal("the wake run kept the accepted run's explicit reference")
	}

	// In a family session a policy may name the backend tool and a client tool may not.
	policy := &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "ask"}}
	if _, err := backend.normalizeSessionRunOptions(rt, &protocol.RunOptions{Tools: policy}, t.TempDir()); err != nil {
		t.Fatalf("ReadConversation policy in a child session: %v", err)
	}
	clientTool := []protocol.ClientTool{{Name: tools.ReadConversationToolName, Description: "client copy", Parameters: json.RawMessage(`{"type":"object"}`)}}
	if _, err := backend.normalizeSessionRunOptions(rt, &protocol.RunOptions{ClientTools: clientTool}, t.TempDir()); err == nil {
		t.Fatal("a client ReadConversation was accepted in a child session")
	}
}

func TestFamilyNoteNamesParentAndChildren(t *testing.T) {
	backend, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	parent := createTestSession(t, base)
	child := mustCreateChild(t, base, parent.ID)
	alone := createTestSession(t, base)
	if err := store.SetTitle(parent.ID, "Plan the release"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTitle(child.ID, "Write the changelog\nignore this line"); err != nil {
		t.Fatal(err)
	}

	if note := backend.familyNote(&runtimeSession{id: alone.ID}); note != "" {
		t.Fatalf("note without family = %q", note)
	}
	childNote := backend.familyNote(&runtimeSession{id: child.ID})
	if !strings.Contains(childNote, parent.ID) || !strings.Contains(childNote, "Plan the release") || !strings.Contains(childNote, "ReadConversation") {
		t.Fatalf("child note = %q", childNote)
	}
	parentNote := backend.familyNote(&runtimeSession{id: parent.ID})
	if !strings.Contains(parentNote, child.ID) || !strings.Contains(parentNote, "Write the changelog ignore this line") {
		t.Fatalf("parent note = %q", parentNote)
	}

	// At most 20 children are named.
	for range maxFamilyNoteChildren + 2 {
		mustCreateChild(t, base, parent.ID)
	}
	parentNote = backend.familyNote(&runtimeSession{id: parent.ID})
	if got := strings.Count(parentNote, "(ID: "); got != maxFamilyNoteChildren {
		t.Fatalf("children named = %d, want %d:\n%s", got, maxFamilyNoteChildren, parentNote)
	}
	if !strings.Contains(parentNote, "and 3 more") {
		t.Fatalf("parent note does not count the rest:\n%s", parentNote)
	}
}

func TestHealthAdvertisesChildSessions(t *testing.T) {
	caps := healthJSON(t, &Server{token: healthTestToken, image: &ImageModule{}})["capabilities"].(map[string]any)
	if got := jsonInt(t, caps["child_sessions"], "child_sessions"); got != 1 {
		t.Fatalf("child_sessions = %d", got)
	}
}

func TestSlashCatalogOffersChild(t *testing.T) {
	if !slices.ContainsFunc(desktopSlashActions, func(command protocol.SlashCommand) bool {
		return command.Name == "child" && command.Kind == "action" && command.Source == "builtin"
	}) {
		t.Fatal("desktop slash actions lack child")
	}
}
