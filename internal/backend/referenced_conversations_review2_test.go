package backend

// Second review round of ReadConversation (referenced conversations). Tests whose
// comment starts with "Holds:" are passing guards kept for their value; the others
// reproduce a defect and fail until it is fixed.

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/Stack-Cairn/K-brain/internal/ai"
	"github.com/Stack-Cairn/K-brain/internal/protocol"
	"github.com/Stack-Cairn/K-brain/internal/session"
	"github.com/Stack-Cairn/K-brain/internal/tools"
)

// review2History is a generated persisted history whose every returnable text is
// tagged with a unique marker, so pages can be checked for gaps and overlaps.
type review2History struct {
	src  referencedHistorySource
	tags []string // returnable tags in history order (summaries by cutoff)
}

func review2Generate(seed int64, length, filler int) review2History {
	r := rand.New(rand.NewSource(seed))
	var src referencedHistorySource
	type tagged struct {
		order float64
		tag   string
	}
	var expected []tagged
	pad := strings.Repeat("x", filler)
	var pending []string
	offset := r.Intn(4)
	add := func(m ai.Message) {
		src.Offsets = append(src.Offsets, offset)
		offset += 1 + r.Intn(3) // non-contiguous after rewinds/truncates
		src.Messages = append(src.Messages, m)
	}
	if r.Intn(2) == 0 {
		add(ai.Message{Role: "system", Content: "system prompt"})
	}
	for i := 0; len(src.Messages) < length; i++ {
		idx := len(src.Messages)
		tag := fmt.Sprintf("m%05d", idx)
		switch k := r.Intn(20); {
		case k < 6:
			add(ai.Message{Role: "user", Content: tag + " " + pad})
			expected = append(expected, tagged{float64(idx), tag})
		case k < 8:
			add(ai.Message{Role: "user", Origin: ai.OriginBackground, Content: "[notice] " + pad})
		case k < 9:
			add(ai.Message{Role: "user", Content: "   "}) // a turn without text
		case k < 15:
			m := ai.Message{Role: "assistant"}
			if r.Intn(3) != 0 {
				m.Content = tag + " " + pad
				expected = append(expected, tagged{float64(idx), tag})
			}
			for c := r.Intn(3); c > 0; c-- {
				call := ai.ToolCall{ID: fmt.Sprintf("call-%d-%d", idx, c), Type: "function"}
				call.Function.Name = "Read"
				m.ToolCalls = append(m.ToolCalls, call)
				pending = append(pending, call.ID)
			}
			add(m)
		case k < 19:
			id := "orphan"
			if len(pending) > 0 {
				id, pending = pending[0], pending[1:]
			}
			add(ai.Message{Role: "tool", ToolCallID: id, Name: "Read", Content: "tool body"})
		default:
			add(ai.Message{Role: "system", Content: "late system"})
		}
	}
	total := len(src.Messages)
	for c := r.Intn(4); c > 0; c-- {
		cutoff := r.Intn(total + 3)
		tag := fmt.Sprintf("c%05d-%d", cutoff, c)
		src.Compactions = append(src.Compactions, session.Compaction{Cutoff: cutoff, Summary: tag + " " + pad})
		// A summary sorts just before the message at its cutoff.
		expected = append(expected, tagged{float64(cutoff) - 0.5 + float64(c)*0.01, tag})
	}
	src.Revision = fmt.Sprintf("rev-%d", seed)
	slices.SortStableFunc(expected, func(a, b tagged) int {
		switch {
		case a.order < b.order:
			return -1
		case a.order > b.order:
			return 1
		}
		return 0
	})
	h := review2History{src: src}
	for _, e := range expected {
		h.tags = append(h.tags, e.tag)
	}
	return h
}

