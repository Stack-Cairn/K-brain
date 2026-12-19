package backend

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/config"
	"github.com/Stack-Cairn/K-brain/internal/netproxy"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

const probeTestKey = "sk-probe-fixture-0123456789"

// probeBackend serves a backend whose settings hold cfg.
func probeBackend(t *testing.T, cfg *config.Config) *httptest.Server {
	t.Helper()
	if cfg.Models == nil {
		cfg.Models = map[string]config.Model{}
	}
	sessions, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessions.Close() })
	server, err := New(Options{
		Store: sessions,
		Factory: func(context.Context, string, protocol.ModelRef) (*agent.Agent, error) {
			return agent.New(&settingsProviderTestClient{}, "m", 100, ""), nil
		},
		Settings: NewSettingsStore(cfg, nil),
		EventDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := httptest.NewServer(server)
	t.Cleanup(backend.Close)
	return backend
}

// probeRequest posts body to the probe of provider id and returns the status
// and the raw reply.
func probeRequest(t *testing.T, backend *httptest.Server, id, body string) (int, string) {
	t.Helper()
	response, err := backend.Client().Post(backend.URL+"/v1/settings/providers/"+url.PathEscape(id)+"/probe", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, string(raw)
}

// probeAt probes a provider "p" stored with the given base URL.
func probeAt(t *testing.T, baseURL, body string) (probeResult, string) {
	t.Helper()
	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: baseURL, APIKey: probeTestKey},
	}})
	status, raw := probeRequest(t, backend, "p", body)
	if status != http.StatusOK {
		t.Fatalf("probe status = %d body=%s", status, raw)
	}
	return decodeProbe(t, raw), raw
}

func decodeProbe(t *testing.T, raw string) probeResult {
	t.Helper()
	var out probeResult
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		t.Fatalf("probe body %s: %v", raw, err)
	}
	names := make([]string, len(out.Steps))
	for i, step := range out.Steps {
		names[i] = step.Name
		if step.Skipped && (step.OK || step.DurationMs != nil || step.Error != "") {
			t.Fatalf("skipped step %+v reports a result", step)
		}
		if !step.Skipped && step.DurationMs == nil {
			t.Fatalf("step %+v has no duration", step)
		}
		if len([]rune(step.Error)) > diagnosticErrorRunes {
			t.Fatalf("step %s error has %d characters", step.Name, len([]rune(step.Error)))
		}
	}
	if got := strings.Join(names, ","); got != "dns,connect,tls,models,chat" {
		t.Fatalf("steps = %s", got)
	}
	return out
}

func probeStepNamed(t *testing.T, result probeResult, name string) probeStep {
	t.Helper()
	for _, step := range result.Steps {
		if step.Name == name {
			return step
		}
	}
	t.Fatalf("no step %q in %+v", name, result.Steps)
	return probeStep{}
}

// probeUpstream is a provider that lists one model and answers a chat
// request with a reply cut at the token limit, as a stream when the request
// asks for one. It records the chat bodies.
type probeUpstream struct {
	mu     sync.Mutex
	chats  []string
	models int
	// webPageModels answers the model list with the relay's web page.
	webPageModels bool
	// streamOnly rejects chat requests that do not ask for a stream.
	streamOnly bool
}

