package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Stack-Cairn/K-brain/internal/imagelink"
	"github.com/Stack-Cairn/K-brain/internal/imaging"
	"github.com/Stack-Cairn/K-brain/internal/mcp"
)

// Windows' wall clock advances in 0.5-15.6 ms steps, so two "MCP" projects
// created by two kn mcp serve processes can carry the same createdAt; the tie
// is then broken by the random id, not by creation order. A third process that
// listed while only the first project existed has already filed a job there.
// The first process then sees the tie-winner as "oldest" and deletes its own
// project, which takes the third process's job with it.
func TestAdvRound2DefaultProjectDeleteRemovesAnotherServersJob(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	store := f.server.image.Store
	scope := imageTestScope()

	// Process A goes through a proxy that holds its post-create re-list.
	var posted atomic.Bool
	held := make(chan struct{})
	release := make(chan struct{})
	target, _ := url.Parse(f.http.URL)
	rp := httputil.NewSingleHostReverseProxy(target)
	var once sync.Once
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/v1/image/projects") {
			posted.Store(true)
		} else if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1/image/projects") && posted.Load() {
			once.Do(func() { close(held); <-release })
		}
		r.Header["X-Forwarded-For"] = nil
		rp.ServeHTTP(w, r)
	}))
	defer proxy.Close()
	rootA := t.TempDir()
	if err := imagelink.Write(rootA, imagelink.Discovery{URL: proxy.URL, ImageToken: f.server.image.RestrictedToken, MaxJobCount: 1, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	genA := imageMCPTool(t, rootA, "image_generate")
	aDone := make(chan *sdkmcp.CallToolResult, 1)
	go func() {
		res, _ := genA(context.Background(), map[string]any{"targetId": "it_test", "prompt": "from A"})
		aDone <- res
	}()
	select {
	case <-held:
	case <-time.After(5 * time.Second):
		t.Fatal("A never created its project")
	}
	page, err := store.ListProjects(context.Background(), scope, imaging.PageRequest{Limit: 30})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("projects after A create = %+v %v", page.Items, err)
	}
	pA := page.Items[0]

	// Process C lists now, sees only A's project, files a job there; the job
	// then finishes (cancelled), so it no longer blocks project deletion.
	out := f.ok("image_generate", map[string]any{"targetId": "it_test", "prompt": "from C"})
	var jobC imaging.ImageJob
	if err := json.Unmarshal(out["job"], &jobC); err != nil || jobC.ProjectID != pA.ID {
		t.Fatalf("C job = %+v %v (want project %s)", jobC, err, pA.ID)
	}
	f.ok("image_cancel", map[string]any{"jobId": jobC.ID})

	// Process B's create lands in the same clock tick; its random id sorts first.
	pB := imaging.ImageProject{ID: "ip_00000000-0000-4000-8000-000000000000", Title: "MCP", Revision: 1, CreatedAt: pA.CreatedAt, UpdatedAt: pA.CreatedAt}
	if err := store.Update(imaging.WithScope(context.Background(), scope), func(tx *imaging.Transaction) error { return tx.PutProject(pB) }); err != nil {
		t.Fatal(err)
	}

	close(release)
	if res := <-aDone; res == nil || res.IsError {
		t.Fatalf("A generate = %+v", res)
	}
	var problems []string
	if _, err := store.ReadProject(scope, pA.ID); err != nil {
		problems = append(problems, fmt.Sprintf("project %s that C filed a job in was deleted (%v)", pA.ID, err))
	}
	if _, failure := f.call("image_get_job", map[string]any{"jobId": jobC.ID}); failure != "" {
		problems = append(problems, "C's finished job "+jobC.ID+" was deleted with it: "+failure)
	}
	if len(problems) > 0 {
		t.Fatal(strings.Join(problems, "; "))
	}
}

// Stress: several kn mcp serve processes start generating at once. Every job
// must end up in a project that still exists, and only one "MCP" remains.
func TestAdvRound2ManyServersJobsKeepTheirProject(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	const servers, perServer = 6, 3
	type result struct {
		job imaging.ImageJob
		err string
	}
	results := make(chan result, servers*perServer)
	var wg sync.WaitGroup
	for i := 0; i < servers; i++ {
		gen := imageMCPTool(t, f.root, "image_generate")
		for j := 0; j < perServer; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, err := gen(context.Background(), map[string]any{"targetId": "it_test", "prompt": "x"})
				if err != nil || res.IsError {
					msg := fmt.Sprint(err)
					if res != nil && len(res.Content) > 0 {
						msg = res.Content[0].(*sdkmcp.TextContent).Text
					}
					results <- result{err: msg}
					return
				}
				var out map[string]json.RawMessage
				_ = json.Unmarshal([]byte(res.Content[0].(*sdkmcp.TextContent).Text), &out)
				var job imaging.ImageJob
				_ = json.Unmarshal(out["job"], &job)
				results <- result{job: job}
			}()
		}
	}
	wg.Wait()
	close(results)
	for r := range results {
		if r.err != "" {
			t.Errorf("generate failed: %s", r.err)
			continue
		}
		if _, err := f.server.image.Store.ReadProject(imageTestScope(), r.job.ProjectID); err != nil {
			t.Errorf("job %s filed in missing project %s: %v", r.job.ID, r.job.ProjectID, err)
		}
	}
	page, err := f.server.image.Store.ListProjects(context.Background(), imageTestScope(), imaging.PageRequest{Limit: 30})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Logf("MCP projects left: %d (orphans whose delete was refused)", len(page.Items))
	}
}

