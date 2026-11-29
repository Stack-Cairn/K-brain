package backend

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/agent"
	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// ---------------------------------------------------------------------------
// 1. Link resolution: a form the model copies from one entry never resolves to
// an entry that form does not describe.
// ---------------------------------------------------------------------------

// review3EncodeURIComponent is JavaScript's encodeURIComponent for valid UTF-8.
func review3EncodeURIComponent(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || strings.IndexByte("-_.!~*'()", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// review3Forms are the ways a model copies an entry: its raw id, the link
// target, the encoded id without the scheme, and its session id.
func review3Forms(ref protocol.ReferencedConversation) []string {
	return []string{ref.ID, referencedConversationLinkScheme + review3EncodeURIComponent(ref.ID), review3EncodeURIComponent(ref.ID), ref.SessionID}
}

func review3RandomEntries(r *rand.Rand, pieces []string) []protocol.ReferencedConversation {
	word := func() string {
		var b strings.Builder
		for n := 1 + r.Intn(4); n > 0; n-- {
			b.WriteString(pieces[r.Intn(len(pieces))])
		}
		return b.String()
	}
	var in []protocol.ReferencedConversation
	for n := 1 + r.Intn(3); n > 0; n-- {
		ref := protocol.ReferencedConversation{ID: word(), Title: "t"}
		if r.Intn(2) == 0 {
			ref.SessionID = word()
		} else {
			ref.SessionID = fmt.Sprintf("s%d", r.Intn(4))
		}
		in = append(in, ref)
	}
	refs, err := normalizeReferencedConversations(in, "")
	if err != nil {
		return nil
	}
	return refs
}

// review3ResolveViolations returns the inputs that resolve to an entry the
// input is not a form of.
func review3ResolveViolations(seed int64, rounds int, pieces []string) []string {
	r := rand.New(rand.NewSource(seed))
	var bad []string
	for range rounds {
		refs := review3RandomEntries(r, pieces)
		for _, owner := range refs {
			for _, form := range review3Forms(owner) {
				form = strings.TrimSpace(form)
				if form == "" {
					continue
				}
				got, ok := resolveReferencedConversation(refs, form)
				if !ok {
					bad = append(bad, fmt.Sprintf("%q from %+v: unresolved in %+v", form, owner, refs))
					continue
				}
				legit := false
				for _, candidate := range refs {
					if candidate.ID == got.ID && slices.Contains(review3Forms(candidate), form) {
						legit = true
					}
				}
				if !legit {
					bad = append(bad, fmt.Sprintf("%q (a form of %q) resolved to %q in %+v", form, owner.ID, got.ID, refs))
				}
			}
		}
	}
	return bad
}

// Ids made of percent escapes, slashes, plus signs, spaces, colons and
// non-ASCII text, with session ids that may equal or encode other ids. A form
// always resolves, and only to an entry it is a form of (when two entries share
// the form, the documented order picks one of them).
func TestReview3ResolveNeverPicksAnUnrelatedEntry(t *testing.T) {
	pieces := []string{"a", "b", "%", "%25", "%2F", "%2525", "/", "2", "5", "F", " ", "+", ":", "%3A", "é", "Conversation:", "s1"}
	if bad := review3ResolveViolations(1, 40000, pieces); len(bad) > 0 {
		t.Fatalf("%d violations, first: %s", len(bad), bad[0])
	}
}

// ---------------------------------------------------------------------------
// 2. Window selection and budget accounting against a naive reference that
// pages one page at a time and serializes after every budget step.
// ---------------------------------------------------------------------------

func review3Serialize(result *referencedConversationResult) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(result)
	return strings.TrimSuffix(buf.String(), "\n")
}

// review3NaiveRender is renderReferencedConversation written the obvious way:
// no skipping past the page limit (every page is projected), has_more_before
// from projecting everything before the window, and a real serialization after
// every budget step.
func review3NaiveRender(src referencedHistorySource, ref protocol.ReferencedConversation, maxTurns, beforeOffset int) string {
	total := len(src.Messages)
	end := total
	if beforeOffset > 0 {
		end = 0
		for i, offset := range src.Offsets {
			if offset < beforeOffset && i < total {
				end = i + 1
			}
		}
	}
	start := end
	var projection referencedProjection
	for pages := 1; ; pages++ {
		start = max(0, start-maxTurns)
		projection = projectReferencedMessages(src.Messages[start:end])
		if len(projection.Turns) >= maxTurns || start == 0 || (pages >= referencedConversationMaxPages && len(projection.Turns) > 0) {
			break
		}
	}
	for _, turn := range projection.Turns {
		turn.start += start
	}
	if extra := len(projection.Turns) - maxTurns; extra > 0 {
		projection.Turns = projection.Turns[extra:]
		start = projection.Turns[0].start
	}
	result := referencedConversationResult{
		Warning: referencedConversationWarning, SnapshotKind: "persisted_history", SnapshotUpdatedAt: src.UpdatedAt.UnixMilli(),
		Title: ref.Title, ConversationID: ref.ID, Revision: src.Revision, RequestedTurns: maxTurns, Turns: projection.Turns,
	}
	if result.Turns == nil {
		result.Turns = []*referencedTurn{}
	}
	window := func(from int) {
		start = from
		fresh := referencedSummaries(src.Compactions, start, end, total)
		summaries := make([]*referencedText, 0, len(fresh))
		for _, entry := range fresh {
			for _, old := range result.Summaries {
				if old.compaction == entry.compaction {
					entry = old
					break
				}
			}
			summaries = append(summaries, entry)
		}
		result.Summaries = summaries
		result.ReturnedTurns = len(result.Turns)
		result.ReturnedRawMessages = end - start
		result.FilteredToolResultCount = countReferencedToolResults(src.Messages[start:end])
		result.HasMoreBefore = start > 0 && (len(projectReferencedMessages(src.Messages[:start]).Turns) > 0 || len(referencedSummaries(src.Compactions, 0, start, total)) > 0)
		result.NextCursor = nil
		if result.HasMoreBefore && start < len(src.Offsets) {
			cursor := encodeReferencedCursor(referencedCursor{ConversationID: ref.ID, Revision: src.Revision, BeforeOffset: src.Offsets[start]})
			result.NextCursor = &cursor
		}
	}
	window(start)
	truncated := slices.ContainsFunc(result.texts(), func(entry *referencedText) bool { return entry.Truncated })
	for {
		result.ResultTruncated = truncated
		out := review3Serialize(&result)
		excess := utf8.RuneCountInString(out) - referencedConversationResultChars
		if excess <= 0 {
			return out
		}
		truncated = true
		texts := result.texts()
		if _, ok := shrinkLargestReferencedText(texts, referencedConversationKeepTextChars); ok {
			continue
		}
		if len(result.Turns) > 1 {
			result.Turns = result.Turns[1:]
			window(result.Turns[0].start)
			continue
		}
		if _, ok := shrinkLargestReferencedText(texts, referencedConversationMinTextChars); ok {
			continue
		}
		if result.ResultTruncated != truncated {
			result.ResultTruncated = truncated
			excess = utf8.RuneCountInString(review3Serialize(&result)) - referencedConversationResultChars
			if excess <= 0 {
				return review3Serialize(&result)
			}
		}
		if !result.trimRemainder(excess) {
			result.ResultTruncated = true
			return review3Serialize(&result)
		}
	}
}

// review3Text draws text that stresses JSON escaping: quotes, backslashes,
// control characters, U+2028/2029, HTML characters, non-BMP and combining
// characters and invalid UTF-8, at lengths around the 300/1500/6000 limits.
func review3Text(r *rand.Rand) string {
	alphabet := []string{"a", "b", " ", "\"", "\\", "\x01", "\x1f", "\n", "\t", " ", " ", "<", ">", "&", "😀", "é", "é", "\xff", "中", "/"}
	var n int
	switch r.Intn(8) {
	case 0:
		n = 0
	case 1:
		n = r.Intn(3)
	case 2, 3:
		n = r.Intn(400)
	case 4, 5:
		n = 1000 + r.Intn(2000)
	default:
		n = 4000 + r.Intn(4000)
	}
	// Mostly one repeated character class per text keeps generation cheap while
	// still mixing escapes into long texts.
	var b strings.Builder
	heavy := alphabet[r.Intn(len(alphabet))]
	for range n {
		if r.Intn(4) == 0 {
			b.WriteString(alphabet[r.Intn(len(alphabet))])
		} else {
			b.WriteString(heavy)
		}
	}
	return b.String()
}

func review3History(r *rand.Rand) (referencedHistorySource, []int) {
	var messages []ai.Message
	var callIDs []string
	inert := func() ai.Message {
		switch r.Intn(6) {
		case 0:
			return ai.Message{Role: "system", Content: "sys"}
		case 1:
			return ai.Message{Role: "user", Origin: ai.OriginBackground, Content: "[notice]"}
		case 2:
			return ai.Message{Role: "assistant"}
		case 3:
			return ai.Message{Role: "user", Content: "  \n ", PromptContext: "context only"}
		case 4:
			return ai.Message{Role: "user", Parts: []ai.ContentPart{{Type: "image"}}}
		default:
			return ai.Message{Role: "assistant", Content: " \t"}
		}
	}
	n := r.Intn(120)
	for range n {
		if r.Intn(25) == 0 {
			for k := 20 + r.Intn(200); k > 0; k-- {
				messages = append(messages, inert())
			}
			continue
		}
		switch k := r.Intn(10); {
		case k < 3:
			m := ai.Message{Role: "user", Content: review3Text(r)}
			if r.Intn(5) == 0 {
				m.Content, m.Parts = "", []ai.ContentPart{{Type: "text", Text: review3Text(r)}, {Type: "image"}}
			}
			messages = append(messages, m)
		case k < 6:
			m := ai.Message{Role: "assistant", Content: review3Text(r)}
			for c := r.Intn(3); c > 0; c-- {
				call := ai.ToolCall{ID: fmt.Sprintf("c%d", r.Intn(30)), Type: "function"}
				if r.Intn(6) == 0 {
					call.ID = ""
				}
				call.Function.Name = fmt.Sprintf("Tool%d", r.Intn(5))
				if r.Intn(5) == 0 {
					call.ExitCode = 1
				}
				m.ToolCalls = append(m.ToolCalls, call)
				callIDs = append(callIDs, call.ID)
			}
			messages = append(messages, m)
		case k < 8:
			m := ai.Message{Role: "tool", Content: "out", Name: "Tool"}
			if r.Intn(3) == 0 {
				m.Content = "Error: failed"
			}
			if len(callIDs) > 0 && r.Intn(4) != 0 {
				m.ToolCallID = callIDs[r.Intn(len(callIDs))]
			} else {
				m.ToolCallID = fmt.Sprintf("orphan%d", r.Intn(3))
			}
			messages = append(messages, m)
		default:
			messages = append(messages, inert())
		}
	}
	offsets := make([]int, len(messages))
	next := r.Intn(3)
	for i := range offsets {
		offsets[i] = next
		next += 1 + r.Intn(3)
	}
	var compactions []session.Compaction
	summaries := []string{"", "  ", "summary A", "summary B " + strings.Repeat("\"\\", 2000), strings.Repeat("s", 7000)}
	for c := r.Intn(5); c > 0; c-- {
		compactions = append(compactions, session.Compaction{Cutoff: r.Intn(len(messages) + 3), Summary: summaries[r.Intn(len(summaries))]})
	}
	return referencedHistorySource{Messages: messages, Offsets: offsets, Compactions: compactions, Revision: "rev", UpdatedAt: time.UnixMilli(1700000000000)}, offsets
}

func review3MaxTurns(r *rand.Rand) int {
	if r.Intn(3) == 0 {
		return 1 + r.Intn(referencedConversationMaxTurns)
	}
	return 1 + r.Intn(3)
}

// The production renderer (skipping past the page limit, inert-message
// shortcut for has_more_before, incremental size accounting) returns exactly
// what the naive reference returns, and never more than the budget.
func TestReview3RenderMatchesNaiveReference(t *testing.T) {
	ref := protocol.ReferencedConversation{ID: "old \"1\"/é", Title: strings.Repeat("T\"", 100)}
	cases := 2500
	if testing.Short() {
		cases = 300
	}
	budgeted := 0
	for seed := range int64(cases) {
		r := rand.New(rand.NewSource(seed))
		src, offsets := review3History(r)
		maxTurns := review3MaxTurns(r)
		before := 0
		if len(offsets) > 0 && r.Intn(3) == 0 {
			before = offsets[r.Intn(len(offsets))]
		} else if r.Intn(5) == 0 {
			before = r.Intn(400) + 1
		}
		got := renderReferencedConversation(src, ref, maxTurns, before)
		// Each render mutates nothing in src, so the reference sees the same input.
		want := review3NaiveRender(src, ref, maxTurns, before)
		if got != want {
			t.Fatalf("seed %d (maxTurns=%d before=%d, %d messages): production and reference differ\nproduction: %.600s\nreference:  %.600s", seed, maxTurns, before, len(src.Messages), got, want)
		}
		if n := utf8.RuneCountInString(got); n > referencedConversationResultChars {
			t.Fatalf("seed %d: %d characters", seed, n)
		}
		if strings.Contains(got, `"result_truncated": true`) {
			budgeted++
		}
	}
	if budgeted < cases/10 {
		t.Fatalf("only %d of %d cases exercised the budget", budgeted, cases)
	}
}

// Many short turns: every text is below the 1500 floor yet the total is over
// the budget, so whole turns are dropped (no text is cut) and the dropped turns
// come back through next_cursor.
func TestReview3ShortTextsOverBudgetDropTurnsWithoutCutting(t *testing.T) {
	var messages []ai.Message
	var offsets []int
	for turn := range 20 {
		offsets = append(offsets, len(messages))
		messages = append(messages, ai.Message{Role: "user", Content: fmt.Sprintf("q%02d %s", turn, strings.Repeat("\"", 700))})
		offsets = append(offsets, len(messages))
		messages = append(messages, ai.Message{Role: "assistant", Content: strings.Repeat("\\", 1400)})
	}
	src := referencedHistorySource{Messages: messages, Offsets: offsets, Revision: "rev"}
	ref := protocol.ReferencedConversation{ID: "old-1", Title: "t"}
	out := renderReferencedConversation(src, ref, 20, 0)
	if out != review3NaiveRender(src, ref, 20, 0) {
		t.Fatal("production differs from the reference")
	}
	p := decodeReadConversation(t, out)
	if n := utf8.RuneCountInString(out); n > referencedConversationResultChars || len(p.Turns) >= 20 || !p.HasMoreBefore || p.ReturnedRawMessages != 2*len(p.Turns) {
		t.Fatalf("chars=%d turns=%d more=%v raw=%d", n, len(p.Turns), p.HasMoreBefore, p.ReturnedRawMessages)
	}
	for _, turn := range p.Turns {
		if turn.User.Truncated || turn.Assistant[0].Truncated {
			t.Fatalf("a text below the floor was cut: %+v", turn.User)
		}
	}
	seen := len(p.Turns)
	for cursor := p.NextCursor; cursor != nil; {
		decoded, err := decodeReferencedCursor(*cursor, ref.ID)
		if err != nil {
			t.Fatal(err)
		}
		page := decodeReadConversation(t, renderReferencedConversation(src, ref, 20, decoded.BeforeOffset))
		seen += len(page.Turns)
		cursor = page.NextCursor
	}
	if seen != 20 {
		t.Fatalf("pages returned %d turns, want 20", seen)
	}
}

// ---------------------------------------------------------------------------
// 3. Cancellation never yields a partial result.
// ---------------------------------------------------------------------------

func TestReview3CancellationAtEveryCheckReturnsTheError(t *testing.T) {
	// 9000 inert messages before a busy history: has_more_before scans them, and
	// the newest 20 turns are over the budget.
	busy, _ := busyReferencedHistory(30)
	var messages []ai.Message
	var offsets []int
	for range 9000 {
		messages = append(messages, ai.Message{Role: "system", Content: "x"})
	}
	messages = append(messages, busy...)
	for i := range messages {
		offsets = append(offsets, i)
	}
	src := referencedHistorySource{Messages: messages, Offsets: offsets, Compactions: []session.Compaction{{Cutoff: 3, Summary: strings.Repeat("s", 6000)}}, Revision: "rev"}
	ref := protocol.ReferencedConversation{ID: "old-1", Title: "t"}
	counter := &cancelAfterContext{Context: context.Background(), after: 1 << 62}
	full, err := renderReferencedConversationContext(counter, src, ref, 20, 0)
	if err != nil || !strings.Contains(full, `"result_truncated": true`) {
		t.Fatalf("uncancelled: err=%v", err)
	}
	checks := counter.calls.Load()
	for after := int64(1); after <= checks; after++ {
		ctx := &cancelAfterContext{Context: context.Background(), after: after}
		out, err := renderReferencedConversationContext(ctx, src, ref, 20, 0)
		if !errors.Is(err, context.Canceled) || out != "" {
			t.Fatalf("cancelled at check %d of %d: err=%v out=%.120q", after, checks, err, out)
		}
	}
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if out, err := renderReferencedConversationContext(ctx, src, ref, 20, 0); !errors.Is(err, context.DeadlineExceeded) || out != "" {
		t.Fatalf("expired deadline: err=%v out=%.120q", err, out)
	}
	tool := readConversationTool([]protocol.ReferencedConversation{{ID: "old-1", SessionID: "s1", Title: "t"}}, func(string) (session.HistorySnapshot, error) {
		t.Fatal("a cancelled call loaded the history")
		return session.HistorySnapshot{}, nil
	})
	if out, err := tool.Run(ctx, json.RawMessage(`{"conversation_id":"old-1"}`)); !errors.Is(err, context.DeadlineExceeded) || out != "" {
		t.Fatalf("tool with an expired deadline: err=%v out=%q", err, out)
	}
}

// ---------------------------------------------------------------------------
// 5. Request bodies and queued requests across a restart.
// ---------------------------------------------------------------------------

func review3PostRun(t *testing.T, base, rawOptions string) (int, string) {
	t.Helper()
	sess := createTestSession(t, base)
	body := fmt.Sprintf(`{"conversation_id":%q,"client_request_id":"r3-%s","prompt":"hi","options":{"referenced_conversations":%s}}`, sess.ID, sess.ID, rawOptions)
	resp, err := http.Post(base+"/v1/sessions/"+sess.ID+"/runs", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		return resp.StatusCode, string(raw)
	}
	review3WaitTerminal(t, base, sess.ID)
	return resp.StatusCode, string(raw)
}

func review3WaitTerminal(t *testing.T, base, sessionID string) {
	t.Helper()
	client := &http.Client{Timeout: 30 * time.Second}
	events, err := client.Get(base + "/v1/sessions/" + sessionID + "/events")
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
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		if event.Type == protocol.EventRunFailed || event.Type == protocol.EventRunCompleted {
			return
		}
	}
	t.Fatalf("no terminal event: %v", scanner.Err())
}

