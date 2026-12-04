package backend

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Stack-Cairn/K-brain/internal/imagelink"
	"github.com/Stack-Cairn/K-brain/internal/imagemcp"
	"github.com/Stack-Cairn/K-brain/internal/imaging"
	"github.com/Stack-Cairn/K-brain/internal/mcp"
)

// A discovery URL with a trailing slash passes imagelink.Read, so the tools
// must still reach the backend with it.
func TestAdvImageMCPTrailingSlashDiscoveryURL(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	if err := imagelink.Write(f.root, imagelink.Discovery{URL: f.http.URL + "/", ImageToken: f.server.image.RestrictedToken, MaxJobCount: 1, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	f.ok("image_list_projects", nil)
}

// A redirect from the loopback endpoint must never carry the token elsewhere.
func TestAdvImageMCPRedirectDoesNotForwardToken(t *testing.T) {
	var leaked atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"items":[]}`))
	}))
	defer other.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	f := newImageMCPFixture(t, mcp.GroupImage)
	if err := imagelink.Write(f.root, imagelink.Discovery{URL: redirector.URL, ImageToken: "secret", MaxJobCount: 1, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	if _, failure := f.call("image_list_projects", nil); failure == "" {
		t.Fatal("redirect was accepted as a success")
	}
	if leaked.Load() != 0 {
		t.Fatal("token forwarded across redirect")
	}
}

// An idempotency key the HTTP client cannot send must not be reported as
// "LiveAgent is not reachable": the backend is up and nothing was billed.
func TestAdvImageMCPInvalidIdempotencyKeyIsNotReportedAsUnreachable(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	_, failure := f.call("image_generate", map[string]any{"targetId": "it_test", "prompt": "x", "idempotencyKey": "bad\nkey"})
	if failure == "" {
		t.Fatal("invalid key accepted")
	}
	if strings.Contains(failure, "not reachable") {
		t.Fatalf("misleading failure: %q", failure)
	}
}

// Uploading a non-image local file must fail without echoing its contents.
func TestAdvImageMCPUploadRejectsNonImageWithoutEcho(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	src := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(src, []byte("TOP-SECRET-CONTENT-1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, failure := f.call("image_upload", map[string]any{"path": src})
	if failure == "" {
		t.Fatal("non-image upload succeeded")
	}
	if strings.Contains(failure, "TOP-SECRET") {
		t.Fatalf("contents echoed: %q", failure)
	}
	page, err := f.server.image.Store.ListProjects(context.Background(), imageTestScope(), imaging.PageRequest{Limit: 10})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("side effects: %v %v", page.Items, err)
	}
}

// image_save must refuse a directory or a symlink, with or without overwrite.
func TestAdvImageMCPSaveRefusesNonRegularTargets(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	src := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(src, imageTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	var asset imaging.ImageAsset
	_ = json.Unmarshal(f.ok("image_upload", map[string]any{"path": src})["asset"], &asset)
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, overwrite := range []bool{false, true} {
		if _, failure := f.call("image_save", map[string]any{"assetId": asset.ID, "path": sub, "overwrite": overwrite}); failure == "" {
			t.Fatalf("saved over a directory (overwrite=%v)", overwrite)
		}
	}
	victim := filepath.Join(dir, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.png")
	if err := os.Symlink(victim, link); err == nil {
		for _, overwrite := range []bool{false, true} {
			if _, failure := f.call("image_save", map[string]any{"assetId": asset.ID, "path": link, "overwrite": overwrite}); failure == "" {
				t.Fatalf("saved through a symlink (overwrite=%v)", overwrite)
			}
		}
		if got, _ := os.ReadFile(victim); string(got) != "keep" {
			t.Fatal("symlink target modified")
		}
	} else {
		t.Logf("symlink not available: %v", err)
	}
	// Different case of an existing name on a case-insensitive filesystem.
	existing := filepath.Join(dir, "Exists.png")
	if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, alias := range []string{filepath.Join(dir, "EXISTS.PNG"), filepath.Join(dir, "Exists.png."), filepath.Join(dir, "Exists.png ")} {
		_, failure := f.call("image_save", map[string]any{"assetId": asset.ID, "path": alias})
		if got, _ := os.ReadFile(existing); string(got) != "keep" {
			t.Fatalf("alias %q overwrote existing file (failure=%q)", alias, failure)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".image-save-*")); len(left) != 0 {
		t.Fatalf("staging files left behind: %v", left)
	}
}

// Concurrent saves of the same path without overwrite: exactly one wins.
func TestAdvImageMCPConcurrentSaveSamePath(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	src := filepath.Join(t.TempDir(), "a.png")
	if err := os.WriteFile(src, imageTestPNG(t), 0o600); err != nil {
		t.Fatal(err)
	}
	var asset imaging.ImageAsset
	_ = json.Unmarshal(f.ok("image_upload", map[string]any{"path": src})["asset"], &asset)
	for round := 0; round < 10; round++ {
		dst := filepath.Join(t.TempDir(), "out.png")
		var wins atomic.Int32
		done := make(chan struct{})
		for i := 0; i < 4; i++ {
			go func() {
				defer func() { done <- struct{}{} }()
				res, err := f.cs.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: "image_save", Arguments: map[string]any{"assetId": asset.ID, "path": dst}})
				if err == nil && !res.IsError {
					wins.Add(1)
				}
			}()
		}
		for i := 0; i < 4; i++ {
			<-done
		}
		if wins.Load() != 1 {
			t.Fatalf("round %d: %d saves succeeded", round, wins.Load())
		}
	}
}

// A truncated download must fail and leave neither the destination nor a temp file.
func TestAdvImageMCPTruncatedDownloadLeavesNothing(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("partial"))
	}))
	defer fake.Close()
	root := t.TempDir()
	if err := imagelink.Write(root, imagelink.Discovery{URL: fake.URL, ImageToken: "t", MaxJobCount: 1, PID: 1}); err != nil {
		t.Fatal(err)
	}
	save := imageMCPTool(t, root, "image_save")
	dir := t.TempDir()
	dst := filepath.Join(dir, "out.png")
	res, err := save(context.Background(), map[string]any{"assetId": "ia_x", "path": dst})
	if err != nil || !res.IsError {
		t.Fatalf("truncated save = %+v %v", res, err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left behind: %v", entries)
	}
}

// image_get_job's wait loop returns promptly when the caller cancels.
func TestAdvImageMCPGetJobWaitHonorsCancel(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"job":{"id":"ij_x","status":"running"}}`))
	}))
	defer fake.Close()
	root := t.TempDir()
	if err := imagelink.Write(root, imagelink.Discovery{URL: fake.URL, ImageToken: "t", MaxJobCount: 1, PID: 1}); err != nil {
		t.Fatal(err)
	}
	get := imageMCPTool(t, root, "image_get_job")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	res, err := get(ctx, map[string]any{"jobId": "ij_x", "waitSeconds": 300})
	if time.Since(start) > 3*time.Second {
		t.Fatalf("wait ignored cancel: %v", time.Since(start))
	}
	if err == nil && !res.IsError {
		t.Fatal("cancelled wait reported success")
	}
}

