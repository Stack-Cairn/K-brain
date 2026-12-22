package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/config"
	"github.com/Stack-Cairn/K-brain/internal/netproxy"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

// diagnosticsLogsRequest asks s for the logs as a loopback client.
func diagnosticsLogsRequest(t *testing.T, s *Server) []diagnosticsLogFile {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/diagnostics/logs", nil)
	req.RemoteAddr = "127.0.0.1:5000"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Files *[]diagnosticsLogFile `json:"files"`
	}
	decoder := json.NewDecoder(strings.NewReader(w.Body.String()))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Files == nil {
		t.Fatalf("files is not a list: %s", w.Body.String())
	}
	return *out.Files
}

func writeLog(t *testing.T, dir, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// The logs come back with every kind of credential removed and the home
// directory folded, while the lines around them stay readable.
func TestDiagnosticsLogsAreRedacted(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LIVEAGENT_HOME", dir)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		t.Skip("no home directory")
	}
	const providerKey = "plain-provider-key-without-a-prefix"
	jwt := "eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.c2lnbmF0dXJlLXZhbHVl"
	secrets := []string{
		providerKey,
		"sk-live-abcdefgh12345678",
		"AIzaSyA-abcdefghijklmnopqrstuvwxyz0123",
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"bearer-token-value-1234",
		"dXNlcjpwYXNzd29yZA==",
		jwt,
		"proxy-user", "proxy-pass-9",
		"query-secret-77",
		"hunter2hunter2",
		"0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	lines := []string{
		"2026-12-18T01:02:03Z catalog.fetch    pid=42 p failed: 401 Unauthorized: key " + providerKey + " rejected",
		"2026-12-18T01:02:04Z model.request    pid=42 provider=p err=Incorrect API key provided: sk-live-abcdefgh12345678",
		"2026-12-18T01:02:05Z mcp              pid=42 GET https://generativelanguage.googleapis.com/v1/models?key=AIzaSyA-abcdefghijklmnopqrstuvwxyz0123&alt=json",
		"2026-12-18T01:02:06Z mcp              pid=42 env GITHUB_TOKEN=ghp_abcdefghijklmnopqrstuvwxyz0123456789 prompt_tokens=12",
		"2026-12-18T01:02:07Z mcp              pid=42 header Authorization: Bearer bearer-token-value-1234",
		"2026-12-18T01:02:08Z mcp              pid=42 header Proxy-Authorization: Basic dXNlcjpwYXNzd29yZA==",
		"2026-12-18T01:02:09Z mcp              pid=42 id_token " + jwt,
		"2026-12-18T01:02:10Z mcp              pid=42 dial http://proxy-user:proxy-pass-9@10.0.0.2:7890 failed",
		"2026-12-18T01:02:11Z mcp              pid=42 callback https://example.com/cb?state=ok&access_token=query-secret-77",
		`2026-12-18T01:02:12Z mcp              pid=42 config {"password":"hunter2hunter2","name":"visible-name"}`,
		"2026-12-18T01:02:13Z mcp              pid=42 opaque 0123456789abcdef0123456789abcdef0123456789abcdef session 6f1c2a34-aaaa-4bbb-8ccc-1234567890ab",
		"2026-12-18T01:02:14Z trust.grant      pid=42 " + filepath.Join(home, "projects", "demo"),
		"2026-12-18T01:02:15Z trust.grant      pid=42 " + filepath.ToSlash(filepath.Join(home, "projects", "demo2")),
		"2026-12-18T01:02:16Z trust.grant      pid=42 " + strings.ReplaceAll(filepath.Join(home, "projects", "demo3"), `\`, `\\`),
	}
	writeLog(t, dir, "k-brain.log", strings.Join(lines, "\n")+"\n")

	settings := NewSettingsStore(&config.Config{Providers: map[string]config.Provider{"p": {API: ai.APIChatCompletions, BaseURL: "https://example.com/v1", APIKey: providerKey}}, Models: map[string]config.Model{}}, nil)
	files := diagnosticsLogsRequest(t, &Server{settings: settings})
	if len(files) != 1 || files[0].Name != "k-brain.log" || files[0].Truncated || files[0].OriginalBytes != int64(len(strings.Join(lines, "\n"))+1) {
		t.Fatalf("files = %+v", files)
	}
	content := files[0].Content
	for _, secret := range secrets {
		if strings.Contains(content, secret) {
			t.Errorf("log still carries %q:\n%s", secret, content)
		}
	}
	if strings.Contains(content, home) || strings.Contains(content, filepath.ToSlash(home)) || strings.Contains(content, strings.ReplaceAll(home, `\`, `\\`)) {
		t.Errorf("log still carries the home directory:\n%s", content)
	}
	got := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	if len(got) != len(lines) {
		t.Fatalf("%d lines became %d:\n%s", len(lines), len(got), content)
	}
	for _, keep := range []string{
		"catalog.fetch    pid=42 p failed: 401 Unauthorized: key [redacted] rejected",
		"models?key=[redacted]&alt=json",
		"prompt_tokens=12",
		"header Authorization: [redacted]\n",
		"header Proxy-Authorization: [redacted]\n",
		"http://[redacted]@10.0.0.2:7890 failed",
		"cb?state=ok&access_token=[redacted]",
		`"name":"visible-name"`,
		"session 6f1c2a34-aaaa-4bbb-8ccc-1234567890ab",
		"pid=42 ~" + string(filepath.Separator) + "projects" + string(filepath.Separator) + "demo",
		"pid=42 ~/projects/demo2",
	} {
		if !strings.Contains(content, keep) {
			t.Errorf("log lost %q:\n%s", keep, content)
		}
	}
}

// Each file gives at most its last 1 MiB, starting at a full line, and the
// files together at most 3 MiB.
func TestDiagnosticsLogsReturnBoundedTails(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LIVEAGENT_HOME", dir)
	line := func(file string, i int) string {
		return fmt.Sprintf("2026-12-18T01:02:03Z backend          pid=7 %s line %07d %s\n", file, i, strings.Repeat("x", 30))
	}
	var current, rotated strings.Builder
	for i := 0; current.Len() <= diagnosticsLogTailBytes+4096; i++ {
		current.WriteString(line("current", i))
	}
	lastCurrent := strings.TrimSuffix(line("current", strings.Count(current.String(), "\n")-1), "\n")
	for i := 0; i < 20; i++ {
		rotated.WriteString(line("rotated", i))
	}
	writeLog(t, dir, "k-brain.log", current.String())
	writeLog(t, dir, "k-brain.log.1", rotated.String())

	files := diagnosticsLogsRequest(t, &Server{})
	if len(files) != 2 || files[0].Name != "k-brain.log" || files[1].Name != "k-brain.log.1" {
		t.Fatalf("files = %d", len(files))
	}
	tail := files[0]
	if !tail.Truncated || tail.OriginalBytes != int64(current.Len()) || len(tail.Content) > diagnosticsLogTailBytes || len(tail.Content) < diagnosticsLogTailBytes-200 {
		t.Fatalf("tail: truncated=%v original=%d (file %d) length=%d", tail.Truncated, tail.OriginalBytes, current.Len(), len(tail.Content))
	}
	if !strings.HasPrefix(tail.Content, "2026-12-18T01:02:03Z backend") || !strings.HasSuffix(tail.Content, lastCurrent+"\n") || !strings.HasSuffix(current.String(), tail.Content) {
		t.Fatalf("tail does not start at a line or end with the file: %.80q … %.80q", tail.Content, tail.Content[len(tail.Content)-80:])
	}
	whole := files[1]
	if whole.Truncated || whole.Content != rotated.String() || whole.OriginalBytes != int64(rotated.Len()) {
		t.Fatalf("rotated: truncated=%v original=%d length=%d", whole.Truncated, whole.OriginalBytes, len(whole.Content))
	}
	if total := len(files[0].Content) + len(files[1].Content); total > diagnosticsLogTotalBytes {
		t.Fatalf("total = %d", total)
	}
}

func TestReadTailStartsAtALine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "log")
	for _, tc := range []struct {
		name, content string
		limit         int64
		want          string
	}{
		{"whole file", "one\ntwo\n", 100, "one\ntwo\n"},
		{"exactly the limit", "one\ntwo\n", 8, "one\ntwo\n"},
		{"cut inside a line", "one\ntwo\nthree\n", 8, "three\n"},
		{"cut on a line boundary", "one\ntwo\nthree\n", 6, "three\n"},
		{"cut just after a line start", "one\ntwo\nthree\n", 9, "three\n"},
		{"one long line", "abcdefghij", 4, "ghij"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeLog(t, dir, "log", tc.content)
			raw, size, err := readTail(path, tc.limit)
			if err != nil || string(raw) != tc.want || size != int64(len(tc.content)) {
				t.Fatalf("readTail = %q size=%d err=%v, want %q", raw, size, err, tc.want)
			}
		})
	}
	if _, _, err := readTail(filepath.Join(dir, "missing"), 10); err == nil {
		t.Fatal("a missing file gave no error")
	}
}

// No log files yet: an empty list, not an error.
func TestDiagnosticsLogsWithoutFiles(t *testing.T) {
	t.Setenv("LIVEAGENT_HOME", t.TempDir())
	if files := diagnosticsLogsRequest(t, &Server{}); len(files) != 0 {
		t.Fatalf("files = %+v", files)
	}
}

// The logs need the bearer token like every protected route and, like stack
// dumps, a loopback client.
func TestDiagnosticsLogsNeedTheTokenAndALoopbackClient(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("LIVEAGENT_HOME", dir)
	writeLog(t, dir, "k-brain.log", "line\n")
	s := &Server{token: "secret"}
	call := func(method, addr, token string) int {
		req := httptest.NewRequest(method, "/v1/diagnostics/logs", nil)
		req.RemoteAddr = addr
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		if w.Code != http.StatusOK && strings.Contains(w.Body.String(), "line") {
			t.Fatalf("a refused request got log content: %s", w.Body.String())
		}
		return w.Code
	}
	if code := call(http.MethodGet, "127.0.0.1:5000", ""); code != http.StatusUnauthorized {
		t.Fatalf("without the token: status %d, want 401", code)
	}
	if code := call(http.MethodGet, "127.0.0.1:5000", "wrong!"); code != http.StatusUnauthorized {
		t.Fatalf("with a wrong token: status %d, want 401", code)
	}
	if code := call(http.MethodGet, "192.0.2.10:5000", "secret"); code != http.StatusForbidden {
		t.Fatalf("from a remote client: status %d, want 403", code)
	}
	if code := call(http.MethodPost, "127.0.0.1:5000", "secret"); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: status %d, want 405", code)
	}
	for _, addr := range []string{"127.0.0.1:5000", "[::1]:5000"} {
		if code := call(http.MethodGet, addr, "secret"); code != http.StatusOK {
			t.Fatalf("from %s: status %d, want 200", addr, code)
		}
	}
}

func TestDiagnosticRedactorFoldsHomeDirectories(t *testing.T) {
	for _, tc := range []struct {
		home, in, want string
	}{
		{`C:\Users\Ann`, `open C:\Users\Ann\.liveagent\k-brain.log`, `open ~\.liveagent\k-brain.log`},
		{`C:\Users\Ann`, `open c:/users/ann/.liveagent/k-brain.log`, `open ~/.liveagent/k-brain.log`},
		{`C:\Users\Ann`, `{"path":"C:\\Users\\Ann\\work"}`, `{"path":"~\\work"}`},
		{`C:\Users\Ann`, `open C:\Users\Anna\work`, `open C:\Users\Anna\work`},
		{`C:\Users\Ann`, `cwd=C:\Users\Ann`, `cwd=~`},
		{"/home/ann", "open /home/ann/.liveagent/k-brain.log", "open ~/.liveagent/k-brain.log"},
		{"/home/ann", "open /home/anna/work and /home/ann", "open /home/anna/work and ~"},
		{"/home/ann", "open /HOME/ANN/work", "open /HOME/ANN/work"},
		{"/root", "open /root/work", "open ~/work"},
		// Only where a path starts.
		{"/home/ann", "open /data/home/ann/x", "open /data/home/ann/x"},
		{"/home/ann", "open file:///home/ann/x", "open file://~/x"},
		{`C:\Users\Ann`, `open D:\backup\C:\Users\Ann\x`, `open D:\backup\C:\Users\Ann\x`},
		{`C:\Users\Ann`, `open \\?\C:\Users\Ann\x`, `open \\?\~\x`},
		{`C:\Users\Ann`, `open file:///C:/Users/Ann/x`, `open file:///~/x`},
		{"/", "open /etc/hosts", "open /etc/hosts"},
		{`C:\`, `open C:\Windows`, `open C:\Windows`},
		{"", "open /etc/hosts", "open /etc/hosts"},
	} {
		if got := newDiagnosticRedactorFor(nil, tc.home).text(tc.in); got != tc.want {
			t.Errorf("home %q: %q became %q, want %q", tc.home, tc.in, got, tc.want)
		}
	}
}

// An error text for a log line or a probe step is one line of at most 500
// characters without URL query strings.
func TestDiagnosticRedactorErrorText(t *testing.T) {
	redact := newDiagnosticRedactorFor([]string{"literal-secret-value"}, "")
	err := &url.Error{Op: "Post", URL: "https://api.example.com/v1/chat/completions?key=abc&user=someone", Err: errors.New("dial tcp: lookup api.example.com: no such host\nheader x-api-key: literal-secret-value")}
	got := redact.errorText(err)
	if strings.ContainsAny(got, "\r\n") || strings.Contains(got, "user=someone") || strings.Contains(got, "literal-secret-value") {
		t.Fatalf("error text = %q", got)
	}
	if !strings.Contains(got, `Post "https://api.example.com/v1/chat/completions?[redacted]"`) || !strings.Contains(got, "no such host") {
		t.Fatalf("error text lost its substance: %q", got)
	}
	long := redact.errorText(errors.New(strings.Repeat("word ", 400)))
	if n := len([]rune(long)); n != diagnosticErrorRunes || !strings.HasSuffix(long, "…") {
		t.Fatalf("long error text has %d characters: %.40q", n, long)
	}
	if redact.errorText(nil) != "" {
		t.Fatal("nil error gave text")
	}
}

// captureLogEvents records the log lines written while the test runs.
func captureLogEvents(t *testing.T) func(op string) []string {
	t.Helper()
	var mu sync.Mutex
	lines := map[string][]string{}
	prev := logEvent
	logEvent = func(op, detail string) {
		mu.Lock()
		defer mu.Unlock()
		lines[op] = append(lines[op], detail)
	}
	t.Cleanup(func() { logEvent = prev })
	return func(op string) []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), lines[op]...)
	}
}

// The model.request line names the provider, the API, the host and the proxy
// route, and carries the redacted error text: never the path, the query, the
// key or the proxy address.
func TestModelRequestFailureLogLine(t *testing.T) {
	logged := captureLogEvents(t)
	const key = "plain-provider-key-without-a-prefix"
	settings := NewSettingsStore(&config.Config{Providers: map[string]config.Provider{
		"my relay": {Type: "codex", BaseURL: "https://relay.example.com:8443/v1", APIKey: key},
	}, Models: map[string]config.Model{}}, nil)
	s := &Server{settings: settings}

	err := &ai.HTTPError{Status: "401 Unauthorized", StatusCode: 401, Body: "{\"error\":{\"message\":\"bad key " + key + "\"}}\n"}
	s.logModelRequestFailure("my relay", nil, err, ai.ClassifyError(err, key), nil)
	dns := &url.Error{Op: "Post", URL: "https://relay.example.com:8443/v1/responses?api_key=" + key, Err: errors.New("dial tcp: lookup relay.example.com: no such host")}
	s.logModelRequestFailure("my relay", ai.New("https://other.example.net/v1", key), dns, ai.ErrorDetail{Kind: ai.FailureUnreachable, Stage: ai.StageDNS}, nil)

	lines := logged("model.request")
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	want := "provider=my_relay api=" + ai.APIResponses + " host=relay.example.com:8443 proxy="
	// For an HTTP status: the status and the provider's short message, not
	// the response body.
	if !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], " kind=invalid_api_key stage=http status=401 err=401 Unauthorized: bad key [redacted]") || strings.Contains(lines[0], `{"error"`) {
		t.Fatalf("line = %q", lines[0])
	}
	if !strings.Contains(lines[1], " host=other.example.net ") || !strings.Contains(lines[1], " kind=unreachable stage=dns status=- err=Post ") || !strings.Contains(lines[1], "no such host") {
		t.Fatalf("line = %q", lines[1])
	}
	for _, line := range lines {
		if strings.Contains(line, key) || strings.ContainsAny(line, "\r\n") || strings.Contains(line, "api_key=plain") {
			t.Fatalf("line carries a secret or a line break: %q", line)
		}
		proxy := line[strings.Index(line, " proxy=")+len(" proxy="):]
		proxy = proxy[:strings.Index(proxy, " ")]
		mode, route, ok := strings.Cut(proxy, "/")
		if !ok || (mode != "managed" && mode != "standalone") || (route != "direct" && route != "proxy" && route != "invalid") {
			t.Fatalf("proxy field = %q in %q", proxy, line)
		}
	}
}

// A run that fails writes exactly one model.request line, at the end.
func TestFailedRunLogsTheModelRequestOnce(t *testing.T) {
	logged := captureLogEvents(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		// The retry between the two attempts does not wait.
		w.Header().Set("Retry-After-Ms", "1")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":{"message":"overloaded"}}`)
	}))
	defer upstream.Close()
	client := ai.New(upstream.URL, "key")
	client.MaxRetries = 2
	store, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	backendServer, httpServer := startProviderBackend(t, store, t.TempDir(), client)
	defer func() {
		httpServer.Close()
		_ = backendServer.Close()
	}()
	sess := createTestSession(t, httpServer.URL)
	terminal, _ := runFailure(t, httpServer.URL, sess.ID, "overloaded")
	if terminal.ErrorDetail == nil || terminal.ErrorDetail.Stage != ai.StageHTTP {
		t.Fatalf("terminal detail = %+v", terminal.ErrorDetail)
	}
	lines := logged("model.request")
	host := strings.TrimPrefix(upstream.URL, "http://")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "provider=fixture api=") || !strings.Contains(lines[0], " host="+host+" ") || !strings.Contains(lines[0], " kind=server_error stage=http status=503 err=503 ") {
		t.Fatalf("lines = %q", lines)
	}
}

