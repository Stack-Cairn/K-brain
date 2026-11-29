package backend

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/permissions"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

func TestNormalizeRunOptionsReferencedConversations(t *testing.T) {
	root := t.TempDir()
	ref := func(id, sessionID, title string) protocol.ReferencedConversation {
		return protocol.ReferencedConversation{ID: id, SessionID: sessionID, Title: title}
	}

	// At most 3 raw entries: the limit counts entries before dedupe and self-drop.
	in := &protocol.RunOptions{ReferencedConversations: []protocol.ReferencedConversation{
		ref(" old-1 ", " s-1 ", " Earlier work "),
		ref("old-1", "s-9", "Duplicate keeps the first"),
		ref("current-conv", "s-self", "Self"),
	}}
	got, err := normalizeRunOptionsFor("s-self", in, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []protocol.ReferencedConversation{ref("old-1", "s-1", "Earlier work")}; fmt.Sprint(got.ReferencedConversations) != fmt.Sprint(want) {
		t.Fatalf("referenced = %+v, want %+v", got.ReferencedConversations, want)
	}
	in.ReferencedConversations[0].ID = "mutated"
	if got.ReferencedConversations[0].ID != "old-1" {
		t.Fatal("normalized references share the request's slice")
	}

	fallback, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{ReferencedConversations: []protocol.ReferencedConversation{
		{ID: "old-2", SessionID: "s-2"},
		ref("old-3", "s-3", "   "),
	}}, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := []protocol.ReferencedConversation{ref("old-2", "s-2", "old-2"), ref("old-3", "s-3", "old-3")}; fmt.Sprint(fallback.ReferencedConversations) != fmt.Sprint(want) {
		t.Fatalf("title fallback = %+v, want %+v", fallback.ReferencedConversations, want)
	}
	want := []protocol.ReferencedConversation{ref("old-1", "s-1", "Earlier work"), ref("old-2", "s-2", "old-2")}

	onlySelf, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{ReferencedConversations: []protocol.ReferencedConversation{ref("me", "s-self", "")}}, root, nil)
	if err != nil || onlySelf.ReferencedConversations != nil {
		t.Fatalf("self-only references = %+v, err=%v", onlySelf.ReferencedConversations, err)
	}

	four := []protocol.ReferencedConversation{ref("a", "s-a", ""), ref("b", "s-b", ""), ref("c", "s-c", ""), ref("d", "s-d", "")}
	bad := map[string][]protocol.ReferencedConversation{
		"too many":           four,
		"empty id":           {ref("  ", "s-1", "")},
		"empty session":      {ref("a", "", "")},
		"control id":         {ref("a\nb", "s-1", "")},
		"control session":    {ref("a", "s\x00", "")},
		"long id":            {ref(strings.Repeat("i", 257), "s-1", "")},
		"long session":       {ref("a", strings.Repeat("s", 257), "")},
		"long title":         {ref("a", "s-1", strings.Repeat("标", 241))},
		"invalid utf-8 id":   {ref("a\xff", "s-1", "")},
		"too many with self": append(four[:3:3], ref("me", "s-self", "")),
	}
	for name, refs := range bad {
		_, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{ReferencedConversations: refs}, root, nil)
		if err == nil || !strings.HasPrefix(err.Error(), "options.referenced_conversations") {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if _, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{ReferencedConversations: []protocol.ReferencedConversation{ref(strings.Repeat("i", 256), "s-1", strings.Repeat("标", 240))}}, root, nil); err != nil {
		t.Fatalf("limits are inclusive: %v", err)
	}

	policy := &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "allow"}}
	if _, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{Tools: policy}, root, nil); err == nil {
		t.Fatal("a ReadConversation policy was accepted without referenced conversations")
	}
	if _, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{Tools: policy, ReferencedConversations: []protocol.ReferencedConversation{ref("me", "s-self", "")}}, root, nil); err == nil {
		t.Fatal("a ReadConversation policy was accepted when every reference was dropped")
	}
	if _, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{Tools: policy, ReferencedConversations: want}, root, nil); err != nil {
		t.Fatalf("ReadConversation policy with references: %v", err)
	}
	clientTool := []protocol.ClientTool{{Name: tools.ReadConversationToolName, Description: "client copy", Parameters: json.RawMessage(`{"type":"object"}`)}}
	if _, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{ClientTools: clientTool, ReferencedConversations: want}, root, nil); err == nil {
		t.Fatal("a client ReadConversation was accepted next to the backend's")
	}
	if _, err := normalizeRunOptionsFor("s-self", &protocol.RunOptions{ClientTools: clientTool}, root, nil); err != nil {
		t.Fatalf("client ReadConversation without references: %v", err)
	}
}

func TestReadConversationAllowedInPlanMode(t *testing.T) {
	options := protocol.RunOptions{PlanModeEnabled: true, PermissionMode: permissions.Plan}
	decision, reason := runToolGate(options, tools.GateRequest{Tool: tools.ReadConversationToolName}, permissions.Decision{}, func(tools.GateRequest) (tools.GateDecision, string) {
		return tools.GateAllowOnce, "asked"
	})
	if decision != tools.GateAllowOnce || reason != "asked" {
		t.Fatalf("plan mode gate = %v %q", decision, reason)
	}

	a := agent.New(nil, "model", 100, "system")
	tool := readConversationTool([]protocol.ReferencedConversation{{ID: "old-1", SessionID: "s-1", Title: "t"}}, func(string) (session.HistorySnapshot, error) {
		return session.HistorySnapshot{}, session.ErrNotFound
	})
	if !tool.NoInherit {
		t.Fatal("subagents would inherit ReadConversation")
	}
	restore := applyRunOptionsWith(a, protocol.RunOptions{Mode: "agent", PlanModeEnabled: true}, []tools.Tool{tool})
	defer restore()
	found := false
	for _, offered := range a.AllTools() {
		found = found || offered.Def.Function.Name == tools.ReadConversationToolName
	}
	if !found {
		t.Fatal("plan mode hid ReadConversation")
	}
}

func TestReadConversationToolOnlyWithReferences(t *testing.T) {
	s := &Server{store: openReferenceTestStore(t)}
	if extra := s.withReadConversationTool(nil, protocol.RunOptions{}); len(extra) != 0 {
		t.Fatalf("tool offered without references: %v", extra)
	}
	extra := s.withReadConversationTool(nil, protocol.RunOptions{ReferencedConversations: []protocol.ReferencedConversation{{ID: "a", SessionID: "s", Title: "a"}}})
	if len(extra) != 1 || extra[0].Def.Function.Name != tools.ReadConversationToolName || !extra[0].NoInherit {
		t.Fatalf("extra = %+v", extra)
	}
}

