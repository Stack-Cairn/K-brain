package imagemcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Stack-Cairn/K-brain/internal/imagelink"
)

const (
	// DefaultProjectTitle is where jobs land when the caller names no project.
	DefaultProjectTitle = "MCP"
	uploadLimit         = 20 << 20
	saveLimit           = 256 << 20
	maxWaitSeconds      = 300
)

// Tool pairs an MCP tool definition with its handler.
type Tool struct {
	Def     *sdkmcp.Tool
	Handler sdkmcp.ToolHandler
}

type toolset struct {
	c         *client
	projectMu sync.Mutex
	pollEvery time.Duration
}

// Tools returns the image tools. root resolves the LiveAgent data directory
// that holds the backend's discovery file; it is consulted on every call.
func Tools(root func() (string, error)) []Tool {
	t := &toolset{c: newClient(root), pollEvery: 1500 * time.Millisecond}
	yes, no := true, false
	object := func(required []string, props map[string]any) map[string]any {
		schema := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		return schema
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	return []Tool{
		{&sdkmcp.Tool{Name: "image_list_targets", Description: "List the image generation targets configured in LiveAgent. Each target reports its id, supported operations, parameter definitions and limits (maxCount, maxInputs). Call this first to choose a targetId and valid parameters.",
			Annotations: &sdkmcp.ToolAnnotations{Title: "List image targets", ReadOnlyHint: true, OpenWorldHint: &no},
			InputSchema: object(nil, map[string]any{})}, wrap(t.listTargets)},
		{&sdkmcp.Tool{Name: "image_list_projects", Description: "List LiveAgent image projects (id and title). Jobs are grouped by project in the LiveAgent image workspace.",
			Annotations: &sdkmcp.ToolAnnotations{Title: "List image projects", ReadOnlyHint: true, OpenWorldHint: &no},
			InputSchema: object(nil, map[string]any{"cursor": str("nextCursor from a previous page")})}, wrap(t.listProjects)},
		{&sdkmcp.Tool{Name: "image_upload", Description: "Upload a local image file (up to 20 MB) to LiveAgent so it can be used as a job input. Returns the asset; pass asset.id in image_generate inputs.",
			Annotations: &sdkmcp.ToolAnnotations{Title: "Upload image", DestructiveHint: &no, OpenWorldHint: &no},
			InputSchema: object([]string{"path"}, map[string]any{"path": str("absolute path of the image file to upload")})}, wrap(t.upload)},
		{&sdkmcp.Tool{Name: "image_generate", Description: "Start an image generation job in LiveAgent. THIS CALLS A PAID PROVIDER and is billed to the user's account; do not retry blindly — to retry safely, repeat the call with the idempotencyKey that was returned. Returns at once with a queued job; poll it with image_get_job. Images per call are limited by the backend (default 1).",
			Annotations: &sdkmcp.ToolAnnotations{Title: "Generate image (billed)", DestructiveHint: &no, OpenWorldHint: &yes},
			InputSchema: object([]string{"targetId", "prompt"}, map[string]any{
				"targetId":  str("target id from image_list_targets"),
				"prompt":    str("what to generate"),
				"operation": str("operation supported by the target; defaults to \"generate\". Operations other than generate need inputs"),
				"inputs": map[string]any{"type": "array", "description": "uploaded or previously generated assets to work from", "items": object([]string{"assetId", "role"}, map[string]any{
					"assetId": str("asset id from image_upload or a finished job"),
					"role":    map[string]any{"type": "string", "enum": []string{"source", "reference", "mask"}},
				})},
				"parameters":     map[string]any{"type": "object", "description": "target parameters exactly as defined by image_list_targets (size, quality, ...)"},
				"count":          map[string]any{"type": "integer", "minimum": 1, "description": "images to produce; defaults to 1 and may not exceed the backend limit"},
				"projectId":      str("project to file the job under; omitted, a project titled \"MCP\" is used (created if missing)"),
				"parentAssetId":  str("input asset this result derives from"),
				"idempotencyKey": str("reuse the key from an earlier call to retry it without being billed twice"),
			})}, wrap(t.generate)},
		{&sdkmcp.Tool{Name: "image_get_job", Description: "Read an image job: status, per-item errors and assetIds of finished images. With waitSeconds it waits until the job finishes or the time runs out (the job keeps running either way). Finished statuses: succeeded, partial_succeeded, failed, cancelled, result_unknown.",
			Annotations: &sdkmcp.ToolAnnotations{Title: "Get image job", ReadOnlyHint: true, OpenWorldHint: &no},
			InputSchema: object([]string{"jobId"}, map[string]any{
				"jobId":       str("job id from image_generate"),
				"waitSeconds": map[string]any{"type": "integer", "minimum": 0, "maximum": maxWaitSeconds, "description": "how long to wait for the job to finish; default 0"},
			})}, wrap(t.getJob)},
		{&sdkmcp.Tool{Name: "image_save", Description: "Save a generated or uploaded image asset to a local file. Refuses to replace an existing file unless overwrite is true.",
			Annotations: &sdkmcp.ToolAnnotations{Title: "Save image to disk", DestructiveHint: &yes, IdempotentHint: true, OpenWorldHint: &no},
			InputSchema: object([]string{"assetId", "path"}, map[string]any{
				"assetId":   str("asset id from a job's assetIds"),
				"path":      str("absolute destination file path; its directory must exist"),
				"overwrite": map[string]any{"type": "boolean", "description": "replace an existing file; default false"},
			})}, wrap(t.save)},
		{&sdkmcp.Tool{Name: "image_cancel", Description: "Ask LiveAgent to cancel an image job. A job already submitted to the provider may still be billed; the returned job reports cancelEffect.",
			Annotations: &sdkmcp.ToolAnnotations{Title: "Cancel image job", DestructiveHint: &yes, IdempotentHint: true, OpenWorldHint: &no},
			InputSchema: object([]string{"jobId"}, map[string]any{"jobId": str("job id from image_generate")})}, wrap(t.cancel)},
	}
}

// wrap turns a tool function into an MCP handler. Failures are tool results
// with IsError set, so the model can read them and correct its call.
func wrap(fn func(context.Context, json.RawMessage) (any, error)) sdkmcp.ToolHandler {
	return func(ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
		out, err := fn(ctx, req.Params.Arguments)
		if err != nil {
			return &sdkmcp.CallToolResult{IsError: true, Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "Error: " + err.Error()}}}, nil
		}
		raw, err := json.Marshal(out)
		if err != nil {
			return nil, err
		}
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: string(raw)}}}, nil
	}
}