// The response body of an HTTP error can repeat what the user sent: it is
// not written to the log, with or without a provider message in it.
func TestModelRequestFailureLogLineLeavesOutTheResponseBody(t *testing.T) {
	logged := captureLogEvents(t)
	s := &Server{}
	const echoed = "the user's private prompt text"
	page := &ai.HTTPError{Status: "500 Internal Server Error", StatusCode: 500, Body: "<html>upstream failed while handling: " + echoed + "</html>"}
	s.logModelRequestFailure("p", nil, page, ai.ClassifyError(page), nil)
	echo := &ai.HTTPError{Status: "400 Bad Request", StatusCode: 400, Body: `{"error":{"message":"invalid request"},"request":{"messages":[{"role":"user","content":"` + echoed + `"}]}}`}
	s.logModelRequestFailure("p", nil, echo, ai.ClassifyError(echo), nil)

	lines := logged("model.request")
	if len(lines) != 2 || !strings.HasSuffix(lines[0], " status=500 err=500 Internal Server Error") || !strings.HasSuffix(lines[1], " status=400 err=400 Bad Request: invalid request") {
		t.Fatalf("lines = %q", lines)
	}
	for _, line := range lines {
		if strings.Contains(line, echoed) || strings.Contains(line, "messages") {
			t.Fatalf("line carries the response body: %q", line)
		}
	}
}

