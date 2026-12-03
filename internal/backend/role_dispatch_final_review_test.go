package backend

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/resources"
)

func TestRoleDispatchReplayAfterRoleDeletion(t *testing.T) {
	f := newDispatchFixture(t, newDispatchModel())
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	f.setNamed(t, parent.ID, "alpha")
	args := roleArgs("Review", startSessionInstructed, "alpha")
	first, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.roles.Delete("alpha", nil); err != nil {
		t.Fatal(err)
	}
	replayed, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, args)
	if err != nil {
		t.Fatal(err)
	}
	got := decodeStartResult(t, replayed)
	if got.Status != "already_started" || got.SessionID != decodeStartResult(t, first).SessionID || got.Role == nil || got.Role.ID != "alpha" {
		t.Fatalf("replayed = %+v, first = %s", got, first)
	}
	if children := childrenOf(t, f.store, parent.ID); len(children) != 1 {
		t.Fatalf("children after replay = %d", len(children))
	}
}

// Final review of 29df36e.

// POST /v1/sessions/{id}/close stops the active run just like
// POST .../runs/{run}/cancel (docs treat both as the user stopping a run for
// child_reports_held). Only cancel clears the named roles: after a close, a
// child report run that follows opens the other named role without asking.
func TestFinalReviewCloseEndsNamedRolesLikeStop(t *testing.T) {
	model := newDispatchModel(
		dispatchStep{marker: "please work", rounds: [][]string{
			{roleArgs("Alpha task", startSessionInstructed, "alpha")},
			{roleArgs("Wait here", startSessionSuggested, "")},
		}},
		dispatchStep{marker: "Alpha task", rounds: [][]string{{roleArgs("Beta task", startSessionInstructed, "beta")}}},
	)
	gate := make(chan struct{})
	model.childGate = gate
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions("alpha", "beta"))
	waitUntil(t, "the run to wait on a card", func() bool {
		_, asked := pendingPermission(f.backend, parent.ID)
		return asked
	})
	if _, ok := childWithRole(childrenOf(t, f.store, parent.ID), "alpha"); !ok {
		t.Fatal("alpha was not opened at once")
	}
	if named := f.namedRoles(t, parent.ID); !slices.Equal(named, []string{"beta"}) {
		t.Fatalf("named before the close = %v", named)
	}
	resp := postJSON(t, http.DefaultClient, f.base+"/v1/sessions/"+parent.ID+"/close", map[string]string{"conversation_id": parent.ID}, nil)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("close = %d", resp.StatusCode)
	}
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	close(gate)
	var request protocol.PermissionRequest
	var asked bool
	waitUntil(t, "the follow-up to ask or open beta", func() bool {
		request, asked = pendingPermission(f.backend, parent.ID)
		if asked {
			return true
		}
		_, opened := childWithRole(childrenOf(t, f.store, parent.ID), "beta")
		return opened
	})
	if asked {
		answerPermission(t, f.base, parent.ID, request.PermissionID, "reject", "")
	}
	settle(t, f.backend)
	if !asked {
		t.Fatalf("beta opened without asking after the user closed the session mid-run (named left: %v)", f.namedRoles(t, parent.ID))
	}
}

// The card shows a writable role; while it waits, the role's owner makes it
// read-only; the user then agrees. The child is opened from the card's
// snapshot, so it is writable although the role now says read-only. On a
// change that narrows the role the stricter side should win (refuse, or open
// read-only).
func TestFinalReviewCardRoleNarrowedBeforeApproval(t *testing.T) {
	model := newDispatchModel(dispatchStep{marker: "please work", rounds: [][]string{{roleArgs("Edit things", startSessionSuggested, "editor")}}})
	f := newDispatchFixture(t, model)
	f.addRole(t, resources.Role{ID: "editor", Name: "Editor", Prompt: "EDIT", Enabled: true})
	parent := createTestSession(t, f.base)
	f.start(t, parent.ID, "user-1", "please work", &protocol.RunOptions{ChildSessions: true, AgentRoles: true})
	var request protocol.PermissionRequest
	waitUntil(t, "the card", func() bool {
		var asked bool
		request, asked = pendingPermission(f.backend, parent.ID)
		return asked
	})
	if request.Detail == nil || request.Detail.Role == nil || request.Detail.Role.Access == resources.RoleAccessReadOnly {
		t.Fatalf("card role = %+v", request.Detail)
	}
	readonly := resources.RoleAccessReadOnly
	if _, err := f.roles.Patch("editor", resources.RolePatch{Access: &readonly}); err != nil {
		t.Fatal(err)
	}
	answerPermission(t, f.base, parent.ID, request.PermissionID, "allow_once", "")
	settle(t, f.backend)
	for _, child := range childrenOf(t, f.store, parent.ID) {
		if child.Role == nil || !child.Role.ReadOnly() {
			t.Fatalf("the role was made read-only before the user agreed; the child opened writable: %+v", child.Role)
		}
	}
}