func decode(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		raw = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("invalid arguments: %v", err)
	}
	return nil
}

func checkID(name, id string) error {
	if !idPattern.MatchString(id) {
		return fmt.Errorf("%s is not a valid id", name)
	}
	return nil
}

func (t *toolset) listTargets(ctx context.Context, raw json.RawMessage) (any, error) {
	if err := decode(raw, &struct{}{}); err != nil {
		return nil, err
	}
	d, err := t.c.discover()
	if err != nil {
		return nil, err
	}
	out, err := t.c.json(ctx, d, http.MethodGet, "targets", nil, nil)
	if err != nil {
		return nil, err
	}
	out["maxCountPerCall"], _ = json.Marshal(d.MaxJobCount)
	return out, nil
}

func (t *toolset) listProjects(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Cursor string `json:"cursor"`
	}
	if err := decode(raw, &in); err != nil {
		return nil, err
	}
	d, err := t.c.discover()
	if err != nil {
		return nil, err
	}
	return t.c.json(ctx, d, http.MethodGet, projectsPath(in.Cursor), nil, nil)
}

func projectsPath(cursor string) string {
	q := url.Values{"limit": {"100"}}
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	return "projects?" + q.Encode()
}

func (t *toolset) upload(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		Path string `json:"path"`
	}
	if err := decode(raw, &in); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(in.Path) {
		return nil, errors.New("path must be absolute")
	}
	info, err := os.Stat(in.Path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("path is not a readable file")
	}
	if info.Size() > uploadLimit {
		return nil, errors.New("file is larger than the 20 MB upload limit")
	}
	data, err := os.ReadFile(in.Path)
	if err != nil {
		return nil, errors.New("path is not a readable file")
	}
	if len(data) > uploadLimit {
		return nil, errors.New("file is larger than the 20 MB upload limit")
	}
	d, err := t.c.discover()
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	// The backend sniffs the real type; the name only labels the part.
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="file"; filename="upload"`)
	header.Set("Content-Type", http.DetectContentType(data))
	part, err := form.CreatePart(header)
	if err == nil {
		_, err = part.Write(data)
	}
	if err == nil {
		err = form.Close()
	}
	if err != nil {
		return nil, err
	}
	resp, err := t.c.send(ctx, d, http.MethodPost, "assets", &body, map[string]string{"Content-Type": form.FormDataContentType(), "Accept": "application/json"})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out := map[string]json.RawMessage{}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJSONBytes)).Decode(&out); err != nil {
		return nil, errors.New("image backend response is not a JSON object")
	}
	delete(out, "version")
	return out, nil
}

type generateInput struct {
	TargetID  string `json:"targetId"`
	Prompt    string `json:"prompt"`
	Operation string `json:"operation"`
	Inputs    []struct {
		AssetID string `json:"assetId"`
		Role    string `json:"role"`
	} `json:"inputs"`
	Parameters     map[string]any `json:"parameters"`
	Count          *int           `json:"count"`
	ProjectID      string         `json:"projectId"`
	ParentAssetID  string         `json:"parentAssetId"`
	IdempotencyKey string         `json:"idempotencyKey"`
}

func (t *toolset) generate(ctx context.Context, raw json.RawMessage) (any, error) {
	var in generateInput
	if err := decode(raw, &in); err != nil {
		return nil, err
	}
	if in.TargetID == "" || in.Prompt == "" {
		return nil, errors.New("targetId and prompt are required")
	}
	count := 1
	if in.Count != nil {
		count = *in.Count
	}
	if count < 1 {
		return nil, errors.New("count must be at least 1")
	}
	d, err := t.c.discover()
	if err != nil {
		return nil, err
	}
	// The backend enforces the same limit; refusing here keeps the reason readable.
	if count > d.MaxJobCount {
		return nil, fmt.Errorf("count %d exceeds the limit of %d image(s) per call; the user can raise it with the backend option -image-token-max-count", count, d.MaxJobCount)
	}
	key := in.IdempotencyKey
	// Same rule as the backend: a header-safe token of visible ASCII.
	if len(key) > 256 || strings.IndexFunc(key, func(c rune) bool { return c < 33 || c > 126 }) >= 0 {
		return nil, errors.New("idempotencyKey must be 1-256 visible ASCII characters without spaces")
	}
	if key == "" {
		var b [16]byte
		if _, err := rand.Read(b[:]); err != nil {
			return nil, err
		}
		key = "mcp-" + hex.EncodeToString(b[:])
	}
	projectID := in.ProjectID
	if projectID == "" {
		if projectID, err = t.defaultProject(ctx, d); err != nil {
			return nil, err
		}
	}
	body := map[string]any{"projectId": projectID, "targetId": in.TargetID, "operation": in.Operation, "prompt": in.Prompt, "inputs": in.Inputs, "parameters": in.Parameters, "count": count}
	if in.Operation == "" {
		body["operation"] = "generate"
	}
	if in.Inputs == nil {
		body["inputs"] = []any{}
	}
	if in.Parameters == nil {
		body["parameters"] = map[string]any{}
	}
	if in.ParentAssetID != "" {
		body["parentAssetId"] = in.ParentAssetID
	}
	out, err := t.c.json(ctx, d, http.MethodPost, "jobs", body, map[string]string{"Idempotency-Key": key})
	if err != nil {
		return nil, fmt.Errorf("%v [idempotencyKey %s]", err, key)
	}
	out["idempotencyKey"], _ = json.Marshal(key)
	return out, nil
}

// defaultProject finds the project titled "MCP" or creates it. The lock covers
// parallel calls in this process. Another kn mcp serve may create one at the
// same moment, so after creating, both sides settle on the oldest and the
// newer, still empty one is removed.
func (t *toolset) defaultProject(ctx context.Context, d imagelink.Discovery) (string, error) {
	t.projectMu.Lock()
	defer t.projectMu.Unlock()
	existing, err := t.defaultProjects(ctx, d)
	if err != nil {
		return "", err
	}
	if len(existing) > 0 {
		return existing[0], nil
	}
	out, err := t.c.json(ctx, d, http.MethodPost, "projects", map[string]any{"title": DefaultProjectTitle}, nil)
	if err != nil {
		return "", err
	}
	var project struct{ ID string }
	if err := json.Unmarshal(out["project"], &project); err != nil || project.ID == "" {
		return "", errors.New("image backend did not return the new project")
	}
	existing, err = t.defaultProjects(ctx, d)
	if err != nil || len(existing) == 0 || existing[0] == project.ID {
		return project.ID, nil
	}
	if checkID("projectId", project.ID) == nil {
		_, _ = t.c.json(ctx, d, http.MethodDelete, "projects/"+project.ID, nil, nil)
	}
	return existing[0], nil
}

// defaultProjects lists the ids of projects titled "MCP", oldest first.
func (t *toolset) defaultProjects(ctx context.Context, d imagelink.Discovery) ([]string, error) {
	type project struct {
		ID, Title string
		CreatedAt time.Time
	}
	var found []project
	cursor := ""
	for page := 0; page < 50; page++ {
		out, err := t.c.json(ctx, d, http.MethodGet, projectsPath(cursor), nil, nil)
		if err != nil {
			return nil, err
		}
		var items []project
		if err := json.Unmarshal(out["items"], &items); err != nil {
			return nil, errors.New("image backend returned an unreadable project list")
		}
		for _, p := range items {
			if p.Title == DefaultProjectTitle {
				found = append(found, p)
			}
		}
		cursor = ""
		_ = json.Unmarshal(out["nextCursor"], &cursor)
		if cursor == "" {
			break
		}
	}
	sort.Slice(found, func(i, j int) bool {
		if !found[i].CreatedAt.Equal(found[j].CreatedAt) {
			return found[i].CreatedAt.Before(found[j].CreatedAt)
		}
		return found[i].ID < found[j].ID
	})
	ids := make([]string, len(found))
	for i, p := range found {
		ids[i] = p.ID
	}
	return ids, nil
}

func jobFinished(status string) bool {
	switch status {
	case "succeeded", "partial_succeeded", "failed", "cancelled", "result_unknown":
		return true
	}
	return false
}

func (t *toolset) getJob(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		JobID       string `json:"jobId"`
		WaitSeconds int    `json:"waitSeconds"`
	}
	if err := decode(raw, &in); err != nil {
		return nil, err
	}
	if err := checkID("jobId", in.JobID); err != nil {
		return nil, err
	}
	if in.WaitSeconds < 0 || in.WaitSeconds > maxWaitSeconds {
		return nil, fmt.Errorf("waitSeconds must be between 0 and %d", maxWaitSeconds)
	}
	deadline := time.Now().Add(time.Duration(in.WaitSeconds) * time.Second)
	for {
		d, err := t.c.discover()
		if err != nil {
			return nil, err
		}
		out, err := t.c.json(ctx, d, http.MethodGet, "jobs/"+in.JobID, nil, nil)
		if err != nil {
			return nil, err
		}
		var job struct{ Status string }
		_ = json.Unmarshal(out["job"], &job)
		finished := jobFinished(job.Status)
		remaining := time.Until(deadline)
		if finished || remaining <= 0 {
			delete(out, "firstAvailableSeq")
			delete(out, "lastEventSeq")
			out["finished"], _ = json.Marshal(finished)
			return out, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(min(t.pollEvery, remaining)):
		}
	}
}

func (t *toolset) cancel(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		JobID string `json:"jobId"`
	}
	if err := decode(raw, &in); err != nil {
		return nil, err
	}
	if err := checkID("jobId", in.JobID); err != nil {
		return nil, err
	}
	d, err := t.c.discover()
	if err != nil {
		return nil, err
	}
	return t.c.json(ctx, d, http.MethodPost, "jobs/"+in.JobID+"/cancel", nil, nil)
}

func (t *toolset) save(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct {
		AssetID   string `json:"assetId"`
		Path      string `json:"path"`
		Overwrite bool   `json:"overwrite"`
	}
	if err := decode(raw, &in); err != nil {
		return nil, err
	}
	if err := checkID("assetId", in.AssetID); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(in.Path) {
		return nil, errors.New("path must be absolute")
	}
	dir := filepath.Dir(in.Path)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, errors.New("the destination directory does not exist")
	}
	if info, err := os.Lstat(in.Path); err == nil {
		if !info.Mode().IsRegular() {
			return nil, errors.New("path exists and is not a regular file")
		}
		if !in.Overwrite {
			return nil, errors.New("path already exists; pass overwrite to replace it")
		}
	}
	d, err := t.c.discover()
	if err != nil {
		return nil, err
	}
	resp, err := t.c.send(ctx, d, http.MethodGet, "assets/"+in.AssetID+"/content", nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Stage beside the destination so a failed download never leaves a partial image.
	f, err := os.CreateTemp(dir, ".image-save-*")
	if err != nil {
		return nil, errors.New("cannot write to the destination directory")
	}
	temp := f.Name()
	defer os.Remove(temp)
	n, err := io.Copy(f, io.LimitReader(resp.Body, saveLimit+1))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, errors.New("the image could not be downloaded completely")
	}
	if n > saveLimit {
		return nil, errors.New("the image is larger than the 256 MB save limit")
	}
	_ = os.Chmod(temp, 0o644)
	if in.Overwrite {
		err = os.Rename(temp, in.Path)
	} else if err = os.Link(temp, in.Path); err != nil && !os.IsExist(err) {
		// Filesystems without hard links: fall back to an exclusive create.
		err = copyExclusive(temp, in.Path)
	}
	if err != nil {
		if os.IsExist(err) {
			return nil, errors.New("path already exists; pass overwrite to replace it")
		}
		return nil, errors.New("the image could not be written to path")
	}
	return map[string]any{"path": in.Path, "bytes": n, "mime": resp.Header.Get("Content-Type")}, nil
}

func copyExclusive(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if closeErr := out.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}