// The model.request line does not name the proxy the request went through.
func TestModelRequestFailureLogLineHidesTheProxy(t *testing.T) {
	logged := captureLogEvents(t)
	if err := netproxy.Set("http://log-user:log-pass-456@10.9.8.7:7890"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = netproxy.Set("direct") })
	settings := NewSettingsStore(&config.Config{Providers: map[string]config.Provider{
		"p": {API: ai.APIChatCompletions, BaseURL: "https://relay.example.com/v1", APIKey: "plain-provider-key-without-a-prefix", UseSystemProxy: true},
	}, Models: map[string]config.Model{}}, nil)
	s := &Server{settings: settings}
	err := &url.Error{Op: "Post", URL: "https://relay.example.com/v1/chat/completions", Err: &net.OpError{Op: "proxyconnect", Net: "tcp", Err: errors.New("dial tcp 10.9.8.7:7890: connect: connection refused")}}
	s.logModelRequestFailure("p", nil, err, ai.ClassifyError(err), nil)
	socks := &url.Error{Op: "Post", URL: "https://relay.example.com/v1/chat/completions", Err: errors.New("socks connect tcp 10.9.8.7:7890->relay.example.com:443: unknown error host unreachable")}
	s.logModelRequestFailure("p", nil, socks, ai.ErrorDetail{Kind: ai.FailureUnreachable, Stage: ai.StageProxy}, nil)

	lines := logged("model.request")
	if len(lines) != 2 || !strings.Contains(lines[0], " proxy=managed/proxy kind=unreachable stage=proxy ") || !strings.Contains(lines[0], "dial tcp [proxy]: connect: connection refused") || !strings.Contains(lines[1], "socks connect tcp [proxy]->relay.example.com:443") {
		t.Fatalf("lines = %q", lines)
	}
	for _, line := range lines {
		for _, hidden := range []string{"10.9.8.7", "7890", "log-user", "log-pass-456"} {
			if strings.Contains(line, hidden) {
				t.Fatalf("line names the proxy (%s): %q", hidden, line)
			}
		}
	}
}

