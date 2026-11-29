package session

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

// The review helpers that imitate an older K-brain must really drop the
// stamp; a regex that stops matching would turn those regressions into
// no-ops that pass.
func TestReview3LegacyHelpersDropTheStamp(t *testing.T) {
	for name, strip := range map[string]func(*testing.T, *Store, string){
		"legacyMetadataRewrite": legacyMetadataRewrite,
		"stripGeneration":       stripGeneration,
	} {
		t.Run(name, func(t *testing.T) {
			store, id := openGenerationStore(t)
			if err := store.Save(id, 0, []ai.Message{{Role: "user", Content: "q"}}, "model", "provider"); err != nil {
				t.Fatal(err)
			}
			before, err := store.get(id)
			if err != nil {
				t.Fatal(err)
			}
			if before.Stamp == "" {
				t.Fatal("new-version write left no stamp")
			}
			strip(t, store, id)
			after, err := store.get(id)
			if err != nil {
				t.Fatal(err)
			}
			if after.Stamp != "" {
				t.Fatalf("helper left stamp %q", after.Stamp)
			}
			if after.revision() != before.revision() {
				t.Fatal("helper changed messages; it should imitate a metadata-only write")
			}
		})
	}
}

// write records the revision of what it wrote (baseline); the generation-0 /
// empty-stamp fallback compares it with the revision of the reread file. They
// must match for every message and compaction shape, the compaction half
// included (Usage with nested pointer, DropPrior, Fresh, RunID).
func TestReview3WriteBaselineEqualsRereadRevision(t *testing.T) {
	sent := time.Date(2026, 11, 29, 8, 0, 0, 120000000, time.FixedZone("UTC+8", 8*3600))
	local := time.Now()
	zero := 0
	call := ai.ToolCall{ID: "c1", Type: "function"}
	call.Function.Name, call.Function.Arguments = "bash", `{"cmd": "ls <a> & b"}`
	call.DurationMs, call.ExitStatus, call.TimedOut = 3, &zero, true
	image := ai.ContentPart{Type: "image_url", ImageURL: &struct {
		URL string `json:"url"`
	}{URL: "data:image/png;base64,AAAA"}, MimeType: "image/png", W: 2, H: 3}
	messages := []ai.Message{
		{Role: "user", Content: "<b>&</b> ", SentAt: &sent},
		{Role: "assistant", Parts: []ai.ContentPart{{Type: "text", Text: "only"}}, SentAt: &local},
		{Role: "user", Parts: []ai.ContentPart{{Type: "text", Text: "lead", MimeType: "text/plain"}, image}},
		{Role: "user", Parts: []ai.ContentPart{{Type: "text"}, image}},
		{Role: "user", Content: "x", Parts: []ai.ContentPart{}},
		{Role: "assistant", ToolCalls: []ai.ToolCall{call}, Replay: &ai.ProviderReplay{API: "messages", Blocks: []json.RawMessage{json.RawMessage(`{ "type": "thinking" }`)}}},
		{Role: "tool", ToolCallID: "c1", Content: "out \xe4\xb8"},
		{Role: "assistant", Content: "s", HostedSearch: []ai.HostedSearch{{Type: "web_search", ID: "w", Status: "completed", Sources: []ai.SearchSource{}}}},
		{Role: "assistant", StopReason: ai.StopReasonError, Error: "e", ErrorDetail: &ai.ErrorDetail{Kind: "network"}, Usage: &ai.Usage{PromptTokens: 1, PromptTokensDetails: &struct {
			CachedTokens int `json:"cached_tokens"`
		}{}}},
		{Role: "user", Content: "u", PromptContext: "ctx", PromptSnapshots: []ai.PromptSnapshot{}},
	}
	usage := ai.Usage{PromptTokens: 5, CompletionTokens: 6, PromptCacheHitTokens: 1, PromptTokensDetails: &struct {
		CachedTokens int `json:"cached_tokens"`
	}{CachedTokens: 2}}
	compactions := map[int]Compaction{
		1: {Seq: 1, Cutoff: 2, Summary: "s <x> \xff", Model: "m", Usage: usage, DropPrior: true, RunID: "run-1"},
		2: {Seq: 2, Cutoff: 4, Fresh: true},
		3: {Seq: 3, Cutoff: 6, Summary: "", Usage: ai.Usage{}},
	}
	store, id := openGenerationStore(t)
	var baseline string
	err := store.withLock(func() error {
		d, err := store.readForWrite(id)
		if err != nil {
			return err
		}
		for i, m := range messages {
			d.Messages[i] = m
		}
		for seq, c := range compactions {
			d.Compactions[seq] = c
		}
		if err := store.write(d); err != nil {
			return err
		}
		baseline = d.baseline
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	reread, err := store.get(id)
	if err != nil {
		t.Fatal(err)
	}
	if got := reread.revision(); got != baseline {
		t.Fatalf("baseline %s != reread revision %s", baseline, got)
	}
}

// d) After an import whose stored copy predates hosted_search being read
// back, the re-import with a new message replaces the stored messages with the
// incoming ones, so the search sources come back. A re-import that differs
// only in hosted_search is ImportAlready with the same fingerprints and
// "no_new_messages" with new ones, like any other content-equal re-import.
func TestReview3ImportRestoresHostedSearchAndHostedSearchOnlyReimport(t *testing.T) {
	st, _ := openPrefixStore(t)
	search := []ai.HostedSearch{{Type: "web_search", ID: "ws-1", Status: "completed", Queries: []string{"q"}, Sources: []ai.SearchSource{{URL: "https://example.com"}}}}
	source := []ai.Message{
		{ID: "u1", Role: "user", Content: "search it"},
		{ID: "a1", Role: "assistant", Content: "found", HostedSearch: search},
		{ID: "u2", Role: "user", Content: "thanks"},
	}
	stored := slices.Clone(source[:2])
	stored[1].HostedSearch = nil
	imp := func(fp string, msgs []ai.Message) (ImportResult, error) {
		return prefixImport{source: "hs", fingerprint: fp, content: "c-" + fp, title: "t", metadata: `{}`, updated: time.Unix(300, 0).UTC(), messages: msgs}.run(st, "hs")
	}
	if r, err := imp("v1", stored); err != nil || r.Outcome != ImportCreated {
		t.Fatalf("first = %+v, %v", r, err)
	}
	if r, err := imp("v1", source[:2]); err != nil || r.Outcome != ImportAlready {
		t.Fatalf("same fingerprints, hosted_search only = %+v, %v", r, err)
	}
	_, err := imp("v1b", source[:2])
	var conflict *ImportConflictError
	if !errors.As(err, &conflict) || conflict.Reason != ImportConflictNoNewMessages {
		t.Fatalf("new fingerprints, hosted_search only = %v", err)
	}
	if r, err := imp("v2", source); err != nil || r.Outcome != ImportUpdated {
		t.Fatalf("with a new message = %+v, %v", r, err)
	}
	raw := st.RawMessages("hs")
	if len(raw) != 3 || len(raw[1].HostedSearch) != 1 || raw[1].HostedSearch[0].ID != "ws-1" {
		t.Fatalf("hosted_search not restored: %+v", raw)
	}
}