func (u *probeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models"):
		u.mu.Lock()
		u.models++
		u.mu.Unlock()
		if u.webPageModels {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<!doctype html><html><body>relay console</body></html>")
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"fixture-model"}]}`)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/chat/completions"):
		u.mu.Lock()
		u.chats = append(u.chats, string(body))
		u.mu.Unlock()
		var sent struct {
			Stream bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &sent)
		if sent.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"p\"}}]}\n\n")
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\ndata: [DONE]\n\n")
			return
		}
		if u.streamOnly {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"only stream=true is supported"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"p"},"finish_reason":"length"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	default:
		http.NotFound(w, r)
	}
}

// A reachable plain-http provider passes every step that applies: there is
// no TLS step, the model list is read and one minimal chat request is sent
// with the provider's key.
func TestProviderProbeSucceedsAndSkipsTLSOnPlainHTTP(t *testing.T) {
	upstream := &probeUpstream{}
	server := httptest.NewServer(upstream)
	defer server.Close()

	result, raw := probeAt(t, server.URL, `{"model":"fixture-model"}`)
	if !result.OK || result.ProviderID != "p" || result.Endpoint != server.URL || result.AddressClass != addressLoopback || result.TLS != nil {
		t.Fatalf("result = %s", raw)
	}
	if (result.Proxy.Mode != "managed" && result.Proxy.Mode != "standalone") || result.Proxy.Route != netproxy.RouteDirect || result.Proxy.UseSystemProxy {
		t.Fatalf("proxy = %+v", result.Proxy)
	}
	for _, name := range []string{probeStepDNS, probeStepConnect, probeStepModels, probeStepChat} {
		if step := probeStepNamed(t, result, name); !step.OK || step.Skipped || step.Error != "" || step.ErrorCode != "" {
			t.Fatalf("step %s = %+v", name, step)
		}
	}
	if step := probeStepNamed(t, result, probeStepTLS); !step.Skipped || step.OK || step.Detail != "plain http" {
		t.Fatalf("tls step = %+v", step)
	}
	if step := probeStepNamed(t, result, probeStepModels); step.Detail != "1 models" {
		t.Fatalf("models step = %+v", step)
	}
	if step := probeStepNamed(t, result, probeStepChat); step.Detail != "model fixture-model" {
		t.Fatalf("chat step = %+v", step)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if upstream.models != 1 || len(upstream.chats) != 1 {
		t.Fatalf("upstream saw %d model lists and %d chats, want one each (no retries)", upstream.models, len(upstream.chats))
	}
	var sent struct {
		Model               string `json:"model"`
		Stream              bool   `json:"stream"`
		MaxTokens           int    `json:"max_tokens"`
		MaxCompletionTokens int    `json:"max_completion_tokens"`
	}
	if err := json.Unmarshal([]byte(upstream.chats[0]), &sent); err != nil {
		t.Fatal(err)
	}
	// A stream, as real chats ask for.
	if sent.Model != "fixture-model" || !sent.Stream || sent.MaxTokens+sent.MaxCompletionTokens != 1 {
		t.Fatalf("chat request = %s", upstream.chats[0])
	}
	if strings.Contains(raw, probeTestKey) {
		t.Fatalf("probe reply carries the key: %s", raw)
	}
}

// Without a model in the request and none enabled for the provider, the chat
// step is skipped and the probe still passes.
func TestProviderProbeSkipsChatWithoutAModel(t *testing.T) {
	upstream := &probeUpstream{}
	server := httptest.NewServer(upstream)
	defer server.Close()

	result, raw := probeAt(t, server.URL, `{}`)
	chat := probeStepNamed(t, result, probeStepChat)
	if !result.OK || !chat.Skipped || chat.Detail != "no chat model is enabled" || len(upstream.chats) != 0 {
		t.Fatalf("result = %s chats=%d", raw, len(upstream.chats))
	}
}

// The chat step falls back to the provider's first enabled model.
func TestProviderProbeUsesTheFirstEnabledModel(t *testing.T) {
	upstream := &probeUpstream{}
	server := httptest.NewServer(upstream)
	defer server.Close()
	backend := probeBackend(t, &config.Config{
		Providers: map[string]config.Provider{"p": {API: ai.APIChatCompletions, BaseURL: server.URL, APIKey: probeTestKey, ActiveModels: []string{"second", "first"}, ModelOrder: []string{"disabled", "first", "second"}}},
		Models:    map[string]config.Model{"first": {Providers: []string{"p"}}, "second": {Providers: []string{"p"}}, "disabled": {Providers: []string{"p"}}},
	})
	status, raw := probeRequest(t, backend, "p", "")
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, raw)
	}
	if chat := probeStepNamed(t, decodeProbe(t, raw), probeStepChat); !chat.OK || chat.Detail != "model first" {
		t.Fatalf("chat step = %+v", chat)
	}
}

func TestFirstEnabledModel(t *testing.T) {
	models := map[string]config.Model{
		"b-chat":  {Providers: []string{"p"}},
		"a-image": {Providers: []string{"p"}, OutputModalities: []string{"image"}},
		"other":   {Providers: []string{"q"}},
	}
	for _, tc := range []struct {
		name     string
		provider config.Provider
		want     string
	}{
		{"every stored model is enabled", config.Provider{}, "b-chat"},
		{"enabled list order", config.Provider{ActiveModels: []string{"z", "b-chat"}}, "z"},
		{"model order first", config.Provider{ActiveModels: []string{"z", "b-chat"}, ModelOrder: []string{"b-chat", "z"}}, "b-chat"},
		{"image models are not chatted with", config.Provider{ActiveModels: []string{"a-image", "b-chat"}}, "b-chat"},
		{"nothing enabled", config.Provider{ActiveModels: []string{}}, ""},
		{"provider's own model list", config.Provider{Models: []config.PiModel{{ID: "a-own"}}}, "a-own"},
		// Models that are not chat models by their names are passed over.
		{"embedding and speech models first", config.Provider{Models: []config.PiModel{{ID: "a-text-embedding-3-small"}, {ID: "a-tts-1"}, {ID: "a-whisper-1"}, {ID: "a-omni-moderation"}, {ID: "a-babbage-002"}, {ID: "a-davinci-002"}, {ID: "a-dall-e-3"}}}, "b-chat"},
		{"only models that are not chat models", config.Provider{ActiveModels: []string{"text-embedding-3-large", "tts-1-hd", "gpt-image-1"}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := firstEnabledModel(&config.Config{Models: models}, "p", tc.provider); got != tc.want {
				t.Fatalf("firstEnabledModel = %q, want %q", got, tc.want)
			}
		})
	}
}

// A certificate the system does not trust fails the TLS step with the
// certificate error; the steps after it are skipped.
func TestProviderProbeReportsAnUntrustedCertificate(t *testing.T) {
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()

	result, raw := probeAt(t, server.URL, `{"model":"fixture-model"}`)
	if result.OK || result.TLS != nil || result.Endpoint != server.URL {
		t.Fatalf("result = %s", raw)
	}
	for _, name := range []string{probeStepDNS, probeStepConnect} {
		if step := probeStepNamed(t, result, name); !step.OK {
			t.Fatalf("step %s = %+v", name, step)
		}
	}
	step := probeStepNamed(t, result, probeStepTLS)
	if step.OK || step.Skipped || step.ErrorCode != ai.FailureUnreachable || !strings.Contains(step.Error, "x509") {
		t.Fatalf("tls step = %+v", step)
	}
	for _, name := range []string{probeStepModels, probeStepChat} {
		if step := probeStepNamed(t, result, name); !step.Skipped {
			t.Fatalf("step %s ran after the handshake failed: %+v", name, step)
		}
	}
	if requests != 0 {
		t.Fatalf("upstream handled %d requests", requests)
	}
}

// describeTLS reports the negotiated version and the leaf certificate.
func TestDescribeTLS(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	response, err := server.Client().Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	got := describeTLS(response.TLS)
	notAfter, err := time.Parse(time.RFC3339, got.NotAfter)
	if err != nil || !notAfter.Equal(server.Certificate().NotAfter) {
		t.Fatalf("notAfter = %q (%v), want %v", got.NotAfter, err, server.Certificate().NotAfter)
	}
	if !strings.HasPrefix(got.Version, "TLS 1.") || got.Subject != server.Certificate().Subject.String() || got.Issuer != server.Certificate().Issuer.String() {
		t.Fatalf("tls = %+v", got)
	}
}

// Nothing listening: the connect step fails as unreachable and everything
// after it is skipped.
func TestProviderProbeReportsARefusedConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()

	result, raw := probeAt(t, "http://"+address+"/v1", `{"model":"fixture-model"}`)
	if result.OK || result.Endpoint != "http://"+address {
		t.Fatalf("result = %s", raw)
	}
	if step := probeStepNamed(t, result, probeStepDNS); !step.OK {
		t.Fatalf("dns step = %+v", step)
	}
	step := probeStepNamed(t, result, probeStepConnect)
	if step.OK || step.Skipped || step.ErrorCode != ai.FailureUnreachable || step.Error == "" || step.Status != 0 {
		t.Fatalf("connect step = %+v", step)
	}
	for _, name := range []string{probeStepTLS, probeStepModels, probeStepChat} {
		if step := probeStepNamed(t, result, name); !step.Skipped {
			t.Fatalf("step %s ran after the connection failed: %+v", name, step)
		}
	}
}

// A rejected key: the model list fails with the status and the kind, the
// provider's echo of the key is not passed on, and the chat request is still
// tried because the provider answered.
func TestProviderProbeReportsARejectedKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"Incorrect API key provided: `+probeTestKey+` (Authorization: Bearer `+probeTestKey+`)"}}`)
	}))
	defer server.Close()

	result, raw := probeAt(t, server.URL, `{"model":"fixture-model"}`)
	if result.OK {
		t.Fatalf("result = %s", raw)
	}
	for _, name := range []string{probeStepModels, probeStepChat} {
		step := probeStepNamed(t, result, name)
		if step.OK || step.Skipped || step.Status != http.StatusUnauthorized || step.ErrorCode != ai.FailureInvalidAPIKey || !strings.Contains(step.Error, "401") {
			t.Fatalf("step %s = %+v", name, step)
		}
	}
	if strings.Contains(raw, probeTestKey) || strings.Contains(raw, "fixture-0123456789") {
		t.Fatalf("probe reply carries the key: %s", raw)
	}
}