// failingStreamClient is a model client whose turns end with err.
type failingStreamClient struct {
	settingsProviderTestClient
	err error
}

func (c *failingStreamClient) Clone() ai.Client { return c }
func (c *failingStreamClient) Stream(context.Context, ai.Request, func(string), func(string), func(string, string, string)) (ai.Message, ai.Usage, error) {
	return ai.Message{}, ai.Usage{}, c.err
}

// A run that fails for a reason that is not a model request (kind unknown)
// writes no model.request line.
func TestFailedRunWithoutAModelFailureLogsNoModelRequest(t *testing.T) {
	logged := captureLogEvents(t)
	store, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	backendServer, httpServer := startProviderBackend(t, store, t.TempDir(), &failingStreamClient{err: errors.New("tool runtime exploded")})
	defer func() {
		httpServer.Close()
		_ = backendServer.Close()
	}()
	sess := createTestSession(t, httpServer.URL)
	terminal, _ := runFailure(t, httpServer.URL, sess.ID, "not-a-model-failure")
	if terminal.ErrorDetail == nil || terminal.ErrorDetail.Kind != ai.FailureUnknown {
		t.Fatalf("terminal detail = %+v", terminal.ErrorDetail)
	}
	if lines := logged("model.request"); len(lines) != 0 {
		t.Fatalf("lines = %q", lines)
	}
}