// Two kn mcp serve processes (two toolsets) generating at once share one
// backend: does each create its own "MCP" project?
func TestAdvImageMCPTwoServersShareDefaultProject(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	a := imageMCPTool(t, f.root, "image_generate")
	b := imageMCPTool(t, f.root, "image_generate")
	generate := func(gen func(context.Context, map[string]any) (*sdkmcp.CallToolResult, error)) string {
		res, err := gen(context.Background(), map[string]any{"targetId": "it_test", "prompt": "x"})
		if err != nil || res.IsError {
			t.Errorf("generate: %v %v", err, res)
			return ""
		}
		var out struct{ Job imaging.ImageJob }
		_ = json.Unmarshal([]byte(res.Content[0].(*sdkmcp.TextContent).Text), &out)
		return out.Job.ProjectID
	}
	// Two servers racing on the first call may each create "MCP". Neither is
	// deleted, because it may already hold a job, so nothing is lost...
	first := make(chan string, 2)
	for _, gen := range []func(context.Context, map[string]any) (*sdkmcp.CallToolResult, error){a, b} {
		go func() { first <- generate(gen) }()
	}
	for i := 0; i < 2; i++ {
		if _, err := f.server.image.Store.ReadProject(imageTestScope(), <-first); err != nil {
			t.Fatalf("the project of a job is gone: %v", err)
		}
	}
	page, err := f.server.image.Store.ListProjects(context.Background(), imageTestScope(), imaging.PageRequest{Limit: 30})
	if err != nil || len(page.Items) < 1 || len(page.Items) > 2 {
		t.Fatalf("projects = %d %v", len(page.Items), err)
	}
	// ...and from then on both servers file under the same project.
	if pa, pb := generate(a), generate(b); pa == "" || pa != pb {
		t.Fatalf("servers did not settle on one project: %q %q", pa, pb)
	}
	if again, _ := f.server.image.Store.ListProjects(context.Background(), imageTestScope(), imaging.PageRequest{Limit: 30}); len(again.Items) != len(page.Items) {
		t.Fatalf("later calls created more projects: %d -> %d", len(page.Items), len(again.Items))
	}
}

func imageMCPTool(t *testing.T, root, name string) func(context.Context, map[string]any) (*sdkmcp.CallToolResult, error) {
	t.Helper()
	for _, tool := range imagemcp.Tools(func() (string, error) { return root, nil }) {
		if tool.Def.Name == name {
			return func(ctx context.Context, args map[string]any) (*sdkmcp.CallToolResult, error) {
				raw, _ := json.Marshal(args)
				return tool.Handler(ctx, &sdkmcp.CallToolRequest{Params: &sdkmcp.CallToolParamsRaw{Name: name, Arguments: raw}})
			}
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}
