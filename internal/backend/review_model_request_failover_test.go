package backend

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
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

// A run whose primary provider (direct) answers 503 fails over to a backup
// that goes through the app proxy, and the backup fails to reach the proxy.
// The run fails with the backup's error. The model.request line must describe
// the request that failed: it must not print the proxy address (the doc says
// "代理的主机和端口替换成 [proxy]" and "请求体、响应体、代理地址和密钥不写入日志"),
// and provider/host/proxy must be those of the backup, not the primary.
func TestReviewModelRequestLineAfterFailoverDescribesTheFailedProvider(t *testing.T) {
	routing.ResetFailoverBreakers()
	logged := captureLogEvents(t)

	// A loopback port nothing listens on: the app proxy is unreachable.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyAddr := ln.Addr().String()
	_ = ln.Close()
	if err := netproxy.Set("http://" + proxyAddr); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netproxy.Set("direct") })

	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"temporary upstream"}}`)
	}))
	defer primary.Close()

	policy := map[string]any{"mode": "off", "failover": map[string]any{"maxSwitches": 1, "failureThreshold": 2, "cooldownSeconds": 60}}
	cfg := &config.Config{
		DefaultModel: "model",
		Providers: map[string]config.Provider{
			"primary":  {API: ai.APIChatCompletions, BaseURL: primary.URL, APIKey: "key-primary", RetryPolicy: policy},
			"fallback": {API: ai.APIChatCompletions, BaseURL: "https://fallback.invalid/v1", APIKey: "key-fallback", RetryPolicy: policy, UseSystemProxy: true},
		},
		Models: map[string]config.Model{"model": {ID: "model", Providers: []string{"primary", "fallback"}, Context: 128000, MaxOut: 1024}},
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
	terminal, _ := runFailure(t, httpServer.URL, created.ID, "failover-proxy")
	if terminal.ErrorDetail == nil || terminal.ErrorDetail.Stage != ai.StageProxy {
		t.Fatalf("the run should fail with the backup's proxy error: %+v", terminal.ErrorDetail)
	}

	lines := logged("model.request")
	if len(lines) != 1 {
		t.Fatalf("lines = %q", lines)
	}
	line := lines[0]
	if strings.Contains(line, proxyAddr) {
		t.Errorf("model.request line prints the proxy address %s: %q", proxyAddr, line)
	}
	if !strings.HasPrefix(line, "provider=fallback ") || !strings.Contains(line, " host=fallback.invalid ") || !strings.Contains(line, " proxy=managed/proxy ") {
		t.Errorf("model.request line describes the primary, not the provider whose request failed: %q", line)
	}
}