// Keys are removed by shape from 32 characters on, while UUIDs and
// hyphenated names of that length stay readable.
func TestDiagnosticRedactorOpaqueTokens(t *testing.T) {
	redact := newDiagnosticRedactorFor(nil, "")
	for _, tc := range []struct {
		name, in, want string
	}{
		{"32 hex digits", "key 0123456789abcdef0123456789abcdef rejected", "key [redacted] rejected"},
		{"32 letters and digits", "key Zx9Kq2Lm8Np4Rt6Vw1Yb3Cd5Fg7Hj0Qs rejected", "key [redacted] rejected"},
		{"hex and a secret part", "key 0123456789abcdef0123456789abcdef.AbCdEfGh12345678 rejected", "key [redacted] rejected"},
		// Written in two parts: as one literal it reads as a real token to secret scanners.
		{"prefixed token", "key hf_" + "AbCdEfGhIjKlMnOpQrStUvWxYzAbCdEfGh rejected", "key [redacted] rejected"},
		{"40 characters with separators", "key abcd-efgh-ijkl-mnop-qrst-uvwx-yz01-2345-6789 rejected", "key [redacted] rejected"},
		{"uuid", "session 6f1c2a34-aaaa-4bbb-8ccc-1234567890ab closed", "session 6f1c2a34-aaaa-4bbb-8ccc-1234567890ab closed"},
		{"id with a uuid", "message assistant-error-6f1c2a34-aaaa-4bbb-8ccc-1234567890ab saved", "message assistant-error-6f1c2a34-aaaa-4bbb-8ccc-1234567890ab saved"},
		{"model name", "model claude-sonnet-4-5-20250929-thinking failed", "model claude-sonnet-4-5-20250929-thinking failed"},
		{"31 characters", "word 0123456789abcdef0123456789abcde kept", "word 0123456789abcdef0123456789abcde kept"},
	} {
		if got := redact.text(tc.in); got != tc.want {
			t.Errorf("%s: %q became %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

// What is removed as a literal: the key, the value an environment reference
// resolves to, and header values whose name says they are credentials —
// never by running a command, and not ordinary header values.
func TestDiagnosticSecrets(t *testing.T) {
	t.Setenv("PROBE_TEST_PROVIDER_KEY", "resolved-env-key-value")
	p := config.Provider{
		APIKey: "${PROBE_TEST_PROVIDER_KEY}",
		CustomHeaders: []config.CustomHeader{
			{Key: "Content-Type", Value: "application/json"},
			{Key: "anthropic-version", Value: "2023-06-01"},
			{Key: "X-Api-Key", Value: "header-key-123456"},
			{Key: "Authorization", Value: "Bearer header-bearer-1"},
		},
	}
	got := diagnosticSecrets(p)
	for _, want := range []string{"resolved-env-key-value", "header-key-123456", "Bearer header-bearer-1"} {
		if !slices.Contains(got, want) {
			t.Errorf("diagnosticSecrets lacks %q: %q", want, got)
		}
	}
	for _, unwanted := range []string{"application/json", "2023-06-01"} {
		if slices.Contains(got, unwanted) {
			t.Errorf("diagnosticSecrets removes the ordinary value %q", unwanted)
		}
	}
	if got := keyLiterals("$PROBE_TEST_PROVIDER_KEY"); !slices.Contains(got, "resolved-env-key-value") {
		t.Errorf("$VAR form: %q", got)
	}
	// The error message of a provider is cleaned with the resolved key too.
	if got := literalSecrets(p); !slices.Contains(got, "resolved-env-key-value") {
		t.Errorf("literalSecrets lacks the resolved key: %q", got)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	command := "!echo ran > " + marker
	if got := keyLiterals(command); len(got) != 1 || got[0] != command {
		t.Errorf("command form: %q", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the key command was run")
	}

	settings := NewSettingsStore(&config.Config{Providers: map[string]config.Provider{"p": p}, Models: map[string]config.Model{}}, nil)
	text := newDiagnosticRedactorFor((&Server{settings: settings}).allLiteralSecrets(), "").text("sent resolved-env-key-value as application/json for 2023-06-01")
	if text != "sent [redacted] as application/json for 2023-06-01" {
		t.Errorf("text = %q", text)
	}
}

// A literal that contains another is replaced whole.
func TestDiagnosticRedactorReplacesLongestLiteralsFirst(t *testing.T) {
	redact := newDiagnosticRedactorFor([]string{"short-key", "short-key-with-more"}, "")
	if got := redact.text("sent short-key-with-more and short-key"); got != "sent [redacted] and [redacted]" {
		t.Fatalf("text = %q", got)
	}
}