func TestWakeTemplateDropsReferencedConversations(t *testing.T) {
	rt := &runtimeSession{}
	options := &protocol.RunOptions{Mode: "agent", ReferencedConversations: []protocol.ReferencedConversation{{ID: "a", SessionID: "s", Title: "a"}}}
	rt.noteRunAcceptedLocked(context.Background(), protocol.PromptRequest{Options: options})
	if rt.wake.template.options == nil || rt.wake.template.options.Mode != "agent" || rt.wake.template.options.ReferencedConversations != nil {
		t.Fatalf("wake template = %+v", rt.wake.template.options)
	}
	if len(options.ReferencedConversations) != 1 {
		t.Fatal("the accepted run's own options lost their references")
	}
}

func TestWakeTemplateDropsReadConversationPolicyOnACopy(t *testing.T) {
	rt := &runtimeSession{}
	options := &protocol.RunOptions{
		Mode:                    "agent",
		ReferencedConversations: []protocol.ReferencedConversation{{ID: "a", SessionID: "s", Title: "a"}},
		Tools:                   &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "allow", "Bash": "deny"}},
	}
	rt.noteRunAcceptedLocked(context.Background(), protocol.PromptRequest{Options: options})
	template := rt.wake.template.options
	if template == nil || template.Tools == nil || fmt.Sprint(template.Tools.Policies) != "map[Bash:deny]" {
		t.Fatalf("wake template tools = %+v", template)
	}
	if fmt.Sprint(options.Tools.Policies) != "map[Bash:deny ReadConversation:allow]" {
		t.Fatalf("the accepted run's own policies changed: %v", options.Tools.Policies)
	}
	// The two selections are independent: changing one leaves the other alone.
	template.Tools.Policies["Edit"] = "ask"
	if fmt.Sprint(options.Tools.Policies) != "map[Bash:deny ReadConversation:allow]" {
		t.Fatalf("changing the template changed the running policies: %v", options.Tools.Policies)
	}
	options.Tools.Policies["Read"] = "deny"
	delete(options.Tools.Policies, "Bash")
	if fmt.Sprint(template.Tools.Policies) != "map[Bash:deny Edit:ask]" {
		t.Fatalf("changing the running policies changed the template: %v", template.Tools.Policies)
	}

	// Without references a ReadConversation policy belongs to a client tool.
	clientOptions := &protocol.RunOptions{Tools: &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "ask"}}}
	rt.noteRunAcceptedLocked(context.Background(), protocol.PromptRequest{Options: clientOptions})
	if got := rt.wake.template.options.Tools; got == nil || fmt.Sprint(got.Policies) != "map[ReadConversation:ask]" {
		t.Fatalf("client tool policy dropped: %+v", got)
	}
}

// Validation and registration agree: without a session store the run gets no
// ReadConversation, so the references are dropped and a policy naming the tool
// is refused.
func TestReadConversationOptionsFollowToolRegistration(t *testing.T) {
	root := t.TempDir()
	rt := &runtimeSession{id: "s-self", agent: agent.New(nil, "model", 100, "system")}
	refs := []protocol.ReferencedConversation{{ID: "old-1", SessionID: "s-1", Title: "t"}}
	policy := &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "allow"}}

	noStore := &Server{}
	if _, err := noStore.normalizeSessionRunOptions(rt, &protocol.RunOptions{ReferencedConversations: refs, Tools: policy}, root); err == nil || !strings.Contains(err.Error(), "unavailable tool") {
		t.Fatalf("policy without a registered tool: err = %v", err)
	}
	got, err := noStore.normalizeSessionRunOptions(rt, &protocol.RunOptions{ReferencedConversations: refs}, root)
	if err != nil || got.ReferencedConversations != nil || len(noStore.withReadConversationTool(nil, got)) != 0 {
		t.Fatalf("references without a store = %+v, err=%v", got.ReferencedConversations, err)
	}

	withStore := &Server{store: openReferenceTestStore(t)}
	got, err = withStore.normalizeSessionRunOptions(rt, &protocol.RunOptions{ReferencedConversations: refs, Tools: policy}, root)
	if err != nil || len(withStore.withReadConversationTool(nil, got)) != 1 {
		t.Fatalf("with a store: options = %+v, err=%v", got, err)
	}
}