// The card's snapshot carries a model that cannot be loaded when the user
// agrees: no child is left behind, the tool reports the failure, and the
// role's naming is used up by the answer.
func TestFinalReviewCardRoleModelUnavailableAtApproval(t *testing.T) {
	model := newDispatchModel(dispatchStep{marker: "please work", rounds: [][]string{{roleArgs("Broken", startSessionSuggested, "broken")}}})
	f := newDispatchFixture(t, model)
	f.addRole(t, resources.Role{ID: "broken", Name: "Broken", Prompt: "B", Enabled: true, Model: &resources.RoleModel{Provider: "p", Model: "broken-model"}})
	parent := createTestSession(t, f.base)
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions("broken"))
	var request protocol.PermissionRequest
	waitUntil(t, "the card", func() bool {
		var asked bool
		request, asked = pendingPermission(f.backend, parent.ID)
		return asked
	})
	answerPermission(t, f.base, parent.ID, request.PermissionID, "allow_once", "")
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	settle(t, f.backend)
	if children := childrenOf(t, f.store, parent.ID); len(children) != 0 {
		t.Fatalf("children = %+v", children)
	}
	results := model.startResults()
	if len(results) != 1 || !strings.Contains(results[0], "could not start the child session") {
		t.Fatalf("results = %q", results)
	}
	if named := f.namedRoles(t, parent.ID); len(named) != 0 {
		t.Fatalf("named after the answer = %v", named)
	}
}

// Direct start: the role is read before the naming is taken, so a role
// disabled before the call keeps its naming and the call fails clearly.
func TestFinalReviewDirectStartDisabledRoleKeepsNaming(t *testing.T) {
	f := newDispatchFixture(t, newDispatchModel())
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	f.setNamed(t, parent.ID, "alpha")
	disabled := false
	if _, err := f.roles.Patch("alpha", resources.RolePatch{Enabled: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.directStart(t, context.Background(), parent.ID, "call-1", nil, roleArgs("Alpha", startSessionInstructed, "alpha")); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("err = %v", err)
	}
	if named := f.namedRoles(t, parent.ID); !slices.Equal(named, []string{"alpha"}) {
		t.Fatalf("named = %v", named)
	}
	if children := childrenOf(t, f.store, parent.ID); len(children) != 0 {
		t.Fatalf("children = %d", len(children))
	}
}

// Without agent_roles a role argument is refused and leaves the naming alone;
// the retry without role follows the plain StartSession rules (a child
// report run asks), so the error gives no extra direct start.
func TestFinalReviewUnknownRoleRetryGetsNoDirectStart(t *testing.T) {
	f := newDispatchFixture(t, newDispatchModel())
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	f.setNamed(t, parent.ID, "alpha")
	old := &protocol.RunOptions{ChildSessions: true}
	ctx := withChildReportRun(context.Background(), nil)
	if _, err := f.directStart(t, ctx, parent.ID, "call-1", old, roleArgs("Alpha", startSessionInstructed, "alpha")); err == nil || !strings.Contains(err.Error(), `unknown argument "role"`) {
		t.Fatalf("err = %v", err)
	}
	if _, err := f.directStart(t, ctx, parent.ID, "call-2", old, roleArgs("Alpha", startSessionInstructed, "")); err == nil || !strings.Contains(err.Error(), "interactive approval") {
		t.Fatalf("retry without role = %v", err)
	}
	if named := f.namedRoles(t, parent.ID); !slices.Equal(named, []string{"alpha"}) {
		t.Fatalf("named = %v", named)
	}
	if children := childrenOf(t, f.store, parent.ID); len(children) != 0 {
		t.Fatalf("children = %d", len(children))
	}
}

// Two cards for the same named role wait at once (parallel calls). Answering
// one uses the naming up; the other still needs its own answer and opens only
// on it.
func TestFinalReviewTwoCardsSameRole(t *testing.T) {
	model := newDispatchModel(dispatchStep{marker: "please work", rounds: [][]string{{
		roleArgs("Beta one", startSessionSuggested, "beta"), roleArgs("Beta two", startSessionSuggested, "beta"),
	}}})
	f := newDispatchFixture(t, model)
	f.addRoles(t)
	parent := createTestSession(t, f.base)
	accepted := f.start(t, parent.ID, "user-1", "please work", dispatchOptions("beta"))
	var cards []protocol.PermissionRequest
	waitUntil(t, "two cards", func() bool {
		cards = pendingPermissions(f.backend, parent.ID)
		return len(cards) == 2
	})
	answerPermission(t, f.base, parent.ID, cards[0].PermissionID, "reject", "")
	waitUntil(t, "the naming to be used up", func() bool { return len(f.namedRoles(t, parent.ID)) == 0 })
	if children := childrenOf(t, f.store, parent.ID); len(children) != 0 {
		t.Fatalf("children before the second answer = %d", len(children))
	}
	answerPermission(t, f.base, parent.ID, cards[1].PermissionID, "allow_once", "")
	waitForRunTerminal(t, f.base, parent.ID, accepted.RunID)
	settle(t, f.backend)
	if children := childrenOf(t, f.store, parent.ID); len(children) != 1 {
		t.Fatalf("children = %d", len(children))
	}
}

func pendingPermissions(s *Server, id string) []protocol.PermissionRequest {
	rt, err := s.loadRuntimeByID(id)
	if err != nil {
		return nil
	}
	defer s.releaseRuntime(rt)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	var out []protocol.PermissionRequest
	for _, p := range rt.permissions {
		out = append(out, p.request)
	}
	return out
}
