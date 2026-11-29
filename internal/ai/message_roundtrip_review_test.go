package ai

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"
)

// marshal -> unmarshal -> marshal must give the same bytes for every field and
// shape a Message can hold: the session revision write records (baseline) is
// the hash of the first encoding, and a reread hashes the second.
func TestReviewMessageEncodingStableForEveryField(t *testing.T) {
	sent := time.Date(2026, 11, 29, 8, 0, 0, 120000000, time.FixedZone("UTC+8", 8*3600))
	local := time.Now() // carries a monotonic reading and time.Local
	zero, one := 0, 1
	call := ToolCall{ID: "c1", Type: "function"}
	call.Function.Name, call.Function.Arguments = "bash", `{"cmd": "ls <a> & b"}`
	call.DurationMs, call.ExitCode, call.ExitStatus, call.TimedOut = 12, 1, &zero, true
	call2 := call
	call2.ExitStatus = &one
	image := ContentPart{Type: "image_url", ImageURL: &struct {
		URL string `json:"url"`
	}{URL: "data:image/png;base64,AAAA"}, MimeType: "image/png", W: 2, H: 3}
	cases := map[string]Message{
		"plain":                {Role: "user", Content: "hi"},
		"empty content":        {Role: "assistant"},
		"html and separators":  {Role: "user", Content: "<b>&</b>  "},
		"single text part":     {Role: "tool", Parts: []ContentPart{{Type: "text", Text: "only"}}},
		"empty first text":     {Role: "user", Parts: []ContentPart{{Type: "text"}, image}},
		"text part with hints": {Role: "user", Parts: []ContentPart{{Type: "text", Text: "lead", MimeType: "text/plain", W: 1}, {Type: "text", Text: "tail", MimeType: "text/plain"}}},
		"content plus parts":   {Role: "user", Content: "x", Parts: []ContentPart{image, {Type: "text", Text: "y"}}},
		"empty parts slice":    {Role: "user", Content: "x", Parts: []ContentPart{}},
		"tool calls":           {Role: "assistant", ToolCalls: []ToolCall{call, call2}},
		"replay with spaces":   {Role: "assistant", Content: "r", Replay: &ProviderReplay{API: "messages", Endpoint: "e", Model: "m", Blocks: []json.RawMessage{json.RawMessage(`{ "type": "thinking",  "text": "<x>" }`)}}},
		"hosted search":        {Role: "assistant", Content: "s", HostedSearch: []HostedSearch{{Type: "web_search", ID: "w", Status: "completed", Queries: nil, Sources: []SearchSource{}}}},
		"usage and error": {Role: "assistant", Usage: &Usage{PromptTokens: 1, PromptTokensDetails: &struct {
			CachedTokens int `json:"cached_tokens"`
		}{}}, StopReason: StopReasonError, Error: "e", ErrorDetail: &ErrorDetail{Kind: "network"}},
		"snapshots":             {Role: "user", Content: "u", PromptContext: "ctx", PromptSnapshots: []PromptSnapshot{}},
		"sent at fixed zone":    {Role: "user", Content: "t", SentAt: &sent},
		"sent at local mono":    {Role: "user", Content: "t", SentAt: &local},
		"invalid utf-8":         {Role: "tool", ToolCallID: "c1", Content: "output \xe4\xb8"},
		"invalid utf-8 in part": {Role: "user", Parts: []ContentPart{image, {Type: "text", Text: "\xff"}}},
	}
	for name, msg := range cases {
		t.Run(name, func(t *testing.T) {
			first, err := json.Marshal(msg)
			if err != nil {
				t.Fatal(err)
			}
			var back Message
			if err := json.Unmarshal(first, &back); err != nil {
				t.Fatal(err)
			}
			second, err := json.Marshal(back)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(first, second) {
				t.Fatalf("encoding changed across a round trip\n first  %s\n second %s", first, second)
			}
		})
	}
}