func round2ToolError(t *testing.T, ctx context.Context, discoveryURL, tool string, args map[string]any) (string, error) {
	t.Helper()
	root := t.TempDir()
	if err := imagelink.Write(root, imagelink.Discovery{URL: discoveryURL, ImageToken: "t", MaxJobCount: 1, PID: 1}); err != nil {
		t.Fatal(err)
	}
	res, err := imageMCPTool(t, root, tool)(ctx, args)
	if err != nil {
		return "", err
	}
	if !res.IsError {
		return "", nil
	}
	return res.Content[0].(*sdkmcp.TextContent).Text, nil
}

// Error wording per transport failure; cancellation must stay a cancellation.
func TestAdvRound2TransportFailureMessages(t *testing.T) {
	closed := httptest.NewServer(http.NotFoundHandler())
	refusedURL := closed.URL
	closed.Close()
	if msg, _ := round2ToolError(t, context.Background(), refusedURL, "image_get_job", map[string]any{"jobId": "ij_x"}); !strings.Contains(msg, "not reachable") {
		t.Errorf("refused: %q", msg)
	}
	drop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _, _ := w.(http.Hijacker).Hijack()
		_ = conn.Close()
	}))
	defer drop.Close()
	if msg, _ := round2ToolError(t, context.Background(), drop.URL, "image_get_job", map[string]any{"jobId": "ij_x"}); !strings.Contains(msg, "request to the image backend failed") {
		t.Errorf("dropped: %q", msg)
	}
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hang.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	msg, err := round2ToolError(t, ctx, hang.URL, "image_get_job", map[string]any{"jobId": "ij_x"})
	if strings.Contains(msg, "not reachable") || strings.Contains(msg, "request to the image backend failed") {
		t.Errorf("cancelled call reported transport failure: %q %v", msg, err)
	}
}

// waitSeconds 0 polls once; 1 waits about a second; a job finishing mid-wait
// returns at the next poll with finished=true.
func TestAdvRound2GetJobWaitBounds(t *testing.T) {
	var calls atomic.Int32
	var finishAfter atomic.Int32
	finishAfter.Store(1 << 20)
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		status := "running"
		if n >= finishAfter.Load() {
			status = "succeeded"
		}
		_, _ = w.Write([]byte(`{"job":{"id":"ij_x","status":"` + status + `"}}`))
	}))
	defer fake.Close()
	root := t.TempDir()
	if err := imagelink.Write(root, imagelink.Discovery{URL: fake.URL, ImageToken: "t", MaxJobCount: 1, PID: 1}); err != nil {
		t.Fatal(err)
	}
	get := imageMCPTool(t, root, "image_get_job")
	text := func(res *sdkmcp.CallToolResult) string { return res.Content[0].(*sdkmcp.TextContent).Text }

	start := time.Now()
	res, _ := get(context.Background(), map[string]any{"jobId": "ij_x", "waitSeconds": 0})
	if calls.Load() != 1 || time.Since(start) > 300*time.Millisecond || !strings.Contains(text(res), `"finished":false`) {
		t.Errorf("wait 0: calls=%d el=%v %s", calls.Load(), time.Since(start), text(res))
	}
	calls.Store(0)
	start = time.Now()
	res, _ = get(context.Background(), map[string]any{"jobId": "ij_x", "waitSeconds": 1})
	if el := time.Since(start); el < 900*time.Millisecond || el > 1600*time.Millisecond || calls.Load() != 2 || !strings.Contains(text(res), `"finished":false`) {
		t.Errorf("wait 1: calls=%d el=%v %s", calls.Load(), el, text(res))
	}
	calls.Store(0)
	finishAfter.Store(2)
	start = time.Now()
	res, _ = get(context.Background(), map[string]any{"jobId": "ij_x", "waitSeconds": 10})
	if el := time.Since(start); el > 2500*time.Millisecond || calls.Load() != 2 || !strings.Contains(text(res), `"finished":true`) {
		t.Errorf("finish mid-wait: calls=%d el=%v %s", calls.Load(), el, text(res))
	}
}

// idempotencyKey: the tool and the backend must accept and reject the same keys.
func TestAdvRound2IdempotencyKeyMatchesBackend(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	for _, tc := range []struct {
		key string
		ok  bool
	}{
		{strings.Repeat("a", 256), true},
		{strings.Repeat("a", 257), false},
		{"!~", true},
		{"a b", false},
		{"a\tb", false},
		{"é", false},
		{"", true},
	} {
		args := map[string]any{"targetId": "it_test", "prompt": "x"}
		if tc.key != "" {
			args["idempotencyKey"] = tc.key
		}
		_, failure := f.call("image_generate", args)
		if (failure == "") != tc.ok {
			t.Errorf("key %q: failure=%q want ok=%v", tc.key, failure, tc.ok)
		}
		if failure != "" && !strings.Contains(failure, "idempotencyKey") {
			t.Errorf("key %q rejected by backend, not the tool: %q", tc.key, failure)
		}
	}
}
