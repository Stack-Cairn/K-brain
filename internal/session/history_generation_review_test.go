package session

import (
	"fmt"
	"os"
	"regexp"
	"sync"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

// legacyMetadataRewrite rewrites the transcript the way a K-brain build that
// predates history_generation does on SetTitle/SetUsage/SetTodos: same
// messages, metadata record without the counter.
func legacyMetadataRewrite(t *testing.T, store *Store, id string) {
	t.Helper()
	path := store.TranscriptPath(id)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = regexp.MustCompile(`,"history_generation":\d+`).ReplaceAll(data, nil)
	data = regexp.MustCompile(`"title":"[^"]*"`).ReplaceAll(data, []byte(`"title":"renamed by older kn"`))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A long tool-chain turn: step save, an older K-brain process renames the
// session (metadata only, plain-text messages), the agent auto-compacts, the
// turn saves again. On 8cde1cd the content hash is unchanged and the save
// succeeds; with the generation counter the rename counts as a history
// rewrite, the pending compaction makes staleSaveWrites refuse, and the
// turn's reply is lost.
func TestReviewLegacyMetadataWriteThenAutoCompactKeepsReply(t *testing.T) {
	store, err := OpenProjectHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	id, err := store.Create(t.TempDir(), "model", "provider")
	if err != nil {
		t.Fatal(err)
	}
	system := []ai.Message{{Role: "system", Content: "system"}}
	lease, err := store.AcquireRun(id, "backend")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	h, msgs, err := store.History(id, system)
	if err != nil {
		t.Fatal(err)
	}
	call := ai.ToolCall{ID: "call-1", Type: "function"}
	call.Function.Name, call.Function.Arguments = "read_file", "{}"
	msgs = append(msgs,
		ai.Message{Role: "user", Content: "q"},
		ai.Message{Role: "assistant", Content: "checking", ToolCalls: []ai.ToolCall{call}},
		ai.Message{Role: "tool", ToolCallID: "call-1", Content: "result"},
	)
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatalf("step save: %v", err)
	}

	legacyMetadataRewrite(t, store, id)

	// Agent auto-compaction mid-run (recording.Recorder OnCompactStart/OnCompacted).
	if err := h.Observe(msgs); err != nil {
		t.Fatal(err)
	}
	if err := h.Compact("summary", 2, "model", ai.Usage{}); err != nil {
		t.Fatal(err)
	}
	msgs = append([]ai.Message{msgs[0], {Role: "user", Content: "summary"}}, msgs[2:]...)
	msgs = append(msgs, ai.Message{Role: "assistant", Content: "final answer"})
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatalf("final save after an older process renamed the session: %v", err)
	}
	raw := store.RawMessages(id)
	if got := raw[len(raw)-1].Content; got != "final answer" {
		t.Fatalf("final answer not stored, last = %q", got)
	}
}

// One goroutine runs a 40-step turn under a run lease (saves serialized, as
// under runtimeSession.mu); 16 goroutines write metadata through this Store and
// a second Store on the same directory; another goroutine polls HistoryStale
// with its own History. Every step save succeeds and nothing is lost.
func TestReviewConcurrentStepSavesAndMetadataWrites(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenProjectHome(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	other, err := OpenProjectHome(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	id, err := store.Create(t.TempDir(), "model", "provider")
	if err != nil {
		t.Fatal(err)
	}
	system := []ai.Message{{Role: "system", Content: "system"}}
	lease, err := store.AcquireRun(id, "backend")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	h, msgs, err := store.History(id, system)
	if err != nil {
		t.Fatal(err)
	}
	viewer, _, err := other.History(id, system)
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 1024)
	for i := 0; i < 16; i++ {
		s := store
		if i%2 == 1 {
			s = other
		}
		wg.Add(1)
		go func(i int, s *Store) {
			defer wg.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				var e error
				switch n % 3 {
				case 0:
					e = s.SetTitle(id, fmt.Sprintf("t%d-%d", i, n))
				case 1:
					e = s.SetPinned(id, n%2 == 0)
				default:
					e = s.SetUsage(id, ai.UsageSummary{})
				}
				if e != nil {
					errs <- e
					return
				}
			}
		}(i, s)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if _, e := other.HistoryStale(id, viewer); e != nil {
				errs <- e
				return
			}
		}
	}()
	for step := 0; step < 40; step++ {
		msgs = append(msgs, ai.Message{Role: "assistant", Parts: []ai.ContentPart{{Type: "text", Text: fmt.Sprintf("step %d", step)}}})
		if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("step %d save: %v", step, err)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Fatalf("concurrent write: %v", e)
	}
	raw := store.RawMessages(id)
	if len(raw) != 40 || raw[39].TextContent() != "step 39" {
		t.Fatalf("stored %d messages, last %q", len(raw), raw[len(raw)-1].TextContent())
	}
	if stale, err := store.HistoryStale(id, h); err != nil || stale {
		t.Fatalf("own history stale after turn = %v, %v", stale, err)
	}
}
