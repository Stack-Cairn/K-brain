package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// toolOfferRecorder answers every request with "done" and records the tool names
// each model request offered.
type toolOfferRecorder struct {
	scriptedClient
	offerMu sync.Mutex
	offered [][]string
}

func (c *toolOfferRecorder) Clone() ai.Client { return c }
func (c *toolOfferRecorder) Stream(_ context.Context, request ai.Request, text, _ func(string), _ func(string, string, string)) (ai.Message, ai.Usage, error) {
	var names []string
	for _, tool := range request.Tools {
		names = append(names, tool.Function.Name)
	}
	c.offerMu.Lock()
	c.offered = append(c.offered, names)
	c.offerMu.Unlock()
	text("done")
	return ai.Message{Role: "assistant", Content: "done", StopReason: ai.StopReasonStop}, ai.Usage{}, nil
}

// A run that references a conversation may name ReadConversation in
// options.tools (the docs say so and the author's HTTP test does). The wake
// template drops the references but keeps that policy, so the wake run's options
// fail normalization ("references unavailable tool") and startWakeRun falls back
// to session defaults: every other option of the user's run is lost, here an
// explicit per-tool deny of Bash.
func TestReviewWakeRunKeepsOptionsAfterReadConversationPolicy(t *testing.T) {
	store, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	client := &toolOfferRecorder{}
	// newTestServer with a client that records the offered tools.
	s, err := New(Options{
		Store: store, EventDir: t.TempDir(), DefaultCWD: t.TempDir(), Models: []protocol.ModelRef{{Provider: "fixture", Model: "fixture-model"}},
		Factory: func(_ context.Context, _ string, selected protocol.ModelRef) (*agent.Agent, error) {
			ag := agent.New(client, selected.Model, 1024, "system")
			ag.ModelName, ag.Provider = selected.Model, selected.Provider
			return ag, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s)
	t.Cleanup(func() { hs.Close(); _ = s.Close() })
	source := createStoredHistorySession(t, store, t.TempDir(), referencedFixtureHistory())
	sess := createTestSession(t, hs.URL)
	rt, err := s.loadRuntimeByID(sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.releaseRuntime(rt) })

	options := &protocol.RunOptions{
		ReferencedConversations: []protocol.ReferencedConversation{{ID: "old-1", SessionID: source, Title: "Earlier work"}},
		Tools:                   &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "allow", "Bash": "deny"}},
	}
	resp := postJSON(t, http.DefaultClient, hs.URL+"/v1/sessions/"+sess.ID+"/runs", protocol.PromptRequest{
		ConversationID: sess.ID, ClientRequestID: "user-1", Prompt: "see [conversation: Earlier work](conversation:old-1)", Options: options,
	}, nil)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("run status %d", resp.StatusCode)
	}
	waitRunTerminal(t, rt, "user-1")

	s.steerRuntime(rt, "[process mp-1 completed exit_code=0] build")
	waitForWakeRuns(t, rt, 1)

	client.offerMu.Lock()
	offered := append([][]string(nil), client.offered...)
	client.offerMu.Unlock()
	if len(offered) < 2 {
		t.Fatalf("model requests = %v", offered)
	}
	first, wake := offered[0], offered[len(offered)-1]
	if slices.Contains(first, "Bash") || !slices.Contains(first, tools.ReadConversationToolName) {
		t.Fatalf("user run offered %v", first)
	}
	if slices.Contains(wake, tools.ReadConversationToolName) {
		t.Fatalf("wake run offered ReadConversation: %v", wake)
	}
	if slices.Contains(wake, "Bash") {
		t.Fatalf("wake run lost the user run's options (Bash deny) and fell back to session defaults; offered %v", wake)
	}
}

