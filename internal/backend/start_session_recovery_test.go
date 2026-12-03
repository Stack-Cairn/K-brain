package backend

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// A user run in a family session (no references) denies ReadConversation and
// bash. The child is deleted afterwards, so the session has no family and no
// ReadConversation. The wake run must still not get bash: the template's
// ReadConversation policy now names an unknown tool, normalization answers
// 400, and startWakeRun falls back to session defaults, dropping every other
// restriction of the user run with it.
func TestWakeAfterChildDeletedKeepsUserToolDeny(t *testing.T) {
	model := &toolListModel{}
	backend, _, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	child := mustCreateChild(t, base, parent.ID)
	startRunWithOptions(t, base, parent.ID, "user-run", &protocol.RunOptions{
		Tools: &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "deny", "bash": "deny"}},
	})
	waitForRun(t, base, parent.ID, 0)
	first := model.calls()
	if len(first) != 1 || slices.Contains(first[0], "bash") {
		t.Fatalf("user run tools = %v", first)
	}
	if code := doJSON(t, http.MethodDelete, base+"/v1/sessions/"+child.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("delete child = %d", code)
	}
	rt, err := backend.loadRuntimeByID(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.releaseRuntime(rt)
	backend.queueWake(rt, "background task finished")
	waitUntil(t, "wake run reaches the model", func() bool { return len(model.calls()) >= 2 })
	waitForRun(t, base, parent.ID, 0)
	if wakeTools := model.calls()[1]; slices.Contains(wakeTools, "bash") {
		t.Fatalf("wake run after the family went away is offered bash the user run denied: %v", wakeTools)
	}
}

// The session is a family session when the wake run's options are decided,
// and the child is deleted before they are normalized. Only the
// ReadConversation entry is dropped; the bash deny stays.
func TestWakeRunKeepsUserToolDenyWhenChildDeletedBeforeStart(t *testing.T) {
	model := &toolListModel{}
	backend, _, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	child := mustCreateChild(t, base, parent.ID)
	template := wakeTemplate{options: &protocol.RunOptions{
		Tools: &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "deny", "bash": "deny"}},
	}}
	options := backend.wakeRunOptions(parent.ID, template)
	if options == nil || options.Tools == nil || options.Tools.Policies[tools.ReadConversationToolName] != "deny" {
		t.Fatalf("wake options in a family session = %+v", options)
	}
	if code := doJSON(t, http.MethodDelete, base+"/v1/sessions/"+child.ID, nil, nil); code != http.StatusOK {
		t.Fatalf("delete child = %d", code)
	}
	rt, err := backend.loadRuntimeByID(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.releaseRuntime(rt)
	ctx := context.WithValue(context.Background(), wakeRunKey{}, true)
	in := protocol.PromptRequest{ConversationID: parent.ID, ClientRequestID: "wake-test", Prompt: "background task finished", Options: options}
	if status, err := backend.startWakeCanonicalRun(ctx, rt, in); err != nil {
		t.Fatalf("wake run = %d, %v", status, err)
	}
	waitForRun(t, base, parent.ID, 0)
	calls := model.calls()
	if len(calls) != 1 || slices.Contains(calls[0], "bash") {
		t.Fatalf("wake run tools = %v", calls)
	}
	if options.Tools.Policies[tools.ReadConversationToolName] != "deny" {
		t.Fatal("the retry modified the caller's options")
	}
}