// A provider that answers the model list with something that is not HTTP
// leaves the chat step skipped.
func TestProviderProbeSkipsChatWhenTheModelListGetsNoAnswer(t *testing.T) {
	chats := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			chats++
			return
		}
		// Close the connection without a response.
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer server.Close()

	result, raw := probeAt(t, server.URL, `{"model":"fixture-model"}`)
	models := probeStepNamed(t, result, probeStepModels)
	if result.OK || models.OK || models.Skipped || models.Status != 0 || !probeStepNamed(t, result, probeStepChat).Skipped || chats != 0 {
		t.Fatalf("result = %s chats=%d", raw, chats)
	}
}

// A draft that is not stored is probed from the request alone, and its key
// and header values never come back.
func TestProviderProbeAcceptsADraft(t *testing.T) {
	upstream := &probeUpstream{}
	server := httptest.NewServer(upstream)
	defer server.Close()
	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{}})

	const headerSecret = "header-secret-value-123"
	body, err := json.Marshal(map[string]any{"type": "codex", "requestFormat": ai.APIChatCompletions, "baseUrl": server.URL, "apiKey": probeTestKey, "customHeaders": []map[string]string{{"key": "X-Team", "value": headerSecret}}, "model": "fixture-model"})
	if err != nil {
		t.Fatal(err)
	}
	status, raw := probeRequest(t, backend, "draft", string(body))
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, raw)
	}
	if result := decodeProbe(t, raw); !result.OK || result.ProviderID != "draft" {
		t.Fatalf("result = %s", raw)
	}
	if strings.Contains(raw, probeTestKey) || strings.Contains(raw, headerSecret) {
		t.Fatalf("probe reply carries a secret: %s", raw)
	}
}

