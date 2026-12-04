package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Stack-Cairn/K-brain/internal/imagelink"
	"github.com/Stack-Cairn/K-brain/internal/imaging"
	"github.com/Stack-Cairn/K-brain/internal/mcp"
)

// imageMCPFixture wires the pieces the way the binaries do: a backend serving
// HTTP on loopback, its discovery file in a data root, and `kn mcp serve
// --tools image` reading that root. Only the stdio pipe is replaced.
type imageMCPFixture struct {
	t      *testing.T
	server *Server
	http   *httptest.Server
	root   string
	cs     *sdkmcp.ClientSession
}

func newImageMCPFixture(t *testing.T, groups ...string) *imageMCPFixture {
	t.Helper()
	f := &imageMCPFixture{t: t, server: imageRestrictedFixture(t), root: t.TempDir()}
	f.http = httptest.NewServer(f.server)
	t.Cleanup(f.http.Close)
	f.publish()
	srv, err := mcp.NewServer("test", mcp.ServeOptions{Groups: groups, DataDir: f.root})
	if err != nil {
		t.Fatal(err)
	}
	serverSide, clientSide := sdkmcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if _, err = srv.Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	f.cs, err = sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.cs.Close() })
	return f
}

func (f *imageMCPFixture) publish() {
	f.t.Helper()
	err := imagelink.Write(f.root, imagelink.Discovery{URL: f.http.URL, ImageToken: f.server.image.RestrictedToken, MaxJobCount: f.server.image.RestrictedMaxJobCount, PID: os.Getpid(), Version: "test"})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *imageMCPFixture) call(name string, args map[string]any) (map[string]json.RawMessage, string) {
	f.t.Helper()
	res, err := f.cs.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		f.t.Fatalf("%s: %v", name, err)
	}
	text := res.Content[0].(*sdkmcp.TextContent).Text
	if res.IsError {
		return nil, text
	}
	out := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		f.t.Fatalf("%s returned %q", name, text)
	}
	return out, ""
}

func (f *imageMCPFixture) ok(name string, args map[string]any) map[string]json.RawMessage {
	f.t.Helper()
	out, failure := f.call(name, args)
	if failure != "" {
		f.t.Fatalf("%s: %s", name, failure)
	}
	return out
}

func imageTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := 0; i < 8; i++ {
		img.Set(i, i, color.RGBA{R: 200, G: uint8(i * 30), B: 40, A: 255})
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestImageMCPServesOnlyImageTools(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	list, err := f.cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
		if !strings.HasPrefix(tool.Name, "image_") {
			t.Fatalf("unexpected tool %q", tool.Name)
		}
	}
	if len(names) != 7 {
		t.Fatalf("image tools = %v", names)
	}
	both := newImageMCPFixture(t, mcp.GroupCode, mcp.GroupImage)
	if list, err = both.cs.ListTools(context.Background(), nil); err != nil || len(list.Tools) != 15 {
		t.Fatalf("code,image tools = %d %v", len(list.Tools), err)
	}
}

