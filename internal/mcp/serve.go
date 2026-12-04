package mcp

import (
	"context"
	"fmt"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Stack-Cairn/K-brain/internal/datapath"
	"github.com/Stack-Cairn/K-brain/internal/imagemcp"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// Tool groups a served MCP server can expose.
const (
	GroupCode  = "code"
	GroupImage = "image"
)

// ServeOptions selects what kn mcp serve exposes. The zero value serves the
// coding tools, as before tool groups existed.
type ServeOptions struct {
	Groups []string
	// DataDir overrides the LiveAgent data directory the image tools read the
	// backend's discovery file from.
	DataDir string
}

// ParseGroups reads a comma-separated --tools value.
func ParseGroups(value string) ([]string, error) {
	var groups []string
	seen := map[string]bool{}
	for _, name := range strings.Split(value, ",") {
		name = strings.TrimSpace(name)
		if name != GroupCode && name != GroupImage {
			return nil, fmt.Errorf("unknown tool group %q (code|image)", name)
		}
		if !seen[name] {
			seen[name] = true
			groups = append(groups, name)
		}
	}
	return groups, nil
}

func Serve(ctx context.Context, version string) error {
	return ServeWith(ctx, version, ServeOptions{})
}

func ServeWith(ctx context.Context, version string, opts ServeOptions) error {
	srv, err := NewServer(version, opts)
	if err != nil {
		return err
	}
	if err := srv.Run(ctx, &sdkmcp.StdioTransport{}); err != nil {
		return fmt.Errorf("mcp serve: %w", err)
	}
	return nil
}

func NewServer(version string, opts ServeOptions) (*sdkmcp.Server, error) {
	groups := opts.Groups
	if len(groups) == 0 {
		groups = []string{GroupCode}
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "k-brain", Version: version}, nil)
	for _, group := range groups {
		switch group {
		case GroupCode:
			addCodeTools(srv)
		case GroupImage:
			root := datapath.UserDir
			if opts.DataDir != "" {
				root = func() (string, error) { return opts.DataDir, nil }
			}
			for _, t := range imagemcp.Tools(root) {
				srv.AddTool(t.Def, t.Handler)
			}
		default:
			return nil, fmt.Errorf("unknown tool group %q (code|image)", group)
		}
	}
	return srv, nil
}

func addCodeTools(srv *sdkmcp.Server) {
	for _, t := range tools.All() {
		srv.AddTool(&sdkmcp.Tool{
			Name:        t.Def.Function.Name,
			Description: t.Def.Function.Description,

			InputSchema: t.Def.Function.Parameters,
		}, func(ctx context.Context, req *sdkmcp.CallToolRequest) (*sdkmcp.CallToolResult, error) {
			out, err := t.Run(ctx, req.Params.Arguments)
			if err != nil {
				out = "Error: " + err.Error()
			}
			return &sdkmcp.CallToolResult{
				Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: out}},
			}, nil
		})
	}
}