type review2Page struct {
	ReturnedTurns           int     `json:"returned_turns"`
	ReturnedRawMessages     int     `json:"returned_raw_messages"`
	FilteredToolResultCount int     `json:"filtered_tool_result_count"`
	ResultTruncated         bool    `json:"result_truncated"`
	HasMoreBefore           bool    `json:"has_more_before"`
	NextCursor              *string `json:"next_cursor"`
	Summaries               []struct {
		Text string `json:"text"`
	} `json:"summaries"`
	Turns []struct {
		User      *struct{ Text string }   `json:"user"`
		Assistant []struct{ Text string }  `json:"assistant"`
		Tools     []referencedToolActivity `json:"tools"`
	} `json:"turns"`
}

func review2Tag(text string) string {
	if i := strings.IndexByte(text, ' '); i > 0 {
		return text[:i]
	}
	return text
}

// review2Walk pages through the whole history and checks that the pages tile
// the messages: every returnable text appears exactly once, in order; the raw
// message and tool result counts match each page's window; has_more_before and
// next_cursor agree, and the result stays within the budget.
func review2Walk(t *testing.T, h review2History, maxTurns int) {
	t.Helper()
	ref := protocol.ReferencedConversation{ID: "old-1", SessionID: "s-1", Title: "Generated"}
	total := len(h.src.Messages)
	end, before := total, 0
	var pages [][]string
	for page := 0; ; page++ {
		if page > total+5 {
			t.Fatalf("paging did not stop after %d pages", page)
		}
		out := renderReferencedConversation(h.src, ref, maxTurns, before)
		if n := utf8.RuneCountInString(out); n > referencedConversationResultChars {
			t.Fatalf("page %d has %d characters", page, n)
		}
		var p review2Page
		if err := json.Unmarshal([]byte(out), &p); err != nil {
			t.Fatalf("page %d is not JSON: %v", page, err)
		}
		if p.HasMoreBefore != (p.NextCursor != nil) {
			t.Fatalf("page %d: has_more_before=%v next_cursor=%v", page, p.HasMoreBefore, p.NextCursor)
		}
		if p.ReturnedTurns != len(p.Turns) {
			t.Fatalf("page %d: returned_turns=%d for %d turns", page, p.ReturnedTurns, len(p.Turns))
		}
		// Without a cursor the window may stop above leading messages that hold
		// nothing returnable; the tag check below proves nothing was lost.
		start := end - p.ReturnedRawMessages
		if start < 0 {
			t.Fatalf("page %d: returned_raw_messages=%d above window end %d", page, p.ReturnedRawMessages, end)
		}
		if p.NextCursor != nil {
			c, err := decodeReferencedCursor(*p.NextCursor, ref.ID)
			if err != nil {
				t.Fatal(err)
			}
			start = slices.Index(h.src.Offsets, c.BeforeOffset)
			if start < 0 || start >= end {
				t.Fatalf("page %d: cursor offset %d outside window end %d", page, c.BeforeOffset, end)
			}
			before = c.BeforeOffset
		}
		if p.ReturnedRawMessages != end-start {
			t.Fatalf("page %d: returned_raw_messages=%d, window is [%d,%d)", page, p.ReturnedRawMessages, start, end)
		}
		if want := countReferencedToolResults(h.src.Messages[start:end]); p.FilteredToolResultCount != want {
			t.Fatalf("page %d: filtered_tool_result_count=%d, want %d", page, p.FilteredToolResultCount, want)
		}
		var tags []string
		for _, s := range p.Summaries {
			tags = append(tags, review2Tag(s.Text))
		}
		for _, turn := range p.Turns {
			if turn.User != nil {
				tags = append(tags, review2Tag(turn.User.Text))
			}
			for _, a := range turn.Assistant {
				tags = append(tags, review2Tag(a.Text))
			}
		}
		if page > 0 && len(p.Turns)+len(p.Summaries) == 0 {
			t.Fatalf("page %d reached through next_cursor is empty", page)
		}
		pages = append([][]string{tags}, pages...)
		if p.NextCursor == nil {
			break
		}
		end = start
	}
	var got []string
	for _, tags := range pages {
		got = append(got, tags...)
	}
	// Summaries are listed first within a page; compare as sets per page order.
	sortedGot, sortedWant := slices.Clone(got), slices.Clone(h.tags)
	slices.Sort(sortedGot)
	slices.Sort(sortedWant)
	if !slices.Equal(sortedGot, sortedWant) {
		t.Fatalf("pages returned %d texts, history has %d returnable texts\n got  %v\n want %v", len(got), len(h.tags), got, h.tags)
	}
	var messageTags []string
	for _, tag := range got {
		if strings.HasPrefix(tag, "m") {
			messageTags = append(messageTags, tag)
		}
	}
	if !slices.IsSorted(messageTags) {
		t.Fatalf("message texts out of order across pages: %v", messageTags)
	}
}

