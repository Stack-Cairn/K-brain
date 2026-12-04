package backend

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/imaging"
)

// The image-only token must not open any route outside /v1/image, including
// path spellings that merely look like image routes.
func TestImageRestrictedTokenAdversarialRouteEscape(t *testing.T) {
	s := imageRestrictedFixture(t)
	for _, tc := range []struct{ method, path string }{
		{"GET", "/v1/health"},
		{"GET", "/v1/debug/stacks"},
		{"GET", "/v1/sessions/x/events"},
		{"POST", "/v1/sessions"},
		{"GET", "/v1/images"},
		{"GET", "/v1/imagex/targets"},
	} {
		if w := imageTokenRequest(s, restrictedTestToken, tc.method, tc.path, "", nil); w.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	// Path tricks inside /v1/image never reach configuration.
	for _, tc := range []struct{ method, path, body string }{
		{"GET", "/v1/image/settings/", ""},
		{"POST", "/v1/image/secrets", `{}`},
		{"POST", "/v1/image/secrets/", `{}`},
		{"POST", "/v1/image/targets/it_test/verify/", `{"confirmPaid":true}`},
	} {
		w := imageTokenRequest(s, restrictedTestToken, tc.method, tc.path, tc.body, nil)
		if w.Code == 200 || w.Code == 202 {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	for _, path := range []string{"/v1/image//settings", "/v1/image/../v1/image/settings", "/v1/image/./settings"} {
		w := imageTokenRequest(s, restrictedTestToken, "GET", path, "", nil)
		if w.Code == 200 {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
	}
}

// JSON key case-folding and duplicate keys must not let a larger count through.
func TestImageRestrictedTokenAdversarialCountSpellings(t *testing.T) {
	s := imageRestrictedFixture(t)
	p, err := s.image.Store.CreateProject(context.Background(), imageTestScope(), "test", "")
	if err != nil {
		t.Fatal(err)
	}
	for i, tail := range []string{
		`"count":1,"count":3`,
		`"count":1,"COUNT":3`,
		`"Count":3`,
		`"count":3.0`,
		`"count":"3"`,
	} {
		body := fmt.Sprintf(`{"projectId":%q,"targetId":"it_test","operation":"generate","prompt":"test","parameters":{},"inputs":[],%s}`, p.ID, tail)
		key := fmt.Sprintf("k%d", i)
		w := imageTokenRequest(s, restrictedTestToken, "POST", "/v1/image/jobs", body, func(r *http.Request) { r.Header.Set("Idempotency-Key", key) })
		if w.Code == 200 || w.Code == 202 {
			t.Fatalf("%s accepted: %d %s", tail, w.Code, w.Body.String())
		}
	}
	page, err := s.image.Store.ListJobs(context.Background(), imageTestScope(), p.ID, imaging.PageRequest{Limit: 30})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("jobs created: %v %v", page.Items, err)
	}
}

// A job the owner created with count>1 must not be replayable through the
// restricted token, and the restricted token's replay keeps the cap.
func TestImageRestrictedTokenAdversarialIdempotencyReplay(t *testing.T) {
	s := imageRestrictedFixture(t)
	p, err := s.image.Store.CreateProject(context.Background(), imageTestScope(), "test", "")
	if err != nil {
		t.Fatal(err)
	}
	body := func(count int) string {
		return fmt.Sprintf(`{"projectId":%q,"targetId":"it_test","operation":"generate","prompt":"test","parameters":{},"inputs":[],"count":%d}`, p.ID, count)
	}
	post := func(token string, count int) int {
		return imageTokenRequest(s, token, "POST", "/v1/image/jobs", body(count), func(r *http.Request) { r.Header.Set("Idempotency-Key", "shared") }).Code
	}
	if c := post("test-image-token", 2); c != 202 {
		t.Fatalf("owner: %d", c)
	}
	if c := post(restrictedTestToken, 2); c == 200 || c == 202 {
		t.Fatalf("restricted replay of owner count=2 job: %d", c)
	}
	if c := post(restrictedTestToken, 1); c == 200 || c == 202 {
		t.Fatalf("restricted count=1 under owner key: %d", c)
	}
}

// Multiple Authorization headers: only the first one counts on both paths.
func TestImageRestrictedTokenAdversarialAuthorizationHeaders(t *testing.T) {
	s := imageRestrictedFixture(t)
	w := imageTokenRequest(s, restrictedTestToken, "GET", "/v1/image/settings", "", func(r *http.Request) {
		r.Header.Add("Authorization", "Bearer test-image-token")
	})
	imageAssertError(t, w, 403, imaging.CodeForbidden)
	w = imageTokenRequest(s, restrictedTestToken, "GET", "/v1/image/targets", "", func(r *http.Request) {
		r.Header.Set("Authorization", "bearer "+restrictedTestToken)
	})
	imageAssertError(t, w, 401, imaging.CodeAuthRequired)
	w = imageTokenRequest(s, restrictedTestToken, "GET", "/v1/image/targets", "", func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+restrictedTestToken+" ")
	})
	imageAssertError(t, w, 401, imaging.CodeAuthRequired)
	// Main token behaviour unchanged: loopback + no forwarding = owner with configure.
	w = imageTokenRequest(s, "test-image-token", "GET", "/v1/image/settings", "", nil)
	if w.Code != 200 {
		t.Fatalf("main token settings: %d %s", w.Code, w.Body.String())
	}
	w = imageTokenRequest(s, "test-image-token", "GET", "/v1/image/settings", "", func(r *http.Request) { r.RemoteAddr = "192.0.2.1:1" })
	imageAssertError(t, w, 403, imaging.CodeForbidden)
	w = imageTokenRequest(s, "test-image-token", "GET", "/v1/image/settings", "", func(r *http.Request) { r.Header.Set("Forwarded", "for=1.2.3.4") })
	imageAssertError(t, w, 403, imaging.CodeForbidden)
}
