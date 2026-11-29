package backend

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
)

// multiRoundClient runs `rounds` tool rounds and then answers. Assistant text
// is a single text part (the shape that changed across a save before the
// fix). Before each model request after the first it lets `between` write the
// session file, as other clients do while a turn runs.
type multiRoundClient struct {
	mu      sync.Mutex
	calls   int
	rounds  int
	between func(call int)
}

func (c *multiRoundClient) Models(context.Context) ([]ai.ModelInfo, error) { return nil, nil }
func (c *multiRoundClient) Complete(context.Context, ai.Request) (string, ai.Usage, error) {
	return "", ai.Usage{}, nil
}
func (c *multiRoundClient) Clone() ai.Client   { return c }
func (c *multiRoundClient) SetCacheKey(string) {}
func (c *multiRoundClient) Endpoint() string   { return "http://fixture.invalid" }
func (c *multiRoundClient) Stream(_ context.Context, _ ai.Request, onText, _ func(string), _ func(string, string, string)) (ai.Message, ai.Usage, error) {
	c.mu.Lock()
	c.calls++
	call := c.calls
	c.mu.Unlock()
	if call > 1 && c.between != nil {
		c.between(call)
	}
	if call <= c.rounds {
		tc := ai.ToolCall{ID: fmt.Sprintf("call-%d", call), Type: "function"}
		tc.Function.Name, tc.Function.Arguments = "no_such_tool", "{}"
		return ai.Message{Role: "assistant", Parts: []ai.ContentPart{{Type: "text", Text: "Checking."}}, StopReason: ai.StopReasonToolUse, ToolCalls: []ai.ToolCall{tc}}, ai.Usage{}, nil
	}
	if onText != nil {
		onText("final answer")
	}
	return ai.Message{Role: "assistant", Parts: []ai.ContentPart{{Type: "text", Text: "final answer"}}, StopReason: ai.StopReasonStop}, ai.Usage{}, nil
}

func terminalType(events []protocol.Event) string {
	for i := len(events) - 1; i >= 0; i-- {
		switch events[i].Type {
		case protocol.EventRunCompleted, protocol.EventRunFailed, protocol.EventRunCancelled:
			return events[i].Type
		}
	}
	return ""
}

func storedContents(t *testing.T, store *session.Store, id string) []string {
	t.Helper()
	var out []string
	for _, m := range store.RawMessages(id) {
		out = append(out, m.Role+":"+m.TextContent())
	}
	return out
}

// A turn with several tool rounds, with metadata writes from this process and
// a second Store (another process) between rounds: title, pin, usage, todos,
// goal, task, snapshot and schedule. The turn completes and its reply is saved.
func TestReviewMultiRoundRunSurvivesMetadataWrites(t *testing.T) {
	dir := t.TempDir()
	store, err := session.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	other, err := session.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	var sessionID string
	var writeErrs []error
	client := &multiRoundClient{rounds: 3}
	client.between = func(call int) {
		for _, s := range []*session.Store{store, other} {
			writeErrs = append(writeErrs,
				s.SetTitle(sessionID, fmt.Sprintf("title %d", call)),
				s.SetPinned(sessionID, call%2 == 0),
				s.SetUsage(sessionID, ai.UsageSummary{}),
				s.SetTodos(sessionID, fmt.Sprintf("todo %d", call)),
				s.SetGoal(sessionID, "goal"),
				s.SaveTask(sessionID, session.Task{ID: fmt.Sprintf("t%d", call), Status: "running"}),
				s.SetSnapshot(sessionID, call, fmt.Sprintf("ref-%d", call)),
			)
			_, scheduleErr := s.AddSchedule(sessionID, "every 1h", "ping", time.Now())
			writeErrs = append(writeErrs, scheduleErr)
		}
	}
	_, httpServer := startProviderBackend(t, store, t.TempDir(), client)
	defer httpServer.Close()
	sess := createTestSession(t, httpServer.URL)
	sessionID = sess.ID
	runRequest(t, httpServer.URL, sess.ID, "multi-round", "go")
	events := waitForRun(t, httpServer.URL, sess.ID, 0)
	for _, err := range writeErrs {
		if err != nil {
			t.Fatalf("metadata write: %v", err)
		}
	}
	if got := terminalType(events); got != protocol.EventRunCompleted {
		t.Fatalf("terminal = %q, events = %+v", got, events[len(events)-1])
	}
	stored := storedContents(t, store, sess.ID)
	if len(stored) == 0 || stored[len(stored)-1] != "assistant:final answer" {
		t.Fatalf("stored = %q", stored)
	}
}

// An older K-brain build (no history_stamp) renames the session while a
// multi-round turn runs. The turn keeps its messages (stale append path), and
// the next turn starts from the reloaded transcript without duplicating or
// dropping messages.
func TestReviewLegacyRenameDuringRunThenNextRun(t *testing.T) {
	store, err := session.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	var sessionID string
	client := &multiRoundClient{rounds: 2}
	client.between = func(call int) {
		if call != 2 {
			return
		}
		path := store.TranscriptPath(sessionID)
		data, err := os.ReadFile(path)
		if err != nil {
			t.Error(err)
			return
		}
		stripped := regexp.MustCompile(`,"history_stamp":"[0-9a-f]+"`).ReplaceAll(data, nil)
		if len(stripped) == len(data) {
			t.Error("transcript carries no history_stamp to drop")
			return
		}
		data = stripped
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Error(err)
		}
	}
	_, httpServer := startProviderBackend(t, store, t.TempDir(), client)
	defer httpServer.Close()
	sess := createTestSession(t, httpServer.URL)
	sessionID = sess.ID
	runRequest(t, httpServer.URL, sess.ID, "legacy-1", "first")
	events := waitForRun(t, httpServer.URL, sess.ID, 0)
	if got := terminalType(events); got != protocol.EventRunCompleted {
		t.Fatalf("first run terminal = %q (%+v)", got, events[len(events)-1])
	}
	first := storedContents(t, store, sess.ID)

	client.mu.Lock()
	client.calls, client.rounds, client.between = 0, 0, nil
	client.mu.Unlock()
	runRequest(t, httpServer.URL, sess.ID, "legacy-2", "second")
	events = waitForRun(t, httpServer.URL, sess.ID, events[len(events)-1].Seq)
	if got := terminalType(events); got != protocol.EventRunCompleted {
		t.Fatalf("second run terminal = %q (%+v)", got, events[len(events)-1])
	}
	second := storedContents(t, store, sess.ID)
	want := append(append([]string(nil), first...), "user:second", "assistant:final answer")
	if fmt.Sprint(second) != fmt.Sprint(want) {
		t.Fatalf("after second run\n got  %q\n want %q", second, want)
	}
}