// Holds: paging tiles the history without gaps or overlaps for generated
// histories mixing system messages, background notices, turns without text,
// assistant/tool runs without a user message, orphan tool results,
// non-contiguous offsets and compaction cutoffs inside, at and past the end;
// with short texts and with texts large enough to force budget drops.
func TestReview2PagingTilesGeneratedHistories(t *testing.T) {
	for seed := int64(1); seed <= 60; seed++ {
		for _, filler := range []int{8, 4000} {
			length := int(seed*7) % 150
			h := review2Generate(seed, length, filler)
			for _, maxTurns := range []int{1, 2, 3, 8, 20} {
				t.Run(fmt.Sprintf("seed%d/len%d/fill%d/turns%d", seed, length, filler, maxTurns), func(t *testing.T) {
					review2Walk(t, h, maxTurns)
				})
			}
		}
	}
}

// Holds: a single newest turn of 5000 tool calls with long names, a 240-character
// title, a 256-character id and several long compaction summaries still fits the
// budget, and control characters (escaped to six characters each) do too.
func TestReview2SingleTurnWorstCaseFitsBudget(t *testing.T) {
	assistant := ai.Message{Role: "assistant", Content: strings.Repeat("\x01", 9000)}
	for i := range 5000 {
		call := ai.ToolCall{ID: fmt.Sprintf("c%d", i), Type: "function"}
		call.Function.Name = fmt.Sprintf("mcp__server__tool_with_a_long_name_%04d", i)
		assistant.ToolCalls = append(assistant.ToolCalls, call)
	}
	src := referencedHistorySource{
		Messages: []ai.Message{{Role: "user", Content: strings.Repeat("\"\\", 5000)}, assistant},
		Offsets:  []int{0, 1},
		Revision: "rev",
	}
	for c := range 40 {
		src.Compactions = append(src.Compactions, session.Compaction{Cutoff: 2 + c, Summary: fmt.Sprintf("%d %s", c, strings.Repeat(" ", 7000))})
	}
	ref := protocol.ReferencedConversation{ID: strings.Repeat("i", maxReferencedConversationIDChars), Title: strings.Repeat("\x02", maxReferencedConversationTitleChars)}
	for _, maxTurns := range []int{1, 20} {
		out := renderReferencedConversation(src, ref, maxTurns, 0)
		if n := utf8.RuneCountInString(out); n > referencedConversationResultChars {
			t.Fatalf("max_turns %d: result has %d characters", maxTurns, n)
		}
		var p review2Page
		if err := json.Unmarshal([]byte(out), &p); err != nil || !p.ResultTruncated || len(p.Turns) != 1 {
			t.Fatalf("max_turns %d: %v truncated=%v turns=%d", maxTurns, err, p.ResultTruncated, len(p.Turns))
		}
	}
}

// review2Timed fails when render takes longer than limit.
func review2Timed(t *testing.T, name string, limit time.Duration, f func()) {
	t.Helper()
	started := time.Now()
	done := make(chan struct{})
	go func() { f(); close(done) }()
	select {
	case <-done:
		t.Logf("%s: %v", name, time.Since(started))
	case <-time.After(limit):
		t.Fatalf("%s: still running after %v", name, limit)
	}
}

