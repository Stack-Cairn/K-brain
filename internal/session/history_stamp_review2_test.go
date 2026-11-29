package session

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

func stripGeneration(t *testing.T, store *Store, id string) {
	t.Helper()
	path := store.TranscriptPath(id)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	data = regexp.MustCompile(`,"history_stamp":"[0-9a-f]+"`).ReplaceAll(data, nil)
	data = regexp.MustCompile(`"title":"[^"]*"`).ReplaceAll(data, []byte(`"title":"renamed by older kn"`))
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func contents(store *Store, id string) []string {
	var out []string
	for _, m := range store.RawMessages(id) {
		out = append(out, m.TextContent())
	}
	return out
}

// Two new-version processes and one old one. The backend (A) and kn (B) both
// hold the session at the same generation. An older K-brain renames it (the
// counter is dropped, messages unchanged). A runs a turn with a step save and a
// final save: generation 0 -> 1 -> 2, the value B still holds. B's next turn
// sees nothing stale and writes its turn over A's. On 8cde1cd the content hash
// differs and B is refused.
func TestReview2OldRenameThenTwoSavesHidesChangeFromOtherProcess(t *testing.T) {
	dir := t.TempDir()
	a, err := OpenProjectHome(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := OpenProjectHome(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	id, err := a.Create(t.TempDir(), "model", "provider")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Save(id, 0, []ai.Message{{Role: "user", Content: "one"}, {Role: "assistant", Content: "two"}}, "model", "provider"); err != nil {
		t.Fatal(err)
	}
	system := []ai.Message{{Role: "system", Content: "system"}}
	hA, msgsA, err := a.History(id, system)
	if err != nil {
		t.Fatal(err)
	}
	hB, msgsB, err := b.History(id, system)
	if err != nil {
		t.Fatal(err)
	}

	stripGeneration(t, a, id) // older K-brain: SetTitle

	leaseA, err := a.AcquireRun(id, "backend")
	if err != nil {
		t.Fatal(err)
	}
	msgsA = append(msgsA, ai.Message{Role: "user", Content: "A asks"}, ai.Message{Role: "assistant", Content: "A step"})
	if err := a.SaveHistory(id, hA, msgsA, "model", "provider"); err != nil {
		t.Fatalf("A step save: %v", err)
	}
	msgsA = append(msgsA, ai.Message{Role: "assistant", Content: "A final"})
	if err := a.SaveHistory(id, hA, msgsA, "model", "provider"); err != nil {
		t.Fatalf("A final save: %v", err)
	}
	if err := leaseA.Release(); err != nil {
		t.Fatal(err)
	}
	afterA := contents(a, id)

	leaseB, err := b.AcquireRun(id, "kn")
	if err != nil {
		t.Fatal(err)
	}
	defer leaseB.Release()
	stale, err := b.HistoryStale(id, hB)
	if err != nil {
		t.Fatal(err)
	}
	msgsB = append(msgsB, ai.Message{Role: "user", Content: "B asks"}, ai.Message{Role: "assistant", Content: "B answer"})
	saveErr := b.SaveHistory(id, hB, msgsB, "model", "provider")
	if !stale && saveErr == nil {
		t.Fatalf("B saw no change and overwrote A's turn:\n before %q\n after  %q", afterA, contents(a, id))
	}
	if saveErr != nil && !errors.Is(saveErr, ErrHistoryStale) {
		t.Fatalf("B save = %v", saveErr)
	}
}

// A tool result with bytes that are not UTF-8 (binary output, a cut multibyte
// character). On the generation-0 fallback (an older process dropped the
// counter) write's baseline must equal the revision a reread computes, or the
// turn's own write looks like a change and a pending compaction is refused.
func TestReview2InvalidUTF8ToolResultSurvivesOldRename(t *testing.T) {
	store, err := OpenProjectHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	id, err := store.Create(t.TempDir(), "model", "provider")
	if err != nil {
		t.Fatal(err)
	}
	lease, err := store.AcquireRun(id, "backend")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	h, msgs, err := store.History(id, []ai.Message{{Role: "system", Content: "system"}})
	if err != nil {
		t.Fatal(err)
	}
	call := ai.ToolCall{ID: "call-1", Type: "function"}
	call.Function.Name, call.Function.Arguments = "bash", "{}"
	msgs = append(msgs,
		ai.Message{Role: "user", Content: "q"},
		ai.Message{Role: "assistant", Content: "checking", ToolCalls: []ai.ToolCall{call}},
		ai.Message{Role: "tool", ToolCallID: "call-1", Content: "output \xe4\xb8"}, // cut "中"
	)
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatalf("step save: %v", err)
	}
	stripGeneration(t, store, id)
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
}

// A conversation imported before the upgrade: normalizeImportedMessages
// dropped hosted_search, so the stored copy has none. After the upgrade the
// same source re-imports with one more message; the incoming copy now keeps
// hosted_search and sameImportedMessage compares it, so the update is refused
// as "diverged". On 8cde1cd both sides lack it and the import updates.
func TestReview2ReimportAfterUpgradeWithHostedSearch(t *testing.T) {
	st, _ := openPrefixStore(t)
	search := []ai.HostedSearch{{Type: "web_search", ID: "ws-1", Status: "completed", Queries: []string{"q"}, Sources: []ai.SearchSource{{URL: "https://example.com", Title: "Example"}}}}
	source := []ai.Message{
		{ID: "u1", Role: "user", Content: "search it"},
		{ID: "a1", Role: "assistant", Content: "found", HostedSearch: search},
		{ID: "u2", Role: "user", Content: "thanks"},
	}
	// What the pre-upgrade import stored: the same messages without hosted_search.
	stored := slices.Clone(source[:2])
	stored[1].HostedSearch = nil
	first := prefixImport{source: "hs-source", fingerprint: "v1", content: "c1", title: "t", metadata: `{}`, updated: time.Unix(201, 0).UTC(), messages: stored}
	if result, err := first.run(st, "hs-source"); err != nil || result.Outcome != ImportCreated {
		t.Fatalf("first import = %+v, %v", result, err)
	}
	second := prefixImport{source: "hs-source", fingerprint: "v2", content: "c2", title: "t", metadata: `{}`, updated: time.Unix(202, 0).UTC(), messages: source}
	result, err := second.run(st, "hs-source")
	if err != nil || result.Outcome != ImportUpdated {
		t.Fatalf("re-import with one more message = %+v, %v", result, err)
	}
}
