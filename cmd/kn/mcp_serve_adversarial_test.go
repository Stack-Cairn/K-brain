package main

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/Stack-Cairn/K-brain/internal/mcp"
)

func TestAdvMCPServeOptionsParsing(t *testing.T) {
	for _, bad := range [][]string{
		{"--tools", ""},
		{"--tools", "images"},
		{"--tools", "code,"},
		{"--tools", "CODE"},
		{"extra"},
		{"--tools", "code", "extra"},
		{"--unknown"},
	} {
		if opts, err := mcpServeOptions(bad); err == nil {
			t.Errorf("%q accepted: %+v", bad, opts)
		}
	}
	opts, err := mcpServeOptions(nil)
	if err != nil || !reflect.DeepEqual(opts.Groups, []string{"code"}) || opts.DataDir != "" {
		t.Fatalf("default = %+v %v", opts, err)
	}
	opts, err = mcpServeOptions([]string{"--tools", " image , image,code", "--data-dir", "rel"})
	if err != nil || !reflect.DeepEqual(opts.Groups, []string{"image", "code"}) || !filepath.IsAbs(opts.DataDir) {
		t.Fatalf("dedupe/abs = %+v %v", opts, err)
	}
}

func TestAdvMCPServeDefaultStillServesEightCodeTools(t *testing.T) {
	opts, err := mcpServeOptions(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := mcp.NewServer("test", opts)
	if err != nil {
		t.Fatal(err)
	}
	ss, cs := sdkmcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := srv.Connect(ctx, ss, nil); err != nil {
		t.Fatal(err)
	}
	client, err := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "c", Version: "0"}, nil).Connect(ctx, cs, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	list, err := client.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	if len(names) != 8 {
		t.Fatalf("default tools = %v", names)
	}
}