// Holds: long histories render in bounded time: 100000 short messages with a
// tool-heavy tail that forces turn drops (each drop re-projects the whole
// prefix), and one turn of 160 assistant texts of 6000 characters (many shrink
// rounds, each serializing the result).
func TestReview2RenderTimeOnLongHistories(t *testing.T) {
	ref := protocol.ReferencedConversation{ID: "old-1", SessionID: "s-1", Title: "Long"}
	var src referencedHistorySource
	add := func(m ai.Message) {
		src.Offsets = append(src.Offsets, len(src.Messages))
		src.Messages = append(src.Messages, m)
	}
	for len(src.Messages) < 100000 {
		add(ai.Message{Role: "user", Content: "q"})
		add(ai.Message{Role: "assistant", Content: "a"})
	}
	busy, _ := busyReferencedHistory(40)
	for _, m := range busy {
		add(m)
	}
	src.Revision = "rev"
	review2Timed(t, "100k messages, drops", 20*time.Second, func() {
		out := renderReferencedConversation(src, ref, 20, 0)
		var p review2Page
		if json.Unmarshal([]byte(out), &p) != nil || !p.HasMoreBefore || len(p.Turns) >= 20 {
			t.Errorf("expected a page with dropped turns, got %d turns", len(p.Turns))
		}
	})

	var wide referencedHistorySource
	wide.Messages = append(wide.Messages, ai.Message{Role: "user", Content: "start"})
	for i := range 400 {
		wide.Messages = append(wide.Messages, ai.Message{Role: "assistant", Content: fmt.Sprintf("%d %s", i, strings.Repeat("z", 6000))})
	}
	for i := range wide.Messages {
		wide.Offsets = append(wide.Offsets, i)
	}
	wide.Revision = "rev"
	review2Timed(t, "one turn, 160 long assistant texts", 20*time.Second, func() {
		_ = renderReferencedConversation(wide, ref, 20, 0)
	})
}

// A long run of messages the projection never returns (here empty assistant
// messages, as left by stopped or empty replies, and background notices) makes
// the page loop step back max_turns raw messages at a time and re-project the
// whole growing window on every step: quadratic in the run's length. With
// max_turns 1 and 60000 such messages above one real turn, one call takes
// far longer than any other read.
func TestReview2PageLoopOverNonReturnableTailIsNotQuadratic(t *testing.T) {
	ref := protocol.ReferencedConversation{ID: "old-1", SessionID: "s-1", Title: "Quiet"}
	src := referencedHistorySource{Revision: "rev"}
	add := func(m ai.Message) {
		src.Offsets = append(src.Offsets, len(src.Messages))
		src.Messages = append(src.Messages, m)
	}
	add(ai.Message{Role: "user", Content: "the only question"})
	add(ai.Message{Role: "assistant", Content: "the only answer"})
	for i := range 60000 {
		if i%2 == 0 {
			add(ai.Message{Role: "assistant"})
		} else {
			add(ai.Message{Role: "user", Origin: ai.OriginBackground, Content: "[process exited]"})
		}
	}
	review2Timed(t, "60000 non-returnable messages, max_turns 1", 2*time.Second, func() {
		out := renderReferencedConversation(src, ref, 1, 0)
		if !strings.Contains(out, "the only answer") {
			t.Errorf("the real turn was not found")
		}
	})
}

// The client writes a link as conversation:<encodeURIComponent(id)>. When one
// referenced id happens to be the encoded form of another (the author's own
// fixture pairs "100%25 done" with "100% done"), the model copying the second
// entry's link verbatim gets the first entry's history: after the scheme is cut
// the rest is matched raw before it is decoded.
func TestReview2LinkResolvesToTheEntryItEncodes(t *testing.T) {
	refs := []protocol.ReferencedConversation{
		{ID: "a%2Fb", SessionID: "s-literal", Title: "Literal percent"},
		{ID: "a/b", SessionID: "s-slash", Title: "Slash"},
	}
	// encodeURIComponent("a/b") == "a%2Fb"; encodeURIComponent("a%2Fb") == "a%252Fb".
	links := map[string]string{"conversation:a%2Fb": "s-slash", "conversation:a%252Fb": "s-literal"}
	for link, want := range links {
		ref, ok := resolveReferencedConversation(refs, link)
		if !ok || ref.SessionID != want {
			t.Errorf("link %q resolved to %q (ok=%v), it encodes the entry of %q", link, ref.SessionID, ok, want)
		}
	}
}