func TestReview3RunOptionShapes(t *testing.T) {
	model := &readConversationModel{next: func([]string) (string, bool) { return "", false }}
	_, server := readConversationFixture(t, model)
	for raw, want := range map[string]int{
		`null`: http.StatusAccepted,
		`[]`:   http.StatusAccepted,
		`[{"id":"a","session_id":"s","title":null}]`:                    http.StatusAccepted,
		`[{"id":"a","session_id":"s"},{"id":"a","session_id":"other"}]`: http.StatusAccepted,
		`"a"`:          http.StatusBadRequest,
		`{}`:           http.StatusBadRequest,
		`[1]`:          http.StatusBadRequest,
		`[null]`:       http.StatusBadRequest,
		`[{"id":"a"}]`: http.StatusBadRequest,
		`[{"id":"a","session_id":"s","Title":"t","x":1}]`: http.StatusBadRequest,
		`[{"id":"a","session_id":"s","id":"b"}]`:          http.StatusAccepted,
	} {
		if status, body := review3PostRun(t, server.URL, raw); status != want {
			t.Errorf("referenced_conversations=%s: status %d, want %d (%s)", raw, status, want, body)
		}
	}
}

// A queued request carrying references survives a restart and its run can
// still read the referenced conversation.
func TestReview3QueuedReferencesSurviveRestart(t *testing.T) {
	store := openReferenceTestStore(t)
	dir := t.TempDir()
	source := createStoredHistorySession(t, store, t.TempDir(), referencedFixtureHistory())
	idle := &readConversationModel{next: func([]string) (string, bool) { return "", false }}
	factory := func(model *readConversationModel) func(context.Context, string, protocol.ModelRef) (*agent.Agent, error) {
		return func(_ context.Context, _ string, m protocol.ModelRef) (*agent.Agent, error) {
			return agent.New(model, m.Model, 1024, "system"), nil
		}
	}
	first, err := New(Options{Store: store, EventDir: dir, DefaultCWD: t.TempDir(), Factory: factory(idle)})
	if err != nil {
		t.Fatal(err)
	}
	h1 := httptest.NewServer(first)
	sess := createTestSession(t, h1.URL)
	path := "/v1/sessions/" + sess.ID + "/queue"
	queueTestAction(t, h1.URL+path, "pause", "", 0)
	body := fmt.Sprintf(`{"request":{"client_request_id":"queued-ref","prompt":"see [conversation: Old](conversation:old%%201)","options":{"referenced_conversations":[{"id":" old 1 ","session_id":%q,"title":" Old "}]}}}`, source)
	resp, err := http.Post(h1.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("queue submit %d: %s", resp.StatusCode, raw)
	}
	first.Close()
	h1.Close()

	reader := &readConversationModel{next: func(results []string) (string, bool) {
		return `{"conversation_id":"conversation:old%201"}`, len(results) == 0
	}}
	second, err := New(Options{Store: store, EventDir: dir, DefaultCWD: t.TempDir(), Factory: factory(reader)})
	if err != nil {
		t.Fatal(err)
	}
	h2 := httptest.NewServer(second)
	t.Cleanup(func() { second.Close(); h2.Close() })
	out := queueTestGet(t, h2.URL+path)
	if len(out.Snapshot.Items) != 1 {
		t.Fatalf("restored queue: %+v", out.Snapshot)
	}
	queueTestAction(t, h2.URL+path, "resume", "", out.Snapshot.Revision)
	queueTestWait(t, h2.URL+path+"?client_request_id=queued-ref", func(out queueResponse) bool { return out.Receipt.State == "completed" })
	reader.mu.Lock()
	defer reader.mu.Unlock()
	if len(reader.results) != 1 {
		t.Fatalf("results = %q", reader.results)
	}
	payload := decodeReadConversation(t, reader.results[0])
	if payload.ConversationID != "old 1" || payload.Title != "Old" || len(payload.Turns) == 0 {
		t.Fatalf("replayed read = %.400s", reader.results[0])
	}
	offered := false
	for _, names := range reader.offered {
		offered = offered || slices.Contains(names, tools.ReadConversationToolName)
	}
	if !offered {
		t.Fatalf("replayed run was not offered ReadConversation: %v", reader.offered)
	}
}
