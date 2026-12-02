package backend

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/resources"
)

type rolesBody struct {
	Version  string           `json:"version"`
	Revision uint64           `json:"revision"`
	Roles    []resources.Role `json:"roles"`
	Error    string           `json:"error"`
}

func rolesRequest(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reader)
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

func TestRolesHTTP(t *testing.T) {
	f := newRoleFixture(t, newRoleModel())
	url := f.base + "/v1/roles"
	var out rolesBody
	if code := doJSON(t, http.MethodGet, url, nil, &out); code != http.StatusOK || out.Revision != 0 || out.Roles == nil || len(out.Roles) != 0 || out.Version == "" {
		t.Fatalf("GET empty = %d %+v", code, out)
	}

	// POST creates one role (201).
	code, raw := rolesRequest(t, http.MethodPost, url, `{"role":{"id":"reviewer","name":"Reviewer","description":"d","prompt":"p","enabled":true,"access":"readonly","avatar":{"glyph":"R","color":"blue"},"model":{"provider":"p","model":"m","reasoning":"high"}},"baseRevision":0}`)
	if code != http.StatusCreated || !strings.Contains(raw, `"revision":1`) || !strings.Contains(raw, `"access":"readonly"`) {
		t.Fatalf("POST = %d %s", code, raw)
	}
	// Same ID again, and a stale base: 409.
	if code, raw := rolesRequest(t, http.MethodPost, url, `{"role":{"id":"reviewer","name":"Again","enabled":true}}`); code != http.StatusConflict {
		t.Fatalf("POST duplicate = %d %s", code, raw)
	}
	if code, raw := rolesRequest(t, http.MethodPost, url, `{"role":{"id":"other","name":"Other","enabled":true},"baseRevision":0}`); code != http.StatusConflict {
		t.Fatalf("POST stale = %d %s", code, raw)
	}
	// An empty ID is generated.
	code, raw = rolesRequest(t, http.MethodPost, url, `{"role":{"name":"Generated","enabled":true}}`)
	if code != http.StatusCreated || !strings.Contains(raw, `"id":"role-`) {
		t.Fatalf("POST generated = %d %s", code, raw)
	}

	// PATCH changes the named fields; null clears avatar and model.
	code, raw = rolesRequest(t, http.MethodPatch, url+"/reviewer", `{"name":"Senior","avatar":null,"model":null,"baseRevision":2}`)
	if code != http.StatusOK || !strings.Contains(raw, `"name":"Senior"`) || strings.Contains(raw, `"avatar"`) || !strings.Contains(raw, `"prompt":"p"`) {
		t.Fatalf("PATCH = %d %s", code, raw)
	}
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/reviewer", `{"name":"x","baseRevision":1}`, http.StatusConflict},
		{"/missing", `{"name":"x"}`, http.StatusNotFound},
		{"/bad%2Fid", `{"name":"x"}`, http.StatusBadRequest},
		{"/reviewer", `{"id":"renamed"}`, http.StatusBadRequest},
		{"/reviewer", `{"access":"admin"}`, http.StatusBadRequest},
		{"/reviewer", `{"avatar":{"glyph":"R","color":"#fff"}}`, http.StatusBadRequest},
		{"/reviewer", `not json`, http.StatusBadRequest},
	} {
		if code, raw := rolesRequest(t, http.MethodPatch, url+tc.path, tc.body); code != tc.want {
			t.Fatalf("PATCH %s %s = %d %s", tc.path, tc.body, code, raw)
		}
	}

	// PUT replaces the table.
	code, raw = rolesRequest(t, http.MethodPut, url, `{"roles":[{"id":"a","name":"A","enabled":true},{"id":"b","name":"B","enabled":true}],"baseRevision":3}`)
	if code != http.StatusOK || !strings.Contains(raw, `"revision":4`) || strings.Contains(raw, "reviewer") {
		t.Fatalf("PUT = %d %s", code, raw)
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"roles":[],"baseRevision":3}`, http.StatusConflict},
		{`{"baseRevision":4}`, http.StatusBadRequest},
		{`{"roles":[{"id":"a","name":""}]}`, http.StatusBadRequest},
		{`{"roles":[{"id":"a","name":"A"},{"id":"a","name":"B"}]}`, http.StatusBadRequest},
		{`{"roles":[],"extra":1}`, http.StatusBadRequest},
	} {
		if code, raw := rolesRequest(t, http.MethodPut, url, tc.body); code != tc.want {
			t.Fatalf("PUT %s = %d %s", tc.body, code, raw)
		}
	}

	// DELETE takes baseRevision from the query.
	if code, raw := rolesRequest(t, http.MethodDelete, url+"/a?baseRevision=3", ""); code != http.StatusConflict {
		t.Fatalf("DELETE stale = %d %s", code, raw)
	}
	if code, raw := rolesRequest(t, http.MethodDelete, url+"/a?baseRevision=x", ""); code != http.StatusBadRequest {
		t.Fatalf("DELETE bad base = %d %s", code, raw)
	}
	code, raw = rolesRequest(t, http.MethodDelete, url+"/a?baseRevision=4", "")
	if code != http.StatusOK || !strings.Contains(raw, `"revision":5`) || strings.Contains(raw, `"id":"a"`) {
		t.Fatalf("DELETE = %d %s", code, raw)
	}
	if code, _ := rolesRequest(t, http.MethodDelete, url+"/a", ""); code != http.StatusNotFound {
		t.Fatalf("DELETE missing = %d", code)
	}
	if code, _ := rolesRequest(t, http.MethodPost, url+"/b", `{}`); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /roles/b = %d", code)
	}
	if code, _ := rolesRequest(t, http.MethodDelete, url, ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /roles = %d", code)
	}

	// Without a role table the routes answer 501.
	backend, _, base := childSessionFixture(t, newRoleModel())
	_ = backend
	if code, _ := rolesRequest(t, http.MethodGet, base+"/v1/roles", ""); code != http.StatusNotImplemented {
		t.Fatalf("no role table = %d", code)
	}
}

// File system errors become a generic 500; the raw error (with its path) is
// only logged.
func TestRoleErrorHidesFileSystemErrors(t *testing.T) {
	s := &Server{}
	w := httptest.NewRecorder()
	s.roleError(w, fmt.Errorf("write: %w", errors.New(`open C:\secret\roles.json: access denied`)))
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("roleError = %d %s", w.Code, w.Body.String())
	}
}