// Requests that cannot be probed are refused with a 4xx.
func TestProviderProbeRejectsInvalidRequests(t *testing.T) {
	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p":     {API: ai.APIChatCompletions, BaseURL: "http://127.0.0.1:1", APIKey: probeTestKey},
		"nokey": {API: ai.APIChatCompletions, BaseURL: "http://127.0.0.1:1"},
	}})
	for _, tc := range []struct {
		name, id, body string
		want           int
	}{
		{"unknown provider without an address", "missing", `{}`, http.StatusNotFound},
		{"unknown field", "p", `{"nope":1}`, http.StatusBadRequest},
		{"two objects", "p", `{} {}`, http.StatusBadRequest},
		{"provider ID mismatch", "p", `{"providerId":"other"}`, http.StatusBadRequest},
		{"invalid address", "p", `{"baseUrl":"ftp://example.com"}`, http.StatusBadRequest},
		{"no key", "nokey", `{}`, http.StatusBadRequest},
		{"control character in the model", "p", `{"model":"a\nb"}`, http.StatusBadRequest},
		{"model of another type", "p", `{"model":7}`, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, raw := probeRequest(t, backend, tc.id, tc.body); status != tc.want {
				t.Fatalf("status = %d, want %d: %s", status, tc.want, raw)
			}
		})
	}
	response, err := backend.Client().Get(backend.URL + "/v1/settings/providers/p/probe")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d", response.StatusCode)
	}
	// model belongs to the probe only: model discovery still rejects it.
	response, err = backend.Client().Post(backend.URL+"/v1/settings/providers/p/models", "application/json", strings.NewReader(`{"model":"m"}`))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("discovery with model: status = %d", response.StatusCode)
	}
	// An empty model is still a field discovery does not know.
	response, err = backend.Client().Post(backend.URL+"/v1/settings/providers/p/models", "application/json", strings.NewReader(`{"model":""}`))
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("discovery with an empty model: status = %d", response.StatusCode)
	}
}

