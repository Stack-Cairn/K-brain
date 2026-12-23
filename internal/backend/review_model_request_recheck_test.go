package backend

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/config"
	"github.com/Stack-Cairn/K-brain/internal/netproxy"
	"github.com/Stack-Cairn/K-brain/internal/prompts"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/routing"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

// A run through the failover route whose only candidate fails (no switch)
// writes the same line as before LastAttempt: the selected provider, its host,
// its route, the status line and the provider message.
func TestReviewModelRequestLineWithoutFailoverIsUnchanged(t *testing.T) {
	routing.ResetFailoverBreakers()
	logged := captureLogEvents(t)
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"temporary upstream"}}`)
	}))
	defer primary.Close()
	policy := map[string]any{"mode": "off", "failover": map[string]any{"maxSwitches": 1, "failureThreshold": 2, "cooldownSeconds": 60}}
	cfg := &config.Config{
		DefaultModel: "model",
		Providers: map[string]config.Provider{
			"primary": {API: ai.APIChatCompletions, BaseURL: primary.URL, APIKey: "key-primary", RetryPolicy: policy},
		},
		Models: map[string]config.Model{"model": {ID: "model", Providers: []string{"primary"}, Context: 128000, MaxOut: 1024}},
	}
	store, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	factory := func(ctx context.Context, cwd string, selected protocol.ModelRef) (*agent.Agent, error) {
		route, routeErr := routing.ResolveFailoverRouteContext(ctx, cfg, selected.Model, selected.Provider, false)
		if routeErr != nil {
			return nil, routeErr
		}
		a := agent.New(route.Client, route.APIModel, route.MaxOutput, prompts.Build(cwd, time.Now()), agent.WithExperimental(nil))
		a.ModelName, a.Provider, a.ContextLimit, a.WorkingDir = route.ModelName, route.ProviderName, route.ContextLimit, cwd
		return a, nil
	}
	server, err := New(Options{Store: store, Factory: factory, EventDir: t.TempDir(), DefaultCWD: t.TempDir(), Settings: NewSettingsStore(cfg, nil)})
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	httpServer := httptest.NewServer(server)
	defer httpServer.Close()
	var created protocol.Session
	resp := postJSON(t, http.DefaultClient, httpServer.URL+"/v1/sessions", protocol.CreateSessionRequest{CWD: t.TempDir(), Model: protocol.ModelRef{Provider: "primary", Model: "model"}}, &created)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create status=%d", resp.StatusCode)
	}
	runFailure(t, httpServer.URL, created.ID, "no-failover")
	lines := logged("model.request")
	host := strings.TrimPrefix(primary.URL, "http://")
	want := "provider=primary api=" + ai.APIChatCompletions + " host=" + host + " proxy=" + netproxy.Mode() + "/direct kind=server_error stage=http status=503 err=503 Service Unavailable: temporary upstream"
	timing := regexp.MustCompile(` duration_ms=\d+ last_attempt_ms=\d+`)
	if len(lines) != 1 || !timing.MatchString(lines[0]) || timing.ReplaceAllString(lines[0], "") != want {
		t.Fatalf("lines = %q\nwant   %q", lines, want)
	}
}

// withProxy now collects the app proxy for both toggles, so it also rewrites
// the error text of a provider that connects directly. The proxy's host name
// is replaced as a plain substring: a direct LAN provider whose address merely
// starts with the proxy's (proxy 10.0.0.1, provider 10.0.0.15) gets its own
// address garbled into "[proxy]5". Before the fix the direct route added no
// proxy literal and the text was left alone.
func TestReviewModelRequestLineKeepsADirectProviderAddressThatContainsTheProxyHost(t *testing.T) {
	logged := captureLogEvents(t)
	if err := netproxy.Set("http://10.0.0.1:7890"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netproxy.Set("direct") })
	settings := NewSettingsStore(&config.Config{Providers: map[string]config.Provider{
		"lan": {API: ai.APIChatCompletions, BaseURL: "http://10.0.0.15:8000/v1", APIKey: "plain-provider-key-without-a-prefix"},
	}, Models: map[string]config.Model{}}, nil)
	s := &Server{settings: settings}
	err := &url.Error{Op: "Post", URL: "http://10.0.0.15:8000/v1/chat/completions", Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}}
	s.logModelRequestFailure("lan", nil, err, ai.ClassifyError(err), nil)
	lines := logged("model.request")
	if len(lines) != 1 || !strings.Contains(lines[0], " proxy=managed/direct ") {
		t.Fatalf("lines = %q", lines)
	}
	if strings.Contains(lines[0], "[proxy]") || !strings.Contains(lines[0], `"http://10.0.0.15:8000/v1/chat/completions"`) {
		t.Fatalf("direct provider's own address was rewritten as the proxy: %q", lines[0])
	}
}
