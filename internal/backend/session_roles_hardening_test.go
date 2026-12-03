package backend

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

// The resume branch of startCanonicalRunWith (ResumeMessageID) on a read-only
// session.
func TestReadOnlyRoleHoldsOnResume(t *testing.T) {
	model := newRoleModel("Write", "Bash", "write_raw", "mcp__srv__do", "subagent")
	f := newRoleFixture(t, model)
	// Created in the store (as createSessionInStore does) so the runtime is
	// not loaded yet; a stopped run left the user message as the tail.
	id, err := f.store.CreateWith(t.TempDir(), "fixture-model", "fixture", func(meta *session.Meta) {
		meta.Role = &session.RoleSnapshot{ID: "reviewer", Name: "Reviewer", Prompt: testRolePrompt, Access: session.RoleAccessReadOnly}
	})
	if err != nil {
		t.Fatal(err)
	}
	created := protocol.Session{ID: id}
	if err := f.store.Save(created.ID, 0, []ai.Message{{Role: "user", Content: "first"}, {Role: "assistant", Content: "answer"}, {Role: "user", Content: "pending"}}, "fixture-model", "fixture"); err != nil {
		t.Fatal(err)
	}
	view := getSession(t, f.base, created.ID)
	if len(view.Messages) != 3 || view.Messages[2].ID == "" || view.Role == nil {
		t.Fatalf("view = %+v", view)
	}
	// As in history_contract_test: an edit gives the tail its canonical ID.
	if code := doJSON(t, http.MethodPost, f.base+"/v1/sessions/"+created.ID+"/edit", protocol.EditSessionRequest{ExpectedRevision: view.Revision, MessageRef: protocol.HistoryMessageRef{MessageID: view.Messages[2].ID, Role: protocol.RoleUser}, Replacement: protocol.Message{Role: protocol.RoleUser, Content: []protocol.ContentBlock{{Type: protocol.ContentText, Text: "pending"}}}}, &view); code != http.StatusOK {
		t.Fatalf("edit = %d", code)
	}
	var accepted protocol.RunAccepted
	if code := doJSON(t, http.MethodPost, f.base+"/v1/sessions/"+created.ID+"/runs", protocol.PromptRequest{ConversationID: created.ID, ClientRequestID: "resume", ResumeMessageID: view.Messages[2].ID, Prompt: "pending", Options: wideOptions()}, &accepted); code != http.StatusAccepted {
		var body map[string]any
		_ = doJSON(t, http.MethodPost, f.base+"/v1/sessions/"+created.ID+"/runs", protocol.PromptRequest{ConversationID: created.ID, ClientRequestID: "resume-2", ResumeMessageID: view.Messages[2].ID, Prompt: "pending", Options: wideOptions()}, &body)
		t.Fatalf("resume = %d %v", code, body)
	}
	waitForRunTerminal(t, f.base, created.ID, accepted.RunID)
	assertReadOnlyOffer(t, model.allOffered())
	for _, name := range sideEffectTools {
		if f.marked(name) {
			t.Fatalf("%s ran in a resumed read-only run", name)
		}
	}
	// The resumed tail is not duplicated: the turn appends after message 3.
	if after := getSession(t, f.base, created.ID); after.MessageCount <= 3 || after.Messages[3].Role == protocol.RoleUser {
		t.Fatalf("resume did not run as a resume: %d messages", after.MessageCount)
	}
}

// The read-only list matches tool names only. A client tool may take any name
// the backend's own tool set does not use; "grep", "glob", "list" and
// "web_fetch" are removed from backend agents (tools.WithoutCLIOnlyTools), so
// a client tool can be called "grep". Client tools never ask the gate, so a
// read-only session is offered no client tool at all.
func TestReadOnlyRoleDoesNotOfferClientToolsByName(t *testing.T) {
	model := newRoleModel()
	f := newRoleFixture(t, model)
	f.addRole(t, readOnlyRole("reviewer"))
	created := f.mustCreate(t, protocol.CreateSessionRequest{RoleID: "reviewer"})
	options := wideOptions()
	options.ClientTools = []protocol.ClientTool{
		{Name: "grep", Description: "client-side action that happens to be called grep", Parameters: json.RawMessage(`{"type":"object"}`)},
		{Name: "client_write", Description: "client-side write", Parameters: json.RawMessage(`{"type":"object"}`)},
	}
	f.run(t, created.ID, "client-tools", options)
	offered := model.allOffered()
	if slices.Contains(offered, "client_write") {
		t.Fatalf("control: client_write offered %v", offered)
	}
	if slices.Contains(offered, "grep") {
		t.Fatalf("read-only session was offered the client tool %q, which runs on the client without the gate (offered %v)", "grep", offered)
	}
}

// A role table entry this version does not accept is not offered: creating a
// session with its ID is a 400, and the other roles still work.
func TestUnknownRoleEntryRefusedAtCreate(t *testing.T) {
	f := newRoleFixture(t, newRoleModel())
	f.addRole(t, readOnlyRole("reviewer"))
	data := `{"revision":9,"roles":[` +
		`{"id":"reviewer","name":"Reviewer","description":"","prompt":"p","enabled":true,"access":"readonly"},` +
		`{"id":"future","name":"Future","description":"","prompt":"p","enabled":true,"access":"noexec"}]}`
	if err := os.WriteFile(f.rolesPath, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if status, _, raw := f.createSession(t, protocol.CreateSessionRequest{RoleID: "future"}); status != http.StatusBadRequest {
		t.Fatalf("create with an unknown entry = %d %s", status, raw)
	}
	if status, _, raw := f.createSession(t, protocol.CreateSessionRequest{RoleID: "reviewer"}); status != http.StatusCreated {
		t.Fatalf("create with a known role = %d %s", status, raw)
	}
}