func TestImageMCPUploadGenerateSaveRoundTrip(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	original := imageTestPNG(t)
	src := filepath.Join(t.TempDir(), "reference.png")
	if err := os.WriteFile(src, original, 0o600); err != nil {
		t.Fatal(err)
	}

	targets := f.ok("image_list_targets", nil)
	if string(targets["maxCountPerCall"]) != "1" {
		t.Fatalf("targets = %v", targets)
	}

	var asset imaging.ImageAsset
	if err := json.Unmarshal(f.ok("image_upload", map[string]any{"path": src})["asset"], &asset); err != nil || asset.ID == "" || asset.MIME != "image/png" {
		t.Fatalf("upload asset = %+v %v", asset, err)
	}

	out := f.ok("image_generate", map[string]any{"targetId": "it_test", "prompt": "a red line"})
	var job imaging.ImageJob
	var key string
	if json.Unmarshal(out["job"], &job) != nil || json.Unmarshal(out["idempotencyKey"], &key) != nil || job.ID == "" || !strings.HasPrefix(key, "mcp-") {
		t.Fatalf("generate = %v", out)
	}
	if job.Request.Count != 1 || job.Request.Operation != "generate" {
		t.Fatalf("job request = %+v", job.Request)
	}
	// The job is filed under the "MCP" project in the desktop owner's scope,
	// which is what makes it show up in LiveAgent.
	project, err := f.server.image.Store.ReadProject(imageTestScope(), job.ProjectID)
	if err != nil || project.Title != "MCP" {
		t.Fatalf("project = %+v %v", project, err)
	}

	// Retrying with the returned key replays the job instead of billing again.
	replay := f.ok("image_generate", map[string]any{"targetId": "it_test", "prompt": "a red line", "idempotencyKey": key})
	var replayed imaging.ImageJob
	if json.Unmarshal(replay["job"], &replayed) != nil || replayed.ID != job.ID || string(replay["replayed"]) != "true" {
		t.Fatalf("replay = %v", replay)
	}
	// A second job reuses the project rather than creating another "MCP".
	f.ok("image_generate", map[string]any{"targetId": "it_test", "prompt": "another"})
	projects, err := f.server.image.Store.ListProjects(context.Background(), imageTestScope(), imaging.PageRequest{Limit: 30})
	if err != nil || len(projects.Items) != 1 {
		t.Fatalf("projects = %+v %v", projects.Items, err)
	}

	status := f.ok("image_get_job", map[string]any{"jobId": job.ID})
	if string(status["finished"]) != "false" {
		t.Fatalf("get_job = %v", status)
	}
	cancelled := f.ok("image_cancel", map[string]any{"jobId": job.ID})
	if json.Unmarshal(cancelled["job"], &job) != nil || job.Status != imaging.JobCancelled {
		t.Fatalf("cancel = %v", cancelled)
	}
	if status = f.ok("image_get_job", map[string]any{"jobId": job.ID, "waitSeconds": 5}); string(status["finished"]) != "true" {
		t.Fatalf("get_job after cancel = %v", status)
	}

	dst := filepath.Join(t.TempDir(), "saved.png")
	f.ok("image_save", map[string]any{"assetId": asset.ID, "path": dst})
	if saved, err := os.ReadFile(dst); err != nil || !bytes.Equal(saved, original) {
		t.Fatalf("saved file differs: %v", err)
	}
	if _, failure := f.call("image_save", map[string]any{"assetId": asset.ID, "path": dst}); !strings.Contains(failure, "already exists") {
		t.Fatalf("second save = %q", failure)
	}
	if err := os.WriteFile(dst, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.ok("image_save", map[string]any{"assetId": asset.ID, "path": dst, "overwrite": true})
	if saved, _ := os.ReadFile(dst); !bytes.Equal(saved, original) {
		t.Fatal("overwrite did not replace the file")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dst), ".image-save-*")); len(left) != 0 {
		t.Fatalf("staging files left behind: %v", left)
	}
}

func TestImageMCPRefusesWhatTheTokenMayNotDo(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	if _, failure := f.call("image_generate", map[string]any{"targetId": "it_test", "prompt": "x", "count": 2}); !strings.Contains(failure, "exceeds the limit of 1") {
		t.Fatalf("count 2 = %q", failure)
	}
	if page, err := f.server.image.Store.ListJobs(context.Background(), imageTestScope(), "", imaging.PageRequest{Limit: 30}); err != nil || len(page.Items) != 0 {
		t.Fatalf("over-limit call created jobs: %v %v", page.Items, err)
	}
	// Ids are path segments; they must not be able to reach another route.
	for _, id := range []string{"../settings", "x/cancel", "..", "a?b", ""} {
		if _, failure := f.call("image_get_job", map[string]any{"jobId": id}); !strings.Contains(failure, "not a valid id") {
			t.Fatalf("jobId %q = %q", id, failure)
		}
		if _, failure := f.call("image_save", map[string]any{"assetId": id, "path": filepath.Join(t.TempDir(), "x.png")}); !strings.Contains(failure, "not a valid id") {
			t.Fatalf("assetId %q = %q", id, failure)
		}
	}
	if _, failure := f.call("image_upload", map[string]any{"path": "relative.png"}); !strings.Contains(failure, "absolute") {
		t.Fatalf("relative upload = %q", failure)
	}
	if _, failure := f.call("image_generate", map[string]any{"targetId": "it_test", "prompt": "x", "confirmPaid": true}); !strings.Contains(failure, "invalid arguments") {
		t.Fatalf("unknown argument = %q", failure)
	}
}

func TestImageMCPFollowsBackendRestart(t *testing.T) {
	f := newImageMCPFixture(t, mcp.GroupImage)
	f.ok("image_list_projects", nil)

	// LiveAgent quits: the file is gone, and the tool says what to do.
	imagelink.Remove(f.root, os.Getpid())
	if _, failure := f.call("image_list_projects", nil); !strings.Contains(failure, "LiveAgent is not running") {
		t.Fatalf("no backend = %q", failure)
	}
	// A crashed backend leaves its file behind; the port no longer answers.
	f.publish()
	f.http.Close()
	if _, failure := f.call("image_list_projects", nil); !strings.Contains(failure, "not reachable") {
		t.Fatalf("stale file = %q", failure)
	}
	// LiveAgent starts again on a new port with a new token; the same MCP
	// session keeps working without being reconfigured.
	f.server.image.RestrictedToken = "token-after-restart"
	f.http = httptest.NewServer(f.server)
	t.Cleanup(f.http.Close)
	f.publish()
	f.ok("image_list_projects", nil)
}