// Holds: the wake template removes ReadConversation from Enabled and Disabled as
// well as Policies, never touches the accepted run's selection, keeps a
// client tool's policy when the run had no references, and copes with nil Tools.
func TestReview2WakeTemplateSelectionEdges(t *testing.T) {
	refs := []protocol.ReferencedConversation{{ID: "a", SessionID: "s", Title: "a"}}
	name := tools.ReadConversationToolName
	sel := &protocol.ToolSelection{Policies: map[string]string{name: "deny", "Bash": "ask"}, Enabled: []string{name, "Read"}, Disabled: []string{"Write", name}}
	options := &protocol.RunOptions{ReferencedConversations: refs, Tools: sel}
	got := withoutReadConversationPolicy(options)
	if got == sel || fmt.Sprint(got.Policies) != "map[Bash:ask]" || fmt.Sprint(got.Enabled) != "[Read]" || fmt.Sprint(got.Disabled) != "[Write]" {
		t.Fatalf("stripped selection = %+v", got)
	}
	if fmt.Sprint(sel.Policies) != "map[Bash:ask ReadConversation:deny]" || fmt.Sprint(sel.Enabled) != "[ReadConversation Read]" || fmt.Sprint(sel.Disabled) != "[Write ReadConversation]" {
		t.Fatalf("accepted selection changed: %+v", sel)
	}
	if withoutReadConversationPolicy(&protocol.RunOptions{ReferencedConversations: refs}) != nil {
		t.Fatal("nil Tools became non-nil")
	}
	only := &protocol.ToolSelection{Policies: map[string]string{name: "allow"}}
	empty := withoutReadConversationPolicy(&protocol.RunOptions{ReferencedConversations: refs, Tools: only})
	if empty == nil || len(empty.Policies) != 0 {
		t.Fatalf("selection of only ReadConversation = %+v", empty)
	}
	if _, err := normalizeRunOptions(&protocol.RunOptions{Tools: empty}, t.TempDir(), nil); err != nil {
		t.Fatalf("emptied selection does not normalize: %v", err)
	}
}

// goalReadModel answers goal rounds: each round reads the referenced
// conversation by its link form; after the second read it also tries a session
// that was not selected, then declares the goal met. It records the tool names
// offered and every ReadConversation result.
type goalReadModel struct {
	scriptedClient
	mu       sync.Mutex
	other    string
	requests int
	offered  [][]string
	results  []string
}

func (c *goalReadModel) Clone() ai.Client { return c }
func (c *goalReadModel) Stream(_ context.Context, request ai.Request, text, _ func(string), _ func(string, string, string)) (ai.Message, ai.Usage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.requests++
	var names []string
	for _, tool := range request.Tools {
		names = append(names, tool.Function.Name)
	}
	c.offered = append(c.offered, names)
	stop := func(reply string) (ai.Message, ai.Usage, error) {
		text(reply)
		return ai.Message{Role: "assistant", Content: reply, StopReason: ai.StopReasonStop}, ai.Usage{}, nil
	}
	read := func(args string) (ai.Message, ai.Usage, error) {
		call := ai.ToolCall{ID: fmt.Sprintf("goal-read-%d", c.requests), Type: "function"}
		call.Function.Name, call.Function.Arguments = tools.ReadConversationToolName, args
		return ai.Message{Role: "assistant", ToolCalls: []ai.ToolCall{call}, StopReason: ai.StopReasonToolUse}, ai.Usage{}, nil
	}
	last := request.Messages[len(request.Messages)-1]
	if last.Role == "tool" {
		c.results = append(c.results, last.Content)
		switch len(c.results) {
		case 1:
			return stop("read it, continuing")
		case 2:
			return read(fmt.Sprintf(`{"conversation_id":%q}`, c.other))
		default:
			return stop("GOAL_MET — both rounds read the referenced conversation")
		}
	}
	if !slices.Contains(names, tools.ReadConversationToolName) {
		return stop("no ReadConversation offered")
	}
	return read(`{"conversation_id":"conversation:old-1","max_turns":2}`)
}