// Through the app proxy the first steps describe the connection to the
// proxy, and the proxy's address is not in the reply.
func TestProviderProbeThroughTheAppProxy(t *testing.T) {
	upstream := &probeUpstream{}
	var proxied []string
	var mu sync.Mutex
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The connection steps may send a HEAD for the address root.
		if r.Method != http.MethodHead {
			mu.Lock()
			proxied = append(proxied, r.Method+" "+r.URL.String())
			mu.Unlock()
		}
		upstream.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := netproxy.Set("http://probe-user:probe-pass-123@" + proxyURL.Host); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netproxy.Set("direct") })

	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: "http://192.168.77.1:8080/v1", APIKey: probeTestKey, UseSystemProxy: true},
	}})
	status, raw := probeRequest(t, backend, "p", `{"model":"fixture-model"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, raw)
	}
	result := decodeProbe(t, raw)
	if !result.OK || result.AddressClass != addressPrivate || result.Endpoint != "http://192.168.77.1:8080" {
		t.Fatalf("result = %s", raw)
	}
	if result.Proxy != (probeProxy{Mode: "managed", Route: netproxy.RouteProxy, UseSystemProxy: true}) {
		t.Fatalf("proxy = %+v", result.Proxy)
	}
	for _, name := range []string{probeStepDNS, probeStepConnect} {
		if step := probeStepNamed(t, result, name); !step.OK || !strings.Contains(step.Detail, "via proxy") {
			t.Fatalf("step %s = %+v", name, step)
		}
	}
	for _, secret := range []string{proxyURL.Host, "probe-user", "probe-pass-123"} {
		if strings.Contains(raw, secret) {
			t.Fatalf("probe reply names the proxy (%s): %s", secret, raw)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(proxied) != 2 || !strings.Contains(proxied[0], "http://192.168.77.1:8080/v1/models") || !strings.Contains(proxied[1], "/chat/completions") {
		t.Fatalf("proxy saw %v", proxied)
	}
}

// An invalid app proxy fails the connect step without a lookup, as real
// requests fail, instead of falling back to a direct connection.
func TestProviderProbeWithAnInvalidAppProxy(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests++ }))
	defer server.Close()
	_ = netproxy.Set("invalid")
	t.Cleanup(func() { _ = netproxy.Set("direct") })

	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: "http://192.168.77.1:8080/v1", APIKey: probeTestKey, UseSystemProxy: true},
	}})
	status, raw := probeRequest(t, backend, "p", `{"model":"fixture-model"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, raw)
	}
	result := decodeProbe(t, raw)
	connect := probeStepNamed(t, result, probeStepConnect)
	if result.OK || result.Proxy.Route != netproxy.RouteInvalid || !probeStepNamed(t, result, probeStepDNS).Skipped || connect.OK || connect.Skipped || !strings.Contains(connect.Error, "app proxy") {
		t.Fatalf("result = %s", raw)
	}
	for _, name := range []string{probeStepTLS, probeStepModels, probeStepChat} {
		if !probeStepNamed(t, result, name).Skipped {
			t.Fatalf("step %s ran: %s", name, raw)
		}
	}
	if requests != 0 {
		t.Fatalf("a direct request was made")
	}
}

