package tools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/config"
)

// A redirect chain that never leaves the configured host but runs past the
// hop limit is refused by webSearchCheckRedirect; the error must not tell the
// user the redirect left the host and send them to change webSearch.baseUrl.
func TestReviewWebSearchSameHostRedirectLimitIsNotReportedAsLeavingHost(t *testing.T) {
	clearWebSearchEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path+"x?"+r.URL.RawQuery, http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	_, err := runWebSearchTool(t, context.Background(), config.WebSearchConfig{Provider: "tinyfish", APIKey: fixtureSearchKey, BaseURL: srv.URL}, `{"query":"x"}`)
	if err == nil {
		t.Fatal("redirect loop succeeded")
	}
	if strings.Contains(err.Error(), "leaves the configured host or https") {
		t.Fatalf("same-host redirect limit reported as leaving the host: %v", err)
	}
	if !strings.Contains(err.Error(), "TinyFish redirected more than 3 times (HTTP 302)") {
		t.Fatalf("err = %v", err)
	}
}

// A 3xx that is not a followable redirect (no Location, or 300/304) never went
// through webSearchCheckRedirect, so it must not be reported as one it refused.
func TestReviewWebSearchNonRedirect3xxIsNotReportedAsRefusedRedirect(t *testing.T) {
	clearWebSearchEnv(t)
	for _, c := range []struct {
		name     string
		status   int
		location bool
	}{
		{"302 without Location", http.StatusFound, false},
		{"304 Not Modified", http.StatusNotModified, false},
		{"300 Multiple Choices", http.StatusMultipleChoices, true},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if c.location {
				w.Header().Set("Location", "/elsewhere")
			}
			w.WriteHeader(c.status)
		}))
		_, err := runWebSearchTool(t, context.Background(), config.WebSearchConfig{Provider: "tinyfish", APIKey: fixtureSearchKey, BaseURL: srv.URL}, `{"query":"x"}`)
		srv.Close()
		if err == nil {
			t.Fatalf("%s: no error", c.name)
		}
		if strings.Contains(err.Error(), "leaves the configured host or https") {
			t.Errorf("%s: reported as a refused cross-host redirect: %v", c.name, err)
		}
		if want := fmt.Sprintf("TinyFish returned HTTP %d", c.status); !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, want)
		}
	}
}