func TestReadConversationResolvesLinkForms(t *testing.T) {
	refs := []protocol.ReferencedConversation{
		{ID: "100%25 done", SessionID: "s-literal", Title: "Literal"},
		{ID: "100% done", SessionID: "s-decoded", Title: "Decoded"},
		{ID: "a+b c", SessionID: "s-plus", Title: "Plus"},
	}
	resolve := func(refs []protocol.ReferencedConversation, input string) string {
		ref, ok := resolveReferencedConversation(refs, input)
		if !ok {
			return ""
		}
		return ref.SessionID
	}
	cases := map[string]string{
		"100%25 done": "s-literal", // without the scheme an exact match wins over decoding to "100% done"
		// After the scheme the rest is always encodeURIComponent(id).
		"conversation:100%25 done":     "s-decoded",
		"conversation:100%2525%20done": "s-literal", // encodeURIComponent("100%25 done")
		"100%25%20done":                "s-decoded", // encodeURIComponent("100% done")
		"conversation:a%2Bb%20c":       "s-plus",
		"a%2Bb%20c":                    "s-plus",
		"a+b%20c":                      "s-plus", // '+' stays literal, as in decodeURIComponent
		"conversation: s-decoded":      "s-decoded",
		"conversation:%zz":             "", // a rest that does not decode is matched as it is
		"%zz":                          "",
		"conversation:":                "",
	}
	for input, want := range cases {
		if got := resolve(refs, input); got != want {
			t.Errorf("resolve(%q) = %q, want %q", input, got, want)
		}
	}
	// One decoding pass only: "100%2525%20done" decodes to "100%25 done", never
	// on to "100% done".
	onlyDecoded := refs[1:2]
	if got := resolve(onlyDecoded, "100%2525%20done"); got != "" {
		t.Fatalf("doubly encoded id resolved to %q", got)
	}
	if got := resolve(refs, "100%2525%20done"); got != "s-literal" {
		t.Fatalf("singly decoded literal id resolved to %q", got)
	}
	if got := resolve(onlyDecoded, "conversation:100%2525%20done"); got != "" {
		t.Fatalf("doubly encoded link resolved to %q", got)
	}

	// One id may be the encoded form of another: a link always names the entry
	// it encodes, in either order of the entries; a bare id matches exactly first.
	pair := []protocol.ReferencedConversation{
		{ID: "a%2Fb", SessionID: "s-literal", Title: "Literal percent"},
		{ID: "a/b", SessionID: "s-slash", Title: "Slash"},
	}
	for _, entries := range [][]protocol.ReferencedConversation{pair, {pair[1], pair[0]}} {
		for input, want := range map[string]string{
			"conversation:a%2Fb":   "s-slash",
			"conversation:a%252Fb": "s-literal",
			"conversation:a/b":     "s-slash",
			"a%2Fb":                "s-literal",
			"a/b":                  "s-slash",
			"a%252Fb":              "s-literal",
		} {
			if got := resolve(entries, input); got != want {
				t.Errorf("entries %v: resolve(%q) = %q, want %q", entries, input, got, want)
			}
		}
	}
	// A raw id that itself starts with the scheme still resolves when nothing
	// else matches.
	if got := resolve([]protocol.ReferencedConversation{{ID: "conversation:x", SessionID: "s-x"}}, "conversation:x"); got != "s-x" {
		t.Fatalf("raw id with the scheme resolved to %q", got)
	}

	// The cursor stays bound to the entry's canonical id, whichever form was passed.
	tool := readConversationTool([]protocol.ReferencedConversation{{ID: "imported conv/1", SessionID: "s-1", Title: "Imported"}}, func(string) (session.HistorySnapshot, error) {
		var messages []ai.Message
		var offsets []int
		for i := range 6 {
			offsets = append(offsets, len(messages))
			messages = append(messages, ai.Message{Role: "user", Content: fmt.Sprintf("q%d", i)})
			offsets = append(offsets, len(messages))
			messages = append(messages, ai.Message{Role: "assistant", Content: fmt.Sprintf("a%d", i)})
		}
		return session.HistorySnapshot{Messages: messages, Offsets: offsets, Revision: "rev"}, nil
	})
	first, err := tool.Run(context.Background(), json.RawMessage(`{"conversation_id":"conversation:imported%20conv%2F1","max_turns":2}`))
	if err != nil {
		t.Fatal(err)
	}
	payload := decodeReadConversation(t, first)
	if payload.ConversationID != "imported conv/1" || payload.NextCursor == nil {
		t.Fatalf("first page = %s", first)
	}
	args, _ := json.Marshal(map[string]any{"conversation_id": "imported conv/1", "max_turns": 2, "cursor": *payload.NextCursor})
	if _, err := tool.Run(context.Background(), args); err != nil {
		t.Fatalf("cursor from the encoded form with the canonical id: %v", err)
	}
}

// busyReferencedHistory is a tool-heavy conversation: each turn is a question
// (tagged q00, q01, ...) and three steps of assistant text, a tool call and its
// result.
func busyReferencedHistory(turns int) ([]ai.Message, []int) {
	text := strings.Repeat("y", 400)
	var messages []ai.Message
	var offsets []int
	add := func(m ai.Message) {
		offsets = append(offsets, len(messages))
		messages = append(messages, m)
	}
	for turn := range turns {
		add(ai.Message{Role: "user", Content: fmt.Sprintf("q%02d %s", turn, text)})
		for step := range 3 {
			call := ai.ToolCall{ID: fmt.Sprintf("t%d-%d", turn, step), Type: "function"}
			call.Function.Name = "Read"
			add(ai.Message{Role: "assistant", Content: text, ToolCalls: []ai.ToolCall{call}})
			add(ai.Message{Role: "tool", ToolCallID: call.ID, Name: "Read", Content: "file body"})
		}
	}
	return messages, offsets
}

// Turns dropped from the oldest end to fit the budget are exactly the newest
// turns of the page next_cursor leads to: no gap and no overlap.
func TestReadConversationBudgetDropsAreReachableThroughCursor(t *testing.T) {
	messages, offsets := busyReferencedHistory(25)
	tool := readConversationTool([]protocol.ReferencedConversation{{ID: "old-1", SessionID: "s-1", Title: "Busy"}}, func(string) (session.HistorySnapshot, error) {
		return session.HistorySnapshot{Messages: messages, Offsets: offsets, Revision: "rev"}, nil
	})
	tag := func(turn struct {
		User      *referencedText          `json:"user"`
		Assistant []referencedText         `json:"assistant"`
		Tools     []referencedToolActivity `json:"tools"`
	},
	) int {
		var n int
		if turn.User == nil || func() bool { _, err := fmt.Sscanf(turn.User.Text, "q%02d", &n); return err != nil }() {
			t.Fatalf("turn without a tagged question: %+v", turn)
		}
		return n
	}
	var seen []int
	var cursor *string
	for page := range 10 {
		args := map[string]any{"conversation_id": "old-1", "max_turns": 20}
		if cursor != nil {
			args["cursor"] = *cursor
		}
		raw, _ := json.Marshal(args)
		result, err := tool.Run(context.Background(), raw)
		if err != nil {
			t.Fatal(err)
		}
		if n := utf8.RuneCountInString(result); n > referencedConversationResultChars {
			t.Fatalf("page %d has %d characters", page, n)
		}
		payload := decodeReadConversation(t, result)
		if payload.ReturnedTurns != len(payload.Turns) || payload.ReturnedRawMessages != 7*len(payload.Turns) {
			t.Fatalf("page %d: returned_turns=%d returned_raw_messages=%d for %d turns", page, payload.ReturnedTurns, payload.ReturnedRawMessages, len(payload.Turns))
		}
		var tags []int
		for _, turn := range payload.Turns {
			tags = append(tags, tag(turn))
		}
		if page == 0 && (len(tags) >= 20 || !payload.HasMoreBefore) {
			t.Fatalf("first page did not drop turns to fit: %v", tags)
		}
		seen = append(tags, seen...)
		cursor = payload.NextCursor
		if payload.HasMoreBefore != (cursor != nil) {
			t.Fatalf("page %d: has_more_before=%v next_cursor=%v", page, payload.HasMoreBefore, cursor)
		}
		if cursor == nil {
			break
		}
	}
	if len(seen) != 25 {
		t.Fatalf("pages returned turns %v", seen)
	}
	for i, n := range seen {
		if n != i {
			t.Fatalf("pages returned turns %v, want 0..24 once each in order", seen)
		}
	}
}

