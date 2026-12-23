// Go 1.27, responses_summary_test.go: Responses streaming compatibility.
package ai

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

func TestResponsesSummaryOptIn(t *testing.T) {
	for _, tc := range []struct {
		model, effort string
		stream, want  bool
	}{
		{"gpt-6.3-astra", "high", true, true},
		{"openai/gpt-6.3-astra", "max", true, true},
		{"gpt-5.3", "low", true, true},
		{"o3", "high", true, true},
		{"gpt-6.3-astra", "off", true, false},
		{"o3", "none", true, false},
		{"gpt-6.3-astra", "", true, false},
		{"gpt-6.3-astra", "high", false, false},
		{"grok-4", "high", true, false},
		{"deepseek-v4-flash", "high", true, false},
	} {
		p, err := responsesPayload(Request{Model: tc.model, ReasoningEffort: tc.effort}, tc.stream)
		if err != nil {
			t.Fatal(err)
		}
		r, _ := p["reasoning"].(map[string]any)
		if (r["summary"] == "auto") != tc.want {
			t.Errorf("%+v: reasoning = %v", tc, r)
		}
	}
}

func TestResponsesSummaryFallback(t *testing.T) {
	const rejected = `{"error":{"code":"unsupported_parameter","param":"reasoning.summary","message":"Unsupported parameter"}}`
	const output = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"checked"}],"encrypted_content":"sealed"},{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`
	for _, tc := range []struct {
		name   string
		status int
		body   string
		calls  int32
		ok     bool
	}{
		{"supported", 200, streamFrames(output), 1, true},
		{"unsupported", 400, rejected, 2, true},
		{"unknown field", 422, `{"error":{"message":"Unknown parameter: 'reasoning.summary'."}}`, 2, true},
		{"reject twice", 400, rejected, 2, false},
		{"unrelated", 400, `{"error":{"param":"reasoning.effort","code":"unsupported_parameter"}}`, 1, false},
		{"invalid request", 400, `{"error":{"message":"Invalid input mentioning reasoning.summary"}}`, 1, false},
		{"access denied", 403, rejected, 1, false},
		{"stream error", 200, streamFrames(`{"type":"response.output_text.delta","delta":"partial"}`, `{"type":"error","code":"unsupported_parameter","message":"Unsupported parameter: reasoning.summary"}`), 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			bodies := make(chan map[string]any, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
				}
				n := calls.Add(1)
				if n <= 2 {
					bodies <- body
				}
				status, data := tc.status, tc.body
				if n == 2 && tc.ok {
					status, data = 200, streamFrames(output)
				}
				if status == 200 {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(status)
				_, _ = io.WriteString(w, data)
			}))
			defer srv.Close()
			c := NewResponses(srv.URL, "fixture")
			c.MaxRetries = 1
			var live strings.Builder
			msg, _, err := c.Stream(t.Context(), Request{Model: "gpt-6.3-astra", ReasoningEffort: "high", MaxTokens: 256, Messages: []Message{{Role: "user", Content: "hello"}}}, nil, func(d string) { live.WriteString(d) }, nil)
			if calls.Load() != tc.calls || (err == nil) != tc.ok {
				t.Fatalf("requests=%d err=%v", calls.Load(), err)
			}
			first := <-bodies
			r, _ := first["reasoning"].(map[string]any)
			if r["summary"] != "auto" || r["effort"] != "high" {
				t.Fatalf("first reasoning = %v", r)
			}
			if tc.calls == 2 {
				delete(r, "summary")
				if !reflect.DeepEqual(first, <-bodies) {
					t.Fatal("fallback changed fields other than reasoning.summary")
				}
			}
			if tc.ok && (live.String() != "checked" || msg.Reasoning != "checked" || msg.Content != "done") {
				t.Fatalf("live=%q history=%q text=%q", live.String(), msg.Reasoning, msg.Content)
			}
		})
	}
}

func TestResponsesNoVisibleSummary(t *testing.T) {
	for _, summary := range []string{`[]`, `[{"type":"summary_text","text":" "}]`} {
		srv := streamFixture(t, fmt.Sprintf(`{"type":"response.completed","response":{"output":[{"type":"reasoning","summary":%s,"encrypted_content":"sealed"},{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`, summary))
		msg, _, err := NewResponses(srv.URL, "fixture").Stream(t.Context(), Request{Model: "gpt-6.3-astra", ReasoningEffort: "high"}, nil, func(string) { t.Error("no visible summary expected") }, nil)
		if err != nil || msg.Reasoning != "" || msg.Content != "done" {
			t.Fatalf("reasoning=%q content=%q err=%v", msg.Reasoning, msg.Content, err)
		}
	}
}
