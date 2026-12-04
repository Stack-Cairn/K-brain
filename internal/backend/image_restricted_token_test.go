package backend

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/imaging"
)

const restrictedTestToken = "restricted-image-token"

func imageRestrictedFixture(t *testing.T) *Server {
	t.Helper()
	s := imageHTTPFixture(t)
	s.image.RestrictedToken = restrictedTestToken
	s.image.RestrictedMaxJobCount = 1
	return s
}

func imageTokenRequest(s *Server, token, method, path, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	if mutate != nil {
		mutate(r)
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

func TestImageRestrictedTokenReachesOnlyExecutionRoutes(t *testing.T) {
	s := imageRestrictedFixture(t)
	for _, path := range []string{"/v1/image/targets", "/v1/image/projects", "/v1/image/jobs"} {
		if w := imageTokenRequest(s, restrictedTestToken, "GET", path, "", nil); w.Code != 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/v1/image/settings", ""},
		{"PUT", "/v1/image/settings", `{"expectedRevision":0,"connections":[],"targets":[]}`},
		{"PUT", "/v1/image/secrets", `{}`},
		{"POST", "/v1/image/targets/it_test/verify", `{"confirmPaid":true}`},
		{"GET", "/v1/image/targets/it_test/verifications/iv_test", ""},
	} {
		w := imageTokenRequest(s, restrictedTestToken, tc.method, tc.path, tc.body, nil)
		imageAssertError(t, w, 403, imaging.CodeForbidden)
	}
}

func TestImageRestrictedTokenIsRejectedOutsideImageRoutes(t *testing.T) {
	s := imageRestrictedFixture(t)
	for _, path := range []string{"/v1/sessions", "/v1/settings", "/v1/models"} {
		if w := imageTokenRequest(s, restrictedTestToken, "GET", path, "", nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
}

func TestImageRestrictedTokenRequiresLocalOwnerMode(t *testing.T) {
	for _, tc := range []struct {
		name   string
		server func(*Server)
		req    func(*http.Request)
		status int
		code   string
	}{
		{"remote peer", nil, func(r *http.Request) { r.RemoteAddr = "192.0.2.1:1" }, 403, imaging.CodeForbidden},
		{"forwarded", nil, func(r *http.Request) { r.Header.Set("X-Forwarded-For", "127.0.0.1") }, 403, imaging.CodeForbidden},
		{"delegation header", nil, func(r *http.Request) { r.Header.Set("X-Kbrain-Image-Delegation", "v1.k.c.s") }, 403, imaging.CodeForbidden},
		{"local scope off", func(s *Server) { s.image.AllowLocalImageScope = false }, nil, 403, imaging.CodeForbidden},
		{"delegated resolver installed", func(s *Server) {
			s.image.ResolveScope = func(*http.Request) (ImageAuthorization, error) {
				return ImageAuthorization{Scope: imaging.Scope{OwnerID: "other", BackendID: "b"}, CanConfigure: true}, nil
			}
		}, nil, 403, imaging.CodeForbidden},
		{"cap not wired", func(s *Server) { s.image.RestrictedMaxJobCount = 0 }, nil, 403, imaging.CodeForbidden},
		{"no main token", func(s *Server) { s.token = "" }, nil, 403, imaging.CodeForbidden},
		{"same as main token grants nothing less", func(s *Server) { s.image.RestrictedToken = s.token }, nil, 401, imaging.CodeAuthRequired},
		{"disabled", func(s *Server) { s.image.RestrictedToken = "" }, nil, 401, imaging.CodeAuthRequired},
		{"bare token", nil, func(r *http.Request) { r.Header.Set("Authorization", restrictedTestToken) }, 401, imaging.CodeAuthRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := imageRestrictedFixture(t)
			if tc.server != nil {
				tc.server(s)
			}
			w := imageTokenRequest(s, restrictedTestToken, "GET", "/v1/image/targets", "", tc.req)
			imageAssertError(t, w, tc.status, tc.code)
		})
	}
}

func TestImageRestrictedTokenCapsJobCount(t *testing.T) {
	s := imageRestrictedFixture(t)
	p, err := s.image.Store.CreateProject(context.Background(), imageTestScope(), "test", "")
	if err != nil {
		t.Fatal(err)
	}
	body := func(count int) string {
		return fmt.Sprintf(`{"projectId":%q,"targetId":"it_test","operation":"generate","prompt":"test","parameters":{},"inputs":[],"count":%d}`, p.ID, count)
	}
	post := func(token, key string, count int) *httptest.ResponseRecorder {
		return imageTokenRequest(s, token, "POST", "/v1/image/jobs", body(count), func(r *http.Request) { r.Header.Set("Idempotency-Key", key) })
	}
	imageAssertError(t, post(restrictedTestToken, "over", 2), 422, imaging.CodeInvalidInput)
	// A rejected request must not consume its idempotency key.
	if _, ok := s.image.Store.GetIdempotency(imageTestScope(), "over"); ok {
		t.Fatal("over-limit request left an idempotency record")
	}
	if w := post(restrictedTestToken, "over", 1); w.Code != 202 {
		t.Fatalf("within cap: %d %s", w.Code, w.Body.String())
	}
	// Jobs created with the restricted token live in the desktop owner's scope.
	if page, err := s.image.Store.ListJobs(context.Background(), imageTestScope(), p.ID, imaging.PageRequest{Limit: 30}); err != nil || len(page.Items) != 1 {
		t.Fatalf("owner scope jobs: %v %v", page.Items, err)
	}
	if w := post("test-image-token", "main", 2); w.Code != 202 {
		t.Fatalf("main token must stay uncapped: %d %s", w.Code, w.Body.String())
	}
	s.image.RestrictedMaxJobCount = 2
	if w := post(restrictedTestToken, "raised", 2); w.Code != 202 {
		t.Fatalf("raised cap: %d %s", w.Code, w.Body.String())
	}
}