func TestAddressClass(t *testing.T) {
	for _, tc := range []struct {
		host     string
		resolved []string
		want     string
	}{
		{"localhost", nil, addressLoopback},
		{"api.localhost", nil, addressLoopback},
		{"127.0.0.1", nil, addressLoopback},
		{"::1", nil, addressLoopback},
		{"192.168.1.20", nil, addressPrivate},
		{"10.0.0.8", nil, addressPrivate},
		{"172.16.4.4", nil, addressPrivate},
		{"169.254.10.10", nil, addressPrivate},
		{"100.100.1.1", nil, addressPrivate},
		{"fd12:3456::1", nil, addressPrivate},
		{"fe80::1%eth0", nil, addressPrivate},
		{"nas.local", nil, addressPrivate},
		{"Router.LAN.", nil, addressPrivate},
		{"8.8.8.8", nil, addressPublic},
		{"2606:4700::1111", nil, addressPublic},
		{"0.0.0.0", nil, addressUnknown},
		{"api.example.com", nil, addressUnknown},
		{"api.example.com", []string{"203.0.113.9"}, addressPublic},
		{"api.example.com", []string{"203.0.113.9", "10.1.2.3"}, addressPrivate},
		{"api.example.com", []string{"10.1.2.3", "127.0.0.1"}, addressLoopback},
	} {
		var resolved []net.IP
		for _, text := range tc.resolved {
			resolved = append(resolved, net.ParseIP(text))
		}
		if got := addressClass(tc.host, resolved); got != tc.want {
			t.Errorf("addressClass(%q, %v) = %q, want %q", tc.host, tc.resolved, got, tc.want)
		}
	}
}

// A relay that answers the model list with its web page (HTTP 200, not JSON)
// fails the models step, and the chat step still runs: the relay answered.
func TestProviderProbeChatsWhenTheModelListIsAWebPage(t *testing.T) {
	upstream := &probeUpstream{webPageModels: true}
	server := httptest.NewServer(upstream)
	defer server.Close()

	result, raw := probeAt(t, server.URL, `{"model":"fixture-model"}`)
	models := probeStepNamed(t, result, probeStepModels)
	chat := probeStepNamed(t, result, probeStepChat)
	if result.OK || models.OK || models.Skipped || models.Status != 0 || models.Error == "" {
		t.Fatalf("models step = %+v in %s", models, raw)
	}
	if !chat.OK || chat.Skipped {
		t.Fatalf("chat step = %+v in %s", chat, raw)
	}
}

// The chat step streams like a real chat, so a relay that only serves
// streams passes it.
func TestProviderProbeChatStreams(t *testing.T) {
	upstream := &probeUpstream{streamOnly: true}
	server := httptest.NewServer(upstream)
	defer server.Close()

	result, raw := probeAt(t, server.URL, `{"model":"fixture-model"}`)
	if chat := probeStepNamed(t, result, probeStepChat); !result.OK || !chat.OK || chat.Skipped || chat.Error != "" {
		t.Fatalf("chat step = %+v in %s", chat, raw)
	}
	upstream.mu.Lock()
	defer upstream.mu.Unlock()
	if len(upstream.chats) != 1 || !strings.Contains(upstream.chats[0], `"stream":true`) {
		t.Fatalf("chat requests = %q", upstream.chats)
	}
}

