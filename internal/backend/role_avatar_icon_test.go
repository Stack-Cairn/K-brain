package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/resources"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

// iconBackend is a backend over fixed session and role directories, so a test
// can close it and open another over the same files, as a restart does.
type iconBackend struct {
	backend *Server
	store   *session.Store
	roles   *resources.RoleStore
	server  *httptest.Server
	base    string
}

func openIconBackend(t *testing.T, sessionsRoot, rolesRoot string, model *roleModel) *iconBackend {
	t.Helper()
	store, err := session.Open(sessionsRoot)
	if err != nil {
		t.Fatal(err)
	}
	roles, err := resources.OpenRoles(rolesRoot)
	if err != nil {
		t.Fatal(err)
	}
	backend, err := New(Options{Store: store, EventDir: t.TempDir(), MemoryRoot: t.TempDir(), Roles: roles, Factory: func(_ context.Context, _ string, m protocol.ModelRef) (*agent.Agent, error) {
		ag := agent.New(model, m.Model, 1024, "system", agent.WithSystemPromptResolver(func() (string, error) { return "system", nil }))
		ag.ModelName, ag.Provider = m.Model, m.Provider
		return ag, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(backend)
	b := &iconBackend{backend: backend, store: store, roles: roles, server: server, base: server.URL}
	t.Cleanup(b.close)
	return b
}

func (b *iconBackend) close() {
	if b.server == nil {
		return
	}
	b.backend.Close()
	b.server.Close()
	_ = b.roles.Close()
	_ = b.store.Close()
	b.server = nil
}

func rawRequest(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func listedRole(t *testing.T, base, id string) (resources.Role, bool) {
	t.Helper()
	var listed struct {
		Roles []resources.Role `json:"roles"`
	}
	if code := doJSON(t, http.MethodGet, base+"/v1/roles", nil, &listed); code != http.StatusOK {
		t.Fatalf("list roles = %d", code)
	}
	i := slices.IndexFunc(listed.Roles, func(r resources.Role) bool { return r.ID == id })
	if i < 0 {
		return resources.Role{}, false
	}
	return listed.Roles[i], true
}

func avatarIcon(role *protocol.SessionRole) string {
	if role == nil || role.Avatar == nil {
		return "<no avatar>"
	}
	return role.Avatar.Icon
}

// HTTP-created role with an icon -> session created with it -> view, list,
// change feed and role.json carry the icon -> after a restart over the same
// files the icon is still there, and the session still takes writes (the
// snapshot comparison is not tripped by the new field).
func TestRoleAvatarIconRoundTripAcrossRestart(t *testing.T) {
	sessionsRoot, rolesRoot := t.TempDir(), t.TempDir()
	model := newRoleModel()
	first := openIconBackend(t, sessionsRoot, rolesRoot, model)
	info := snapshotInfo(t, first.base)

	body := `{"role":{"id":"designer","name":"Designer","description":"d","prompt":"p","enabled":true,"avatar":{"glyph":"D","color":"purple","icon":"3d-palette"}},"baseRevision":0}`
	if code, raw := rawRequest(t, http.MethodPost, first.base+"/v1/roles", body); code != http.StatusCreated || !strings.Contains(raw, `"icon":"3d-palette"`) {
		t.Fatalf("create role = %d %s", code, raw)
	}
	if role, ok := listedRole(t, first.base, "designer"); !ok || role.Avatar == nil || role.Avatar.Icon != "3d-palette" {
		t.Fatalf("listed role = %+v %v", role, ok)
	}

	var created protocol.Session
	resp := postJSON(t, http.DefaultClient, first.base+"/v1/sessions", protocol.CreateSessionRequest{RoleID: "designer", CWD: t.TempDir(), Model: protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}}, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create session = %d", resp.StatusCode)
	}
	if got := avatarIcon(created.Role); got != "3d-palette" {
		t.Fatalf("created view icon = %q (%+v)", got, created.Role)
	}
	roleFile, err := os.ReadFile(filepath.Join(filepath.Dir(first.store.TranscriptPath(created.ID)), "role.json"))
	if err != nil || !strings.Contains(string(roleFile), `"icon":"3d-palette"`) {
		t.Fatalf("role.json = %s, %v", roleFile, err)
	}

	var accepted protocol.RunAccepted
	if resp := postJSON(t, http.DefaultClient, first.base+"/v1/sessions/"+created.ID+"/runs", protocol.PromptRequest{ConversationID: created.ID, ClientRequestID: "r1", Prompt: "hi"}, &accepted); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run = %d", resp.StatusCode)
	}
	waitForRunTerminal(t, first.base, created.ID, accepted.RunID)

	var page protocol.SessionPage
	getJSON(t, first.base+"/v1/sessions", &page)
	idx := slices.IndexFunc(page.Sessions, func(s protocol.SessionSummary) bool { return s.ID == created.ID })
	if idx < 0 || avatarIcon(page.Sessions[idx].Role) != "3d-palette" {
		t.Fatalf("listed sessions = %+v", page.Sessions)
	}
	var announced *protocol.SessionSummary
	for _, change := range changesSince(t, first.base, info.Epoch, info.Revision, "").Changes {
		if change.ID == created.ID && change.Session != nil {
			announced = change.Session
		}
	}
	if announced == nil || avatarIcon(announced.Role) != "3d-palette" {
		t.Fatalf("change feed = %+v", announced)
	}

	// Restart over the same files.
	first.close()
	second := openIconBackend(t, sessionsRoot, rolesRoot, model)
	if role, ok := listedRole(t, second.base, "designer"); !ok || role.Avatar == nil || role.Avatar.Icon != "3d-palette" {
		t.Fatalf("listed role after restart = %+v %v", role, ok)
	}
	if view := getSession(t, second.base, created.ID); avatarIcon(view.Role) != "3d-palette" {
		t.Fatalf("view after restart = %+v", view.Role)
	}
	// A later write (a run, a title change) is not refused as a role change.
	if code := doJSON(t, http.MethodPatch, second.base+"/v1/sessions/"+created.ID, map[string]any{"title": "renamed"}, nil); code != http.StatusOK {
		t.Fatalf("patch title after restart = %d", code)
	}
	if resp := postJSON(t, http.DefaultClient, second.base+"/v1/sessions/"+created.ID+"/runs", protocol.PromptRequest{ConversationID: created.ID, ClientRequestID: "r2", Prompt: "again"}, &accepted); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run after restart = %d", resp.StatusCode)
	}
	waitForRunTerminal(t, second.base, created.ID, accepted.RunID)
	meta, err := second.store.Meta(created.ID)
	if err != nil || meta.Role == nil || meta.Role.Avatar == nil || meta.Role.Avatar.Icon != "3d-palette" || meta.Title != "renamed" {
		t.Fatalf("meta after restart = %+v %v", meta, err)
	}
}

// Adversarial icon values over HTTP: POST, PUT and PATCH reject the same
// shapes, the strict decoder still rejects unknown avatar fields, "" reads as
// no icon, and a PATCH of avatar replaces the whole object.
func TestRoleAvatarIconHTTPEdges(t *testing.T) {
	b := openIconBackend(t, t.TempDir(), t.TempDir(), newRoleModel())
	role := func(avatar string) string {
		return `{"role":{"id":"r","name":"R","enabled":true,"avatar":` + avatar + `}}`
	}
	rejected := map[string]string{
		"number":          `{"glyph":"A","color":"red","icon":7}`,
		"null-ish object": `{"glyph":"A","color":"red","icon":{}}`,
		"uppercase":       `{"glyph":"A","color":"red","icon":"Rocket"}`,
		"path":            `{"glyph":"A","color":"red","icon":"a/b"}`,
		"backslash":       `{"glyph":"A","color":"red","icon":"a\\b"}`,
		"space":           `{"glyph":"A","color":"red","icon":" rocket"}`,
		"underscore":      `{"glyph":"A","color":"red","icon":"rocket_2"}`,
		"non-ascii digit": `{"glyph":"A","color":"red","icon":"rocket-٣"}`,
		"65 chars":        `{"glyph":"A","color":"red","icon":"` + strings.Repeat("a", 65) + `"}`,
		"icon only":       `{"color":"red","icon":"rocket"}`,
		"unknown field":   `{"glyph":"A","color":"red","icon":"rocket","shape":"round"}`,
	}
	for name, avatar := range rejected {
		if code, raw := rawRequest(t, http.MethodPost, b.base+"/v1/roles", role(avatar)); code != http.StatusBadRequest {
			t.Errorf("POST %s = %d %s", name, code, raw)
		}
		if code, raw := rawRequest(t, http.MethodPut, b.base+"/v1/roles", `{"roles":[`+strings.TrimSuffix(strings.TrimPrefix(role(avatar), `{"role":`), "}")+`]}`); code != http.StatusBadRequest {
			t.Errorf("PUT %s = %d %s", name, code, raw)
		}
	}
	if _, ok := listedRole(t, b.base, "r"); ok {
		t.Fatal("a rejected role was stored")
	}

	// "" is no icon: accepted, and not written back.
	if code, raw := rawRequest(t, http.MethodPost, b.base+"/v1/roles", role(`{"glyph":"A","color":"red","icon":""}`)); code != http.StatusCreated || strings.Contains(raw, `"icon"`) {
		t.Fatalf("empty icon = %d %s", code, raw)
	}
	// PATCH rejects the same shapes and leaves the role unchanged.
	for name, avatar := range rejected {
		if code, raw := rawRequest(t, http.MethodPatch, b.base+"/v1/roles/r", `{"avatar":`+avatar+`}`); code != http.StatusBadRequest {
			t.Errorf("PATCH %s = %d %s", name, code, raw)
		}
	}
	if code, raw := rawRequest(t, http.MethodPatch, b.base+"/v1/roles/r", `{"avatar":{"glyph":"A","color":"red","icon":"rocket"}}`); code != http.StatusOK || !strings.Contains(raw, `"icon":"rocket"`) {
		t.Fatalf("patch icon = %d %s", code, raw)
	}
	// Avatar is replaced as a whole: a PATCH without icon clears it.
	if code, raw := rawRequest(t, http.MethodPatch, b.base+"/v1/roles/r", `{"avatar":{"glyph":"B","color":"blue"}}`); code != http.StatusOK || strings.Contains(raw, `"icon"`) {
		t.Fatalf("patch without icon = %d %s", code, raw)
	}
	// Editing another field keeps the icon.
	if code, _ := rawRequest(t, http.MethodPatch, b.base+"/v1/roles/r", `{"avatar":{"glyph":"B","color":"blue","icon":"rocket"}}`); code != http.StatusOK {
		t.Fatalf("patch icon back = %d", code)
	}
	if code, raw := rawRequest(t, http.MethodPatch, b.base+"/v1/roles/r", `{"name":"Renamed"}`); code != http.StatusOK || !strings.Contains(raw, `"icon":"rocket"`) {
		t.Fatalf("patch name = %d %s", code, raw)
	}
}

// A role.json written by hand (or by another version) with an icon of the
// wrong shape: the view drops the icon, the session is not damaged (not
// read-only) and later writes are not refused as role changes.
func TestRoleSnapshotWithBadIconOnDisk(t *testing.T) {
	sessionsRoot, rolesRoot := t.TempDir(), t.TempDir()
	model := newRoleModel()
	first := openIconBackend(t, sessionsRoot, rolesRoot, model)
	if _, err := first.roles.Create(resources.Role{ID: "writer", Name: "Writer", Prompt: "p", Enabled: true, Avatar: &resources.RoleAvatar{Glyph: "W", Color: "red", Icon: "pen"}}, nil); err != nil {
		t.Fatal(err)
	}
	var created protocol.Session
	if resp := postJSON(t, http.DefaultClient, first.base+"/v1/sessions", protocol.CreateSessionRequest{RoleID: "writer", CWD: t.TempDir(), Model: protocol.ModelRef{Provider: "fixture", Model: "fixture-model"}}, &created); resp.StatusCode != http.StatusCreated {
		t.Fatalf("create = %d", resp.StatusCode)
	}
	roleFile := filepath.Join(filepath.Dir(first.store.TranscriptPath(created.ID)), "role.json")
	first.close()
	bad, _ := json.Marshal(session.RoleSnapshot{ID: "writer", Name: "Writer", Prompt: "p", Avatar: &session.RoleAvatar{Glyph: "W", Color: "red", Icon: "../../evil‮"}})
	if err := os.WriteFile(roleFile, bad, 0o600); err != nil {
		t.Fatal(err)
	}
	second := openIconBackend(t, sessionsRoot, rolesRoot, model)
	view := getSession(t, second.base, created.ID)
	if view.Role == nil || view.Role.Avatar == nil || view.Role.Avatar.Icon != "" || view.Role.Avatar.Glyph != "W" || view.Role.Access != "" {
		t.Fatalf("view = %+v", view.Role)
	}
	if code := doJSON(t, http.MethodPatch, second.base+"/v1/sessions/"+created.ID, map[string]any{"title": "renamed"}, nil); code != http.StatusOK {
		t.Fatalf("patch title = %d", code)
	}
}

// StartSession: the tool result and the child's view carry the icon of the
// role the child was opened with.
func TestStartSessionRoleCarriesAvatarIcon(t *testing.T) {
	model := newDispatchModel(dispatchStep{marker: "please work", rounds: [][]string{{
		roleArgs("Alpha task", startSessionInstructed, "alpha"),
	}}})
	f := newDispatchFixture(t, model)
	f.addRole(t, resources.Role{ID: "alpha", Name: "Alpha Lead", Prompt: "ALPHA PROMPT", Enabled: true,
		Avatar: &resources.RoleAvatar{Glyph: "A", Color: "blue", Icon: "3d-rocket"}})
	parent := createTestSession(t, f.base)
	f.start(t, parent.ID, "user-1", "please work", dispatchOptions("alpha"))
	children := f.waitChildren(t, parent.ID, 1)
	settle(t, f.backend)

	alpha, ok := childWithRole(children, "alpha")
	if !ok || alpha.Role.Avatar == nil || alpha.Role.Avatar.Icon != "3d-rocket" {
		t.Fatalf("stored child role = %+v", alpha.Role)
	}
	results := model.startResults()
	if len(results) != 1 {
		t.Fatalf("results = %q", results)
	}
	if result := decodeStartResult(t, results[0]); avatarIcon(result.Role) != "3d-rocket" {
		t.Fatalf("tool result = %s", results[0])
	}
	if view := getSession(t, f.base, alpha.ID); avatarIcon(view.Role) != "3d-rocket" {
		t.Fatalf("child view = %+v", view.Role)
	}
}