// Holds: a goal round started by the backend keeps the starting round's
// references: ReadConversation is still offered, still reads the same
// conversation, and the authorized set is unchanged (another stored session is
// refused as not selected).
func TestReview2GoalContinuationKeepsReadConversation(t *testing.T) {
	model := &goalReadModel{}
	store, base := newGoalServer(t, model)
	source := createStoredHistorySession(t, store, t.TempDir(), referencedFixtureHistory())
	model.other = createStoredHistorySession(t, store, t.TempDir(), referencedFixtureHistory())
	sess := createTestSession(t, base)
	options := &protocol.RunOptions{
		ReferencedConversations: []protocol.ReferencedConversation{{ID: "old-1", SessionID: source, Title: "Earlier work"}},
		Tools:                   &protocol.ToolSelection{Policies: map[string]string{tools.ReadConversationToolName: "allow"}},
	}
	status, state := postGoal(t, base, sess.ID, protocol.GoalRequest{Action: "set", Goal: "use [conversation: Earlier work](conversation:old-1)", Run: &protocol.PromptRequest{ClientRequestID: "goal-ref-1", Options: options}})
	if status != http.StatusOK || state.Status != "active" {
		t.Fatalf("set: %d %+v", status, state)
	}
	waitGoal(t, base, sess.ID, func(s protocol.GoalState) bool { return s.Status == "met" })

	model.mu.Lock()
	offered, results := slices.Clone(model.offered), slices.Clone(model.results)
	model.mu.Unlock()
	if len(results) != 3 {
		t.Fatalf("ReadConversation results = %q (offered %v)", results, offered)
	}
	for i, result := range results[:2] {
		if strings.HasPrefix(result, "Error") || !strings.Contains(result, "Previous answer") || !strings.Contains(result, `"conversation_id": "old-1"`) {
			t.Fatalf("round %d result = %.300s", i+1, result)
		}
	}
	if !strings.Contains(results[2], errReferencedConversationNotSelected) {
		t.Fatalf("unselected session in the continuing round = %.300s", results[2])
	}
	for i, names := range offered {
		if !slices.Contains(names, tools.ReadConversationToolName) {
			t.Fatalf("request %d did not offer ReadConversation: %v", i, names)
		}
	}
}

// docs/liveagent-backend.md: "页边界可能多出一个回合". The page loop only checks
// the turn count between pages of max_turns raw messages, so a page that ends
// one turn short is followed by a whole page of turns: here 15 turns for
// max_turns 8. Runs that failed or were stopped before replying leave such
// consecutive user messages.
func TestReview2PageBoundaryAddsAtMostOneTurn(t *testing.T) {
	src := referencedHistorySource{Revision: "rev"}
	add := func(m ai.Message) {
		src.Offsets = append(src.Offsets, len(src.Messages))
		src.Messages = append(src.Messages, m)
	}
	for i := range 8 {
		add(ai.Message{Role: "user", Content: fmt.Sprintf("retry %d", i)})
	}
	add(ai.Message{Role: "user", Content: "question"})
	add(ai.Message{Role: "assistant", Content: "answer"})
	for i := range 6 {
		add(ai.Message{Role: "user", Content: fmt.Sprintf("stopped %d", i)})
	}
	out := renderReferencedConversation(src, protocol.ReferencedConversation{ID: "old-1", Title: "t"}, 8, 0)
	var p review2Page
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatal(err)
	}
	if p.ReturnedTurns > 8+1 {
		t.Fatalf("max_turns 8 returned %d turns", p.ReturnedTurns)
	}
}