// A plain-http provider behind a SOCKS proxy that is reached and then fails
// the negotiation: there is no TLS step to carry it, so the connect step
// fails, and the proxy's address is not in the error text.
func TestProviderProbeReportsAFailedSOCKSNegotiation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			conn.Close() // reached, and nothing negotiated
		}
	}()
	address := listener.Addr().String()
	if err := netproxy.Set("socks5://" + address); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netproxy.Set("direct") })

	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: "http://192.168.77.1:8080/v1", APIKey: probeTestKey, UseSystemProxy: true},
	}})
	status, raw := probeRequest(t, backend, "p", `{"model":"fixture-model"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, raw)
	}
	result := decodeProbe(t, raw)
	connect := probeStepNamed(t, result, probeStepConnect)
	if result.OK || connect.OK || connect.Skipped || connect.Detail != "proxy tunnel failed, via proxy" || connect.Error == "" {
		t.Fatalf("connect step = %+v in %s", connect, raw)
	}
	for _, name := range []string{probeStepTLS, probeStepModels, probeStepChat} {
		if !probeStepNamed(t, result, name).Skipped {
			t.Fatalf("step %s ran: %s", name, raw)
		}
	}
	if strings.Contains(raw, address) || strings.Contains(raw, "127.0.0.1") {
		t.Fatalf("probe reply names the proxy: %s", raw)
	}
}

// An HTTP proxy that refuses CONNECT: requests fail with a TunnelError at the
// proxy stage, and the probe reports the refusal on the TLS step without the
// proxy's address.
func TestProviderProbeReportsARefusedProxyTunnel(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "tunnels to private addresses are not allowed", http.StatusBadGateway)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := netproxy.Set(proxy.URL); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netproxy.Set("direct") })

	// What a real request gets.
	request, err := http.NewRequest(http.MethodGet, "https://192.168.77.1:8443/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := (&http.Client{Transport: netproxy.Transport(true), Timeout: 10 * time.Second}).Do(request)
	if err == nil {
		response.Body.Close()
		t.Fatal("the refused tunnel gave a response")
	}
	var tunnel *netproxy.TunnelError
	if !errors.As(err, &tunnel) || tunnel.StatusCode != http.StatusBadGateway || ai.FailureStage(err) != ai.StageProxy {
		t.Fatalf("error = %v (stage %q)", err, ai.FailureStage(err))
	}
	if detail := ai.ClassifyError(err); detail.Kind != ai.FailureUnreachable || detail.Stage != ai.StageProxy {
		t.Fatalf("detail = %+v", detail)
	}

	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: "https://192.168.77.1:8443/v1", APIKey: probeTestKey, UseSystemProxy: true},
	}})
	status, raw := probeRequest(t, backend, "p", `{"model":"fixture-model"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, raw)
	}
	result := decodeProbe(t, raw)
	step := probeStepNamed(t, result, probeStepTLS)
	if result.OK || !probeStepNamed(t, result, probeStepConnect).OK || step.OK || step.Skipped || step.Detail != "proxy tunnel failed, via proxy" || !strings.Contains(step.Error, "502") {
		t.Fatalf("tls step = %+v in %s", step, raw)
	}
	if strings.Contains(raw, proxyURL.Host) || strings.Contains(raw, "127.0.0.1") {
		t.Fatalf("probe reply names the proxy: %s", raw)
	}
}

// A proxy that is not listening: the error names the proxy's address, which
// is replaced before the text leaves the backend.
func TestProviderProbeHidesTheAddressOfAnUnreachableProxy(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	if err := netproxy.Set("http://" + address); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netproxy.Set("direct") })

	backend := probeBackend(t, &config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: "https://192.168.77.1:8443/v1", APIKey: probeTestKey, UseSystemProxy: true},
	}})
	status, raw := probeRequest(t, backend, "p", `{"model":"fixture-model"}`)
	if status != http.StatusOK {
		t.Fatalf("status = %d body=%s", status, raw)
	}
	connect := probeStepNamed(t, decodeProbe(t, raw), probeStepConnect)
	if connect.OK || connect.Skipped || !strings.Contains(connect.Error, proxyMark) || !strings.Contains(connect.Detail, "via proxy") {
		t.Fatalf("connect step = %+v", connect)
	}
	if strings.Contains(raw, address) || strings.Contains(raw, "127.0.0.1") {
		t.Fatalf("probe reply names the proxy: %s", raw)
	}
}