// docs/liveagent-backend.md: "整个结果最多 30000 个字符". A tool-heavy
// conversation (each turn: a question, then three steps of assistant text plus a
// tool call and its result) read with max_turns 20 stays far above the budget,
// because the shrink loop stops once every text is at the 300-character floor.
func TestReviewReadConversationResultStaysWithinBudget(t *testing.T) {
	text := strings.Repeat("y", 400)
	var messages []ai.Message
	var offsets []int
	add := func(m ai.Message) {
		offsets = append(offsets, len(messages))
		messages = append(messages, m)
	}
	for turn := range 25 {
		add(ai.Message{Role: "user", Content: text})
		for step := range 3 {
			call := ai.ToolCall{ID: fmt.Sprintf("t%d-%d", turn, step), Type: "function"}
			call.Function.Name = "Read"
			add(ai.Message{Role: "assistant", Content: text, ToolCalls: []ai.ToolCall{call}})
			add(ai.Message{Role: "tool", ToolCallID: call.ID, Name: "Read", Content: "file body"})
		}
	}
	tool := readConversationTool([]protocol.ReferencedConversation{{ID: "old-1", SessionID: "s-1", Title: "Busy"}}, func(string) (session.HistorySnapshot, error) {
		return session.HistorySnapshot{Messages: messages, Offsets: offsets, Revision: "rev"}, nil
	})
	result, err := tool.Run(context.Background(), json.RawMessage(`{"conversation_id":"old-1","max_turns":20}`))
	if err != nil {
		t.Fatal(err)
	}
	if n := utf8.RuneCountInString(result); n > referencedConversationResultChars {
		t.Fatalf("result has %d characters, budget is %d", n, referencedConversationResultChars)
	}
}

// The client writes the link as conversation:<encodeURIComponent(id)> (docs and
// LiveAgent mentionReferences.ts), and the tool tells the model to pass the
// "Exact conversation ID from a conversation: link". For an id that encoding
// changes, the id the model copies from the link is refused as not selected.
func TestReviewReadConversationAcceptsTheIDAsWrittenInTheLink(t *testing.T) {
	id := "imported conv/1"
	link := url.PathEscape(id) // what encodeURIComponent yields for this id: imported%20conv%2F1
	link = strings.ReplaceAll(link, "/", "%2F")
	tool := readConversationTool([]protocol.ReferencedConversation{{ID: id, SessionID: "s-1", Title: "Imported"}}, func(string) (session.HistorySnapshot, error) {
		return session.HistorySnapshot{Messages: []ai.Message{{Role: "user", Content: "q"}, {Role: "assistant", Content: "a"}}, Offsets: []int{0, 1}, Revision: "rev"}, nil
	})
	args, _ := json.Marshal(map[string]string{"conversation_id": link})
	if _, err := tool.Run(context.Background(), args); err != nil {
		t.Fatalf("conversation_id %q copied from the link: %v", link, err)
	}
}

// Persisted sessions start with the system prompt at offset 0. When the window
// reaches offset 1, has_more_before is still true and next_cursor is issued, but
// the page it leads to holds no turn.
func TestReviewHasMoreBeforeIgnoresSystemOnlyRemainder(t *testing.T) {
	messages := []ai.Message{{Role: "system", Content: "system prompt"}}
	for i := range 4 {
		messages = append(messages, ai.Message{Role: "user", Content: fmt.Sprintf("q%d", i)}, ai.Message{Role: "assistant", Content: fmt.Sprintf("a%d", i)})
	}
	offsets := make([]int, len(messages))
	for i := range offsets {
		offsets[i] = i
	}
	tool := readConversationTool([]protocol.ReferencedConversation{{ID: "old-1", SessionID: "s-1", Title: "t"}}, func(string) (session.HistorySnapshot, error) {
		return session.HistorySnapshot{Messages: messages, Offsets: offsets, Revision: "rev"}, nil
	})
	first, err := tool.Run(context.Background(), json.RawMessage(`{"conversation_id":"old-1","max_turns":4}`))
	if err != nil {
		t.Fatal(err)
	}
	payload := decodeReadConversation(t, first)
	if payload.ReturnedTurns != 4 || !payload.HasMoreBefore || payload.NextCursor == nil {
		if payload.HasMoreBefore || payload.NextCursor != nil {
			t.Fatalf("first page = %s", first)
		}
		return
	}
	args, _ := json.Marshal(map[string]any{"conversation_id": "old-1", "max_turns": 4, "cursor": *payload.NextCursor})
	next, err := tool.Run(context.Background(), args)
	if err != nil {
		t.Fatal(err)
	}
	if decodeReadConversation(t, next).ReturnedTurns == 0 {
		t.Fatalf("has_more_before was true but the next page is empty: %s", next)
	}
}