// Remembered options that fail for any reason but a missing tool are not
// replaced by session defaults: the wake run is refused instead.
func TestWakeRunRefusedRatherThanWidened(t *testing.T) {
	model := &toolListModel{}
	backend, _, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	rt, err := backend.loadRuntimeByID(parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer backend.releaseRuntime(rt)
	options := &protocol.RunOptions{
		WorkspaceRoots: []protocol.WorkspaceRoot{{Path: filepath.Join(t.TempDir(), "gone"), Access: "read"}},
		Tools:          &protocol.ToolSelection{Policies: map[string]string{"bash": "deny"}},
	}
	ctx := context.WithValue(context.Background(), wakeRunKey{}, true)
	in := protocol.PromptRequest{ConversationID: parent.ID, ClientRequestID: "wake-test", Prompt: "background task finished", Options: options}
	if status, err := backend.startWakeCanonicalRun(ctx, rt, in); err == nil || status != http.StatusBadRequest {
		t.Fatalf("wake run with a removed workspace root = %d, %v", status, err)
	}
	if calls := model.calls(); len(calls) != 0 {
		t.Fatalf("a refused wake run reached the model: %v", calls)
	}
}

// Backend A has written a model-opened child (delegation running) and is about
// to start its delegated run: the child is in A's startingChildren, no run
// lease exists yet. Backend B on the same data directory is opened by a client
// in that window. B must not rewrite the delegation as interrupted: A's run
// then completes and FinishDelegation, which only settles "running", leaves
// "interrupted" on disk for a run that finished normally.
func TestOtherBackendDoesNotInterruptChildBeingStarted(t *testing.T) {
	dir := t.TempDir()
	open := func() *session.Store {
		store, err := session.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		return store
	}
	serve := func(store *session.Store, client ai.Client) (*Server, string) {
		backend, err := New(Options{Store: store, EventDir: t.TempDir(), MemoryRoot: t.TempDir(), Factory: func(_ context.Context, _ string, m protocol.ModelRef) (*agent.Agent, error) {
			return agent.New(client, m.Model, 1024, "system"), nil
		}})
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(backend)
		t.Cleanup(func() { backend.Close(); server.Close() })
		return backend, server.URL
	}
	storeA := open()
	backendA, baseA := serve(storeA, &scriptedClient{response: "ok"})
	parent := createTestSession(t, baseA)

	// createAndStartChild in A, up to CreateChildWith.
	childID, err := storeA.CreateChildWith(parent.ID, session.OriginModel, "", "fixture-model", "fixture", func(meta *session.Meta) {
		meta.Title = "t"
		backendA.startingChildren.Store(meta.ID, true)
		meta.Delegation = &session.Delegation{Brief: startSessionTask + "t", Initiation: startSessionInstructed, ParentRunID: "run-x",
			ClientRequestID: delegatedRequestID(meta.ID), State: session.DelegationRunning}
	})
	if err != nil {
		t.Fatal(err)
	}

	// B starts and a client lists its sessions.
	_, baseB := serve(open(), &scriptedClient{response: "ok"})
	var page protocol.SessionPage
	getJSON(t, baseB+"/v1/sessions", &page)

	// A goes on: the delegated run starts and ends normally.
	if _, err := backendA.startDelegatedRun(childID, startSessionTask+"t", protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}, protocol.RunOptions{}, protocol.PromptRequest{}); err != nil {
		t.Fatal(err)
	}
	backendA.startingChildren.Delete(childID)
	if got := terminalOf(t, waitForRun(t, baseA, childID, 0)); got != protocol.EventRunCompleted {
		t.Fatalf("delegated run ended with %s", got)
	}
	meta, err := storeA.Meta(childID)
	if err != nil {
		t.Fatal(err)
	}
	// Reported: the run's end queued its report for the parent.
	if meta.Delegation == nil || meta.Delegation.State != session.DelegationReported {
		t.Fatalf("delegated run completed, stored delegation = %+v (another backend rewrote it while A was starting the run)", meta.Delegation)
	}
}

// withRunState used to read active_run before it looked at startingChildren.
// createAndStartChild may start the delegated run and drop the child from
// startingChildren between the two reads; the summary then says interrupted
// for a child whose delegated run is running. This reproduces that order by
// running the two steps around the start.
func TestSummaryDuringDelegatedStartIsNotInterrupted(t *testing.T) {
	model := newStartSessionModel()
	model.childGate = make(chan struct{})
	backend, store, base := childSessionFixture(t, model)
	parent := createTestSession(t, base)
	childID, err := store.CreateChildWith(parent.ID, session.OriginModel, "", "fixture-model", "fixture", func(meta *session.Meta) {
		meta.Title = "t"
		backend.startingChildren.Store(meta.ID, true)
		meta.Delegation = &session.Delegation{Brief: startSessionTask + "t", Initiation: startSessionInstructed, ParentRunID: "run-x",
			ClientRequestID: delegatedRequestID(meta.ID), State: session.DelegationRunning}
	})
	if err != nil {
		t.Fatal(err)
	}
	meta, err := store.Meta(childID)
	if err != nil {
		t.Fatal(err)
	}
	// A list reader, first half of withRunState: no run yet.
	out := backend.sessionSummary(meta, 1)
	out.ActiveRun = backend.loadedActiveRun(childID)
	// createAndStartChild meanwhile.
	if _, err := backend.startDelegatedRun(childID, startSessionTask+"t", protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}, protocol.RunOptions{}, protocol.PromptRequest{}); err != nil {
		t.Fatal(err)
	}
	backend.startingChildren.Delete(childID)
	defer func() {
		close(model.childGate)
		waitForRun(t, base, childID, 0)
	}()
	// The reader's second half.
	got := backend.withDelegationState(out)
	if active := backend.loadedActiveRun(childID); active != nil && got.Delegation != nil && got.Delegation.State == session.DelegationInterrupted {
		t.Fatalf("summary says interrupted while the delegated run %s is running", active.RunID)
	}
}