// A single turn over the budget with every text at the floor loses its oldest
// tool entries and is marked truncated.
func TestReadConversationSingleTurnOverBudgetIsTrimmed(t *testing.T) {
	assistant := ai.Message{Role: "assistant", Content: "working"}
	for i := range 800 {
		call := ai.ToolCall{ID: fmt.Sprintf("c%d", i), Type: "function"}
		call.Function.Name = fmt.Sprintf("Tool%03d", i)
		assistant.ToolCalls = append(assistant.ToolCalls, call)
	}
	src := referencedHistorySource{Messages: []ai.Message{{Role: "user", Content: "question"}, assistant}, Offsets: []int{0, 1}, Revision: "rev"}
	result := renderReferencedConversation(src, protocol.ReferencedConversation{ID: "old-1", Title: "t"}, 20, 0)
	if n := utf8.RuneCountInString(result); n > referencedConversationResultChars {
		t.Fatalf("result has %d characters", n)
	}
	var payload struct {
		ResultTruncated bool `json:"result_truncated"`
		HasMoreBefore   bool `json:"has_more_before"`
		Turns           []struct {
			Tools []referencedToolActivity `json:"tools"`
		} `json:"turns"`
	}
	if err := json.Unmarshal([]byte(result), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.ResultTruncated || payload.HasMoreBefore || len(payload.Turns) != 1 || len(payload.Turns[0].Tools) == 0 || len(payload.Turns[0].Tools) >= 800 ||
		payload.Turns[0].Tools[len(payload.Turns[0].Tools)-1].Name != "Tool799" {
		t.Fatalf("trimmed turn: truncated=%v more=%v turns=%d", payload.ResultTruncated, payload.HasMoreBefore, len(payload.Turns))
	}
}

func TestHealthAdvertisesConversationReferences(t *testing.T) {
	caps := healthJSON(t, &Server{token: healthTestToken})["capabilities"].(map[string]any)
	if jsonInt(t, caps["conversation_references"], "conversation_references") != 1 {
		t.Fatalf("capabilities = %#v", caps)
	}
}

func TestReferencedCursorRoundTripAndRejection(t *testing.T) {
	cursor := encodeReferencedCursor(referencedCursor{ConversationID: "old-1", Revision: "revision-7", BeforeOffset: 10})
	if !strings.HasPrefix(cursor, "v1.") {
		t.Fatalf("cursor = %q", cursor)
	}
	got, err := decodeReferencedCursor(cursor, "old-1")
	if err != nil || got != (referencedCursor{ConversationID: "old-1", Revision: "revision-7", BeforeOffset: 10}) {
		t.Fatalf("decoded = %+v, err=%v", got, err)
	}
	for name, value := range map[string]string{
		"other version":      strings.Replace(cursor, "v1.", "v2.", 1),
		"other conversation": encodeReferencedCursor(referencedCursor{ConversationID: "old-2", Revision: "r", BeforeOffset: 1}),
		"empty revision":     encodeReferencedCursor(referencedCursor{ConversationID: "old-1", BeforeOffset: 1}),
		"zero offset":        encodeReferencedCursor(referencedCursor{ConversationID: "old-1", Revision: "r"}),
		"not base64":         "v1.!!!",
	} {
		if _, err := decodeReferencedCursor(value, "old-1"); err == nil || err.Error() != errReferencedCursorInvalid {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
}

func TestProjectReferencedMessagesPolicy(t *testing.T) {
	bash := ai.ToolCall{ID: "tool-1", Type: "function"}
	bash.Function.Name = "Bash"
	failed := ai.ToolCall{ID: "tool-2", Type: "function", ExitCode: 2}
	failed.Function.Name = "Bash"
	edit := ai.ToolCall{ID: "tool-3", Type: "function"}
	edit.Function.Name = "Edit"
	messages := []ai.Message{
		{Role: "system", Content: "system prompt"},
		{Role: "user", Content: "Original question", PromptContext: "INJECTED CONTEXT", PromptSnapshots: []ai.PromptSnapshot{{Source: "memory", Text: "INJECTED SNAPSHOT"}}},
		{Role: "assistant", Content: "Previous answer", ToolCalls: []ai.ToolCall{bash, failed, edit}},
		{Role: "tool", ToolCallID: "tool-1", Name: "Bash", Content: "private tool output"},
		{Role: "tool", ToolCallID: "tool-2", Name: "Bash", Content: "exit 2"},
		{Role: "tool", ToolCallID: "tool-3", Name: "Edit", Content: "Error: file changed"},
		{Role: "user", Content: "[wait finished] background notice", Origin: ai.OriginBackground},
		{Role: "assistant", Content: "Continued after the notice"},
		{Role: "tool", ToolCallID: "orphan", Name: "Read", Content: "orphan output"},
		{Role: "user", Content: "   "},
		{Role: "assistant", Content: "Answer to an image-only message"},
	}
	p := projectReferencedMessages(messages)
	out, _ := json.Marshal(p.Turns)
	for _, leaked := range []string{"system prompt", "INJECTED", "private tool output", "orphan output", "background notice"} {
		if strings.Contains(string(out), leaked) {
			t.Fatalf("projection leaked %q: %s", leaked, out)
		}
	}
	if len(p.Turns) != 2 || p.FilteredToolResultCount != 4 {
		t.Fatalf("turns=%d filtered=%d: %s", len(p.Turns), p.FilteredToolResultCount, out)
	}
	first := p.Turns[0]
	if first.User == nil || first.User.Text != "Original question" || len(first.Assistant) != 2 || first.Assistant[1].Text != "Continued after the notice" {
		t.Fatalf("first turn = %s", out)
	}
	statuses := []string{}
	for _, tool := range first.Tools {
		statuses = append(statuses, tool.Name+":"+tool.Status)
	}
	if strings.Join(statuses, ",") != "Bash:completed,Bash:error,Edit:error,Read:completed" {
		t.Fatalf("tool statuses = %v", statuses)
	}
	if p.Turns[1].User != nil || len(p.Turns[1].Assistant) != 1 {
		t.Fatalf("image-only turn = %s", out)
	}
}

// Models fill optional arguments they do not need with "" or null; neither may
// be mistaken for a bad cursor, or the first read can never succeed.
func TestReadConversationTreatsBlankOptionalArgumentsAsAbsent(t *testing.T) {
	refs := []protocol.ReferencedConversation{{ID: "old-1", SessionID: "s-1", Title: "Earlier work"}}
	tool := readConversationTool(refs, func(string) (session.HistorySnapshot, error) {
		return session.HistorySnapshot{
			Messages: []ai.Message{{Role: "user", Content: "Original question"}, {Role: "assistant", Content: "Original answer"}},
			Offsets:  []int{0, 1},
			Revision: "rev",
		}, nil
	})
	for name, args := range map[string]string{
		"empty cursor":      `{"conversation_id":"old-1","cursor":""}`,
		"blank cursor":      `{"conversation_id":"old-1","cursor":"  "}`,
		"null cursor":       `{"conversation_id":"old-1","cursor":null}`,
		"null max_turns":    `{"conversation_id":"old-1","max_turns":null,"cursor":""}`,
		"no optional given": `{"conversation_id":"old-1"}`,
	} {
		text, err := tool.Run(context.Background(), json.RawMessage(args))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !strings.Contains(text, "Original question") || !strings.Contains(text, "Original answer") {
			t.Fatalf("%s: result = %s", name, text)
		}
	}
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"conversation_id":"old-1","cursor":7}`)); err == nil || !strings.Contains(err.Error(), "cursor must be a string") {
		t.Fatalf("numeric cursor: %v", err)
	}
	if _, err := tool.Run(context.Background(), json.RawMessage(`{"conversation_id":"old-1","cursor":"not-a-cursor"}`)); err == nil {
		t.Fatal("a malformed cursor was accepted")
	}
}

func TestRenderReferencedConversationSummariesAndBudget(t *testing.T) {
	ref := protocol.ReferencedConversation{ID: "old-1", SessionID: "s-1", Title: "Earlier work"}
	huge := strings.Repeat("x", 40000)
	var messages []ai.Message
	var offsets []int
	for i := range 4 {
		messages = append(messages, ai.Message{Role: "user", Content: huge}, ai.Message{Role: "assistant", Content: huge})
		offsets = append(offsets, 2*i, 2*i+1)
	}
	src := referencedHistorySource{
		Messages: messages, Offsets: offsets, Revision: "rev", UpdatedAt: time.UnixMilli(1234),
		Compactions: []session.Compaction{{Cutoff: 4, Summary: "Earlier summary"}, {Cutoff: 4, Summary: "Earlier summary"}},
	}
	text := renderReferencedConversation(src, ref, 4, 0)
	if n := utf8.RuneCountInString(text); n > referencedConversationResultChars {
		t.Fatalf("result has %d characters", n)
	}
	var payload struct {
		Truncated  bool              `json:"result_truncated"`
		UpdatedAt  int64             `json:"snapshot_updated_at"`
		Summaries  []referencedText  `json:"summaries"`
		Turns      []json.RawMessage `json:"turns"`
		HasMore    bool              `json:"has_more_before"`
		NextCursor *string           `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(text), &payload); err != nil {
		t.Fatal(err)
	}
	if !payload.Truncated || payload.UpdatedAt != 1234 || len(payload.Summaries) != 1 || payload.Summaries[0].Text != "Earlier summary" || len(payload.Turns) != 4 || payload.HasMore || payload.NextCursor != nil {
		t.Fatalf("payload = %s", text)
	}
	if !strings.Contains(text, `"original_chars": 40000`) {
		t.Fatal("original_chars was not kept")
	}
	older := renderReferencedConversation(src, ref, 4, 4)
	if !strings.Contains(older, `"summaries": []`) || !strings.Contains(older, `"returned_raw_messages": 4`) {
		t.Fatalf("window before offset 4 = %.300s", older)
	}
}

// readConversationModel calls ReadConversation with the arguments next returns
// (given the tool results so far) and records the tools each request offered.
type readConversationModel struct {
	scriptedClient
	mu      sync.Mutex
	next    func(results []string) (string, bool)
	results []string
	offered [][]string
}

func (c *readConversationModel) Clone() ai.Client { return c }
func (c *readConversationModel) Stream(_ context.Context, request ai.Request, text, _ func(string), _ func(string, string, string)) (ai.Message, ai.Usage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var names []string
	for _, tool := range request.Tools {
		names = append(names, tool.Function.Name)
	}
	c.offered = append(c.offered, names)
	var results []string
	for _, message := range request.Messages {
		if message.Role == "tool" && message.Name == tools.ReadConversationToolName {
			results = append(results, message.Content)
		}
	}
	c.results = results
	args, ok := c.next(results)
	if !ok {
		text("done")
		return ai.Message{Role: "assistant", Content: "done", StopReason: ai.StopReasonStop}, ai.Usage{}, nil
	}
	call := ai.ToolCall{ID: fmt.Sprintf("read-%d", len(results)), Type: "function"}
	call.Function.Name, call.Function.Arguments = tools.ReadConversationToolName, args
	return ai.Message{Role: "assistant", ToolCalls: []ai.ToolCall{call}, StopReason: ai.StopReasonToolUse}, ai.Usage{}, nil
}

func openReferenceTestStore(t *testing.T) *session.Store {
	t.Helper()
	store, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func readConversationFixture(t *testing.T, model *readConversationModel) (*session.Store, *httptest.Server) {
	t.Helper()
	store := openReferenceTestStore(t)
	backend, err := New(Options{Store: store, EventDir: t.TempDir(), MemoryRoot: t.TempDir(), Factory: func(_ context.Context, _ string, m protocol.ModelRef) (*agent.Agent, error) {
		return agent.New(model, m.Model, 1024, "system"), nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(backend)
	t.Cleanup(func() { backend.Close(); server.Close() })
	return store, server
}

// runToTerminal starts a run in a fresh session and waits for its terminal event.
func runToTerminal(t *testing.T, base string, options *protocol.RunOptions) (string, int, string) {
	t.Helper()
	sess := createTestSession(t, base)
	body, _ := json.Marshal(protocol.PromptRequest{ConversationID: sess.ID, ClientRequestID: "read-" + sess.ID, Prompt: "see [conversation: Earlier work](conversation:old-1)", Options: options})
	resp, err := http.Post(base+"/v1/sessions/"+sess.ID+"/runs", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return sess.ID, resp.StatusCode, string(raw)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	events, err := client.Get(base + "/v1/sessions/" + sess.ID + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer events.Body.Close()
	scanner := bufio.NewScanner(events.Body)
	scanner.Buffer(make([]byte, 0, 1<<20), 1<<22)
	for scanner.Scan() {
		line, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var event protocol.Event
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		switch event.Type {
		case protocol.EventRunFailed:
			t.Fatalf("run failed: %s", event.Payload)
		case protocol.EventRunCompleted:
			return sess.ID, resp.StatusCode, ""
		}
	}
	t.Fatalf("event stream ended without a terminal event: %v", scanner.Err())
	return "", 0, ""
}

func referencedFixtureHistory() []ai.Message {
	bash := ai.ToolCall{ID: "tool-1", Type: "function"}
	bash.Function.Name = "Bash"
	return []ai.Message{
		{Role: "user", Content: "First question"},
		{Role: "assistant", Content: "First answer"},
		{Role: "user", Content: "Second question"},
		{Role: "assistant", Content: "Second answer"},
		{Role: "user", Content: "Original question"},
		{Role: "assistant", Content: "Previous answer", ToolCalls: []ai.ToolCall{bash}},
		{Role: "tool", ToolCallID: "tool-1", Name: "Bash", Content: "private tool output"},
	}
}

type readConversationPayload struct {
	ConversationID          string  `json:"conversation_id"`
	Title                   string  `json:"title"`
	SnapshotKind            string  `json:"snapshot_kind"`
	Revision                string  `json:"revision"`
	ReturnedTurns           int     `json:"returned_turns"`
	ReturnedRawMessages     int     `json:"returned_raw_messages"`
	FilteredToolResultCount int     `json:"filtered_tool_result_count"`
	HasMoreBefore           bool    `json:"has_more_before"`
	NextCursor              *string `json:"next_cursor"`
	Turns                   []struct {
		User      *referencedText          `json:"user"`
		Assistant []referencedText         `json:"assistant"`
		Tools     []referencedToolActivity `json:"tools"`
	} `json:"turns"`
}

func decodeReadConversation(t *testing.T, result string) readConversationPayload {
	t.Helper()
	var payload readConversationPayload
	if err := json.Unmarshal([]byte(result), &payload); err != nil {
		t.Fatalf("result is not JSON: %v\n%s", err, result)
	}
	return payload
}

func TestReadConversationHTTPAuthorizedReadAndPaging(t *testing.T) {
	model := &readConversationModel{}
	store, server := readConversationFixture(t, model)
	source := createStoredHistorySession(t, store, t.TempDir(), referencedFixtureHistory())
	refs := []protocol.ReferencedConversation{{ID: "old-1", SessionID: source, Title: "Earlier work"}}
	model.next = func(results []string) (string, bool) {
		switch len(results) {
		case 0:
			return `{"conversation_id":"old-1","max_turns":3}`, true
		case 1:
			var first readConversationPayload
			_ = json.Unmarshal([]byte(results[0]), &first)
			if first.NextCursor == nil {
				return "", false
			}
			return fmt.Sprintf(`{"conversation_id":%q,"max_turns":2,"cursor":%q}`, source, *first.NextCursor), true
		case 2:
			return `{"conversation_id":"old-2"}`, true
		}
		return "", false
	}
	if _, status, body := runToTerminal(t, server.URL, &protocol.RunOptions{ReferencedConversations: refs, Tools: &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "allow"}}}); status != http.StatusAccepted {
		t.Fatalf("run status %d: %s", status, body)
	}
	model.mu.Lock()
	results := append([]string(nil), model.results...)
	offered := model.offered
	model.mu.Unlock()
	if len(results) != 3 {
		t.Fatalf("results = %q", results)
	}
	if !strings.Contains(strings.Join(offered[0], ","), tools.ReadConversationToolName) {
		t.Fatalf("offered = %v", offered[0])
	}
	// Pages hold max_turns raw messages: 3 (one turn) and then 6 more, where the
	// page boundary leaves "First answer" as a turn without its question.
	first := decodeReadConversation(t, results[0])
	if first.SnapshotKind != "persisted_history" || first.ConversationID != "old-1" || first.Title != "Earlier work" || first.ReturnedTurns != 3 || first.ReturnedRawMessages != 6 ||
		first.Turns[0].User != nil || first.Turns[0].Assistant[0].Text != "First answer" || first.Turns[1].User.Text != "Second question" ||
		first.Turns[2].User == nil || first.Turns[2].User.Text != "Original question" || first.Turns[2].Assistant[0].Text != "Previous answer" ||
		fmt.Sprint(first.Turns[2].Tools) != "[{Bash completed}]" || first.FilteredToolResultCount != 1 || !first.HasMoreBefore || first.NextCursor == nil || !strings.HasPrefix(*first.NextCursor, "v1.") {
		t.Fatalf("first result = %s", results[0])
	}
	if strings.Contains(results[0], "private tool output") {
		t.Fatal("tool output was returned")
	}
	// The second call names the session id and still reports the client id.
	second := decodeReadConversation(t, results[1])
	if second.ConversationID != "old-1" || second.Revision != first.Revision || second.ReturnedTurns != 1 || second.HasMoreBefore || second.NextCursor != nil ||
		second.Turns[0].User == nil || second.Turns[0].User.Text != "First question" || len(second.Turns[0].Assistant) != 0 {
		t.Fatalf("second result = %s", results[1])
	}
	if !strings.Contains(results[2], errReferencedConversationNotSelected) {
		t.Fatalf("unauthorized result = %s", results[2])
	}
}

func TestReadConversationHTTPCursorRejections(t *testing.T) {
	model := &readConversationModel{}
	store, server := readConversationFixture(t, model)
	history := referencedFixtureHistory()
	source := createStoredHistorySession(t, store, t.TempDir(), history)
	other := createStoredHistorySession(t, store, t.TempDir(), history)
	refs := []protocol.ReferencedConversation{{ID: "old-1", SessionID: source, Title: "Earlier work"}, {ID: "old-2", SessionID: other, Title: "Other"}}
	var cursor string
	model.next = func(results []string) (string, bool) {
		switch len(results) {
		case 0:
			return `{"conversation_id":"old-1","max_turns":1}`, true
		case 1:
			var p readConversationPayload
			if json.Unmarshal([]byte(results[0]), &p) == nil && p.NextCursor != nil {
				cursor = *p.NextCursor
			}
			return fmt.Sprintf(`{"conversation_id":"old-2","cursor":%q}`, cursor), true
		case 2:
			grown := append(append([]ai.Message(nil), history...), ai.Message{Role: "user", Content: "A newer question"})
			if err := store.Save(source, len(history), grown, "fixture-model", "fixture"); err != nil {
				t.Error(err)
			}
			return fmt.Sprintf(`{"conversation_id":"old-1","cursor":%q}`, cursor), true
		case 3:
			return `{"conversation_id":"old-1","max_turns":21}`, true
		}
		return "", false
	}
	if _, status, body := runToTerminal(t, server.URL, &protocol.RunOptions{ReferencedConversations: refs}); status != http.StatusAccepted {
		t.Fatalf("run status %d: %s", status, body)
	}
	model.mu.Lock()
	results := append([]string(nil), model.results...)
	model.mu.Unlock()
	if len(results) != 4 || cursor == "" {
		t.Fatalf("results = %q", results)
	}
	if !strings.Contains(results[1], errReferencedCursorInvalid) {
		t.Fatalf("cursor for another conversation = %s", results[1])
	}
	if !strings.Contains(results[2], errReferencedHistoryChanged) {
		t.Fatalf("cursor after a history change = %s", results[2])
	}
	if !strings.Contains(results[3], "max_turns must be an integer between 1 and 20") {
		t.Fatalf("max_turns 21 = %s", results[3])
	}
}

func TestReadConversationHTTPDeletedSessionIsAToolError(t *testing.T) {
	model := &readConversationModel{}
	store, server := readConversationFixture(t, model)
	source := createStoredHistorySession(t, store, t.TempDir(), referencedFixtureHistory())
	if err := store.Delete(source); err != nil {
		t.Fatal(err)
	}
	model.next = func(results []string) (string, bool) {
		return `{"conversation_id":"old-1"}`, len(results) == 0
	}
	// Validation is shape-only: the run is accepted and completes.
	if _, status, body := runToTerminal(t, server.URL, &protocol.RunOptions{ReferencedConversations: []protocol.ReferencedConversation{{ID: "old-1", SessionID: source, Title: "Gone"}}}); status != http.StatusAccepted {
		t.Fatalf("run status %d: %s", status, body)
	}
	model.mu.Lock()
	defer model.mu.Unlock()
	if len(model.results) != 1 || !strings.HasPrefix(model.results[0], "Error: "+errReferencedConversationUnavailable) {
		t.Fatalf("results = %q", model.results)
	}
}

func TestReadConversationHTTPOutputBudget(t *testing.T) {
	model := &readConversationModel{}
	store, server := readConversationFixture(t, model)
	huge := strings.Repeat("x", 40000)
	var history []ai.Message
	for range 4 {
		history = append(history, ai.Message{Role: "user", Content: huge}, ai.Message{Role: "assistant", Content: huge})
	}
	source := createStoredHistorySession(t, store, t.TempDir(), history)
	model.next = func(results []string) (string, bool) {
		return `{"conversation_id":"old-1","max_turns":4}`, len(results) == 0
	}
	if _, status, body := runToTerminal(t, server.URL, &protocol.RunOptions{ReferencedConversations: []protocol.ReferencedConversation{{ID: "old-1", SessionID: source, Title: "Large"}}}); status != http.StatusAccepted {
		t.Fatalf("run status %d: %s", status, body)
	}
	model.mu.Lock()
	defer model.mu.Unlock()
	if len(model.results) != 1 {
		t.Fatalf("results = %d", len(model.results))
	}
	result := model.results[0]
	if n := utf8.RuneCountInString(result); n > referencedConversationResultChars {
		t.Fatalf("result has %d characters", n)
	}
	payload := decodeReadConversation(t, result)
	if !strings.Contains(result, `"result_truncated": true`) || payload.Turns[0].User.OriginalChars != 40000 || !payload.Turns[0].User.Truncated {
		t.Fatalf("result = %.400s", result)
	}
}

func TestReadConversationHTTPPlanModeAndOffering(t *testing.T) {
	model := &readConversationModel{}
	store, server := readConversationFixture(t, model)
	source := createStoredHistorySession(t, store, t.TempDir(), referencedFixtureHistory())
	model.next = func([]string) (string, bool) { return "", false }
	if _, status, body := runToTerminal(t, server.URL, &protocol.RunOptions{}); status != http.StatusAccepted {
		t.Fatalf("run status %d: %s", status, body)
	}
	model.mu.Lock()
	if strings.Contains(strings.Join(model.offered[0], ","), tools.ReadConversationToolName) {
		t.Fatalf("offered without references: %v", model.offered[0])
	}
	model.offered = nil
	model.mu.Unlock()

	if _, status, _ := runToTerminal(t, server.URL, &protocol.RunOptions{Tools: &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "allow"}}}); status != http.StatusBadRequest {
		t.Fatalf("policy without references: status %d", status)
	}

	model.mu.Lock()
	model.next = func(results []string) (string, bool) { return `{"conversation_id":"old-1"}`, len(results) == 0 }
	model.mu.Unlock()
	if _, status, body := runToTerminal(t, server.URL, &protocol.RunOptions{PermissionMode: permissions.Plan, ReferencedConversations: []protocol.ReferencedConversation{{ID: "old-1", SessionID: source}}}); status != http.StatusAccepted {
		t.Fatalf("plan run status %d: %s", status, body)
	}
	model.mu.Lock()
	defer model.mu.Unlock()
	if len(model.results) != 1 || strings.HasPrefix(model.results[0], "Error:") || decodeReadConversation(t, model.results[0]).Title != "old-1" {
		t.Fatalf("plan mode results = %q", model.results)
	}
}

func TestRunRejectsUnknownReferencedConversationField(t *testing.T) {
	model := &readConversationModel{next: func([]string) (string, bool) { return "", false }}
	_, server := readConversationFixture(t, model)
	sess := createTestSession(t, server.URL)
	body := fmt.Sprintf(`{"conversation_id":%q,"client_request_id":"unknown-field","prompt":"hi","options":{"referenced_conversations":[{"id":"a","session_id":"s","title":"t","parent":"x"}]}}`, sess.ID)
	resp, err := http.Post(server.URL+"/v1/sessions/"+sess.ID+"/runs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status %d", resp.StatusCode)
	}
	resp = postJSON(t, http.DefaultClient, server.URL+"/v1/sessions/"+sess.ID+"/runs", protocol.PromptRequest{ConversationID: sess.ID, ClientRequestID: "too-many", Prompt: "hi", Options: &protocol.RunOptions{ReferencedConversations: []protocol.ReferencedConversation{{ID: "a", SessionID: "1"}, {ID: "b", SessionID: "2"}, {ID: "c", SessionID: "3"}, {ID: "d", SessionID: "4"}}}}, nil)
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(raw), "options.referenced_conversations") {
		t.Fatalf("too many: %d %s", resp.StatusCode, raw)
	}
}

// cancelAfterContext reports cancellation from its after-th Err call on, so a
// test can cancel a read at a chosen point in the middle of its work.
type cancelAfterContext struct {
	context.Context
	calls atomic.Int64
	after int64
}

func (c *cancelAfterContext) Err() error {
	if c.calls.Add(1) >= c.after {
		return context.Canceled
	}
	return nil
}

// A read of a huge history checks for cancellation while it scans and stops
// with the context error soon after the context is cancelled.
func TestReadConversationStopsWhenCancelledMidRead(t *testing.T) {
	var messages []ai.Message
	var offsets []int
	add := func(m ai.Message) {
		offsets = append(offsets, len(messages))
		messages = append(messages, m)
	}
	add(ai.Message{Role: "user", Content: "the only question"})
	add(ai.Message{Role: "assistant", Content: "the only answer"})
	for i := range 400000 {
		if i%2 == 0 {
			add(ai.Message{Role: "assistant"})
		} else {
			add(ai.Message{Role: "user", Origin: ai.OriginBackground, Content: "[process exited]"})
		}
	}
	tool := readConversationTool([]protocol.ReferencedConversation{{ID: "old-1", SessionID: "s-1", Title: "Quiet"}}, func(string) (session.HistorySnapshot, error) {
		return session.HistorySnapshot{Messages: messages, Offsets: offsets, Revision: "rev"}, nil
	})
	args := json.RawMessage(`{"conversation_id":"old-1","max_turns":1}`)

	whole := &cancelAfterContext{Context: context.Background(), after: 1 << 62}
	out, err := tool.Run(whole, args)
	if err != nil || !strings.Contains(out, "the only answer") {
		t.Fatalf("uncancelled read: err=%v out=%.300s", err, out)
	}
	checks := whole.calls.Load()
	if checks < 50 {
		t.Fatalf("a read over %d messages checked for cancellation only %d times", len(messages), checks)
	}

	halfway := &cancelAfterContext{Context: context.Background(), after: checks / 2}
	started := time.Now()
	out, err = tool.Run(halfway, args)
	if !errors.Is(err, context.Canceled) || out != "" {
		t.Fatalf("cancelled read: err=%v out=%.300s", err, out)
	}
	if got := halfway.calls.Load(); got != checks/2 {
		t.Fatalf("read went on after cancellation: %d checks, cancelled at %d", got, checks/2)
	}
	// A loose bound: the check count above is the real assertion, this only
	// catches a read that ignores cancellation, even on a loaded machine.
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("cancelled read took %v", elapsed)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := renderReferencedConversationContext(ctx, referencedHistorySource{Messages: messages, Offsets: offsets, Revision: "rev"}, protocol.ReferencedConversation{ID: "old-1"}, 1, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("render with a cancelled context: %v", err)
	}
}

// Over the budget, texts are cut to 1500 characters before older turns are
// dropped, so the newest turn keeps more than the 300-character floor; only a
// single remaining turn is cut further.
func TestReadConversationBudgetKeepsNewestTextAboveFloor(t *testing.T) {
	messages, offsets := busyReferencedHistory(30)
	add := func(m ai.Message) {
		offsets = append(offsets, len(messages))
		messages = append(messages, m)
	}
	add(ai.Message{Role: "user", Content: "newest question"})
	add(ai.Message{Role: "assistant", Content: strings.Repeat("n", 6000)})
	src := referencedHistorySource{Messages: messages, Offsets: offsets, Revision: "rev"}
	ref := protocol.ReferencedConversation{ID: "old-1", Title: "t"}
	var p struct {
		ResultTruncated bool `json:"result_truncated"`
		HasMoreBefore   bool `json:"has_more_before"`
		Turns           []struct {
			Assistant []referencedText `json:"assistant"`
		} `json:"turns"`
	}
	out := renderReferencedConversation(src, ref, 20, 0)
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatal(err)
	}
	if utf8.RuneCountInString(out) > referencedConversationResultChars || !p.ResultTruncated || !p.HasMoreBefore || len(p.Turns) >= 20 {
		t.Fatalf("expected dropped turns within the budget: truncated=%v more=%v turns=%d", p.ResultTruncated, p.HasMoreBefore, len(p.Turns))
	}
	newest := p.Turns[len(p.Turns)-1].Assistant
	if len(newest) != 1 || utf8.RuneCountInString(newest[0].Text) != referencedConversationKeepTextChars || !newest[0].Truncated {
		t.Fatalf("newest text = %d characters", utf8.RuneCountInString(newest[0].Text))
	}

	single := referencedHistorySource{Messages: []ai.Message{{Role: "user", Content: "start"}}, Revision: "rev"}
	for i := range 30 {
		single.Messages = append(single.Messages, ai.Message{Role: "assistant", Content: fmt.Sprintf("%d %s", i, strings.Repeat("z", 6000))})
	}
	for i := range single.Messages {
		single.Offsets = append(single.Offsets, i)
	}
	out = renderReferencedConversation(single, ref, 20, 0)
	p.Turns = nil
	if err := json.Unmarshal([]byte(out), &p); err != nil || len(p.Turns) != 1 || utf8.RuneCountInString(out) > referencedConversationResultChars {
		t.Fatalf("single turn: err=%v turns=%d chars=%d", err, len(p.Turns), utf8.RuneCountInString(out))
	}
	shortest := referencedConversationTextChars
	for _, text := range p.Turns[0].Assistant {
		shortest = min(shortest, utf8.RuneCountInString(text.Text))
	}
	if shortest >= referencedConversationKeepTextChars || shortest < referencedConversationMinTextChars {
		t.Fatalf("single turn: shortest text %d characters", shortest)
	}
}
