package session

import (
	"bytes"
	"errors"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

func openGenerationStore(t *testing.T) (*Store, string) {
	t.Helper()
	store, err := OpenProjectHome(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	id, err := store.Create(t.TempDir(), "model", "provider")
	if err != nil {
		t.Fatal(err)
	}
	return store, id
}

// 一次运行里保存多次：每轮工具结束一次，结束时再一次。自己上一次的保存
// 不能让下一次保存以为记录被别处改写，无论消息写进文件后形状变没变。
func TestSaveHistoryTwiceIsNotStale(t *testing.T) {
	shapes := map[string]ai.Message{
		"string":           {Role: "tool", ToolCallID: "c1", Content: "plain"},
		"single text part": {Role: "tool", ToolCallID: "c1", Parts: []ai.ContentPart{{Type: "text", Text: "only part"}}},
		"text part with type hint": {Role: "tool", ToolCallID: "c1", Parts: []ai.ContentPart{
			{Type: "text", Text: "lead", MimeType: "text/plain"}, {Type: "text", Text: "tail"}}},
	}
	for name, toolResult := range shapes {
		t.Run(name, func(t *testing.T) {
			store, id := openGenerationStore(t)
			h, msgs, err := store.History(id, []ai.Message{{Role: "system", Content: "system"}})
			if err != nil {
				t.Fatal(err)
			}
			msgs = append(msgs, ai.Message{Role: "user", Content: "q"}, ai.Message{Role: "assistant", Content: "calling"}, toolResult)
			if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
				t.Fatalf("step save: %v", err)
			}
			if stale, err := store.HistoryStale(id, h); err != nil || stale {
				t.Fatalf("stale after own save = %v, %v", stale, err)
			}
			msgs = append(msgs, ai.Message{Role: "assistant", Content: "final answer"})
			if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
				t.Fatalf("final save: %v", err)
			}
			_, stored, err := store.Load(id)
			if err != nil {
				t.Fatal(err)
			}
			if got := stored[len(stored)-1].Content; got != "final answer" {
				t.Fatalf("final answer not stored, last = %q", got)
			}
		})
	}
}

// 标题、用量这类只改元数据的写入不推进计数，运行中的回合照常保存。
func TestMetadataWriteDoesNotStaleHistory(t *testing.T) {
	store, id := openGenerationStore(t)
	h, msgs, err := store.History(id, []ai.Message{{Role: "system", Content: "system"}})
	if err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs, ai.Message{Role: "user", Content: "q"})
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetTitle(id, "renamed while running"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetPinned(id, true); err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs, ai.Message{Role: "assistant", Content: "a"})
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatalf("save after metadata writes: %v", err)
	}
}

// 不认识写入计数的旧版本改写文件时会把计数丢掉。它只改了元数据时不算记录被改写，
// 回合照常保存；它改了消息时才算。
func TestLegacyWriterStalesHistory(t *testing.T) {
	store, id := openGenerationStore(t)
	h, msgs, err := store.History(id, []ai.Message{{Role: "system", Content: "system"}})
	if err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs, ai.Message{Role: "user", Content: "q"})
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatal(err)
	}
	path := store.TranscriptPath(id)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stripped := regexp.MustCompile(`,"history_stamp":"[0-9a-f]+"`).ReplaceAll(data, nil)
	if bytes.Equal(stripped, data) {
		t.Fatal("transcript carries no history_stamp")
	}
	if err := os.WriteFile(path, stripped, 0o600); err != nil {
		t.Fatal(err)
	}
	if stale, err := store.HistoryStale(id, h); err != nil || stale {
		t.Fatalf("stale after legacy metadata rewrite = %v, %v", stale, err)
	}
	msgs = append(msgs, ai.Message{Role: "assistant", Content: "a"})
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatalf("save after legacy metadata rewrite: %v", err)
	}

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	stripped = regexp.MustCompile(`,"history_stamp":"[0-9a-f]+"`).ReplaceAll(data, nil)
	edited := bytes.Replace(stripped, []byte(`"content":"q"`), []byte(`"content":"edited elsewhere"`), 1)
	if bytes.Equal(edited, data) || bytes.Equal(edited, stripped) {
		t.Fatal("legacy edit did not change the transcript")
	}
	if err := os.WriteFile(path, edited, 0o600); err != nil {
		t.Fatal(err)
	}
	if stale, err := store.HistoryStale(id, h); err != nil || !stale {
		t.Fatalf("stale after legacy message edit = %v, %v", stale, err)
	}
	msgs = append(msgs, ai.Message{Role: "user", Content: "next"})
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); !errors.Is(err, ErrHistoryStale) {
		t.Fatalf("save over legacy message edit = %v", err)
	}
}

// 加载时文件还没有计数（旧版本写的），之后旧版本进程又改了消息：靠内容比对发现。
func TestLegacyFileChangeStalesHistory(t *testing.T) {
	store, id := openGenerationStore(t)
	if err := store.Save(id, 0, []ai.Message{{Role: "system", Content: "system"}, {Role: "user", Content: "q"}}, "model", "provider"); err != nil {
		t.Fatal(err)
	}
	path := store.TranscriptPath(id)
	strip := func() []byte {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		data = regexp.MustCompile(`,"history_stamp":"[0-9a-f]+"`).ReplaceAll(data, nil)
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return data
	}
	legacy := strip()
	h, _, err := store.History(id, []ai.Message{{Role: "system", Content: "system"}})
	if err != nil {
		t.Fatal(err)
	}
	if stale, err := store.HistoryStale(id, h); err != nil || stale {
		t.Fatalf("stale right after load = %v, %v", stale, err)
	}
	changed := bytes.Replace(legacy, []byte(`"content":"q"`), []byte(`"content":"edited elsewhere"`), 1)
	if bytes.Equal(changed, legacy) {
		t.Fatal("user message not found in transcript")
	}
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if stale, err := store.HistoryStale(id, h); err != nil || !stale {
		t.Fatalf("stale after legacy edit = %v, %v", stale, err)
	}
}

// 回合运行中别处改了一条旧消息：保存不丢本轮新生成的消息，也不把旧消息盖回去。
func TestStaleSaveAppendsNewMessagesWhileRunning(t *testing.T) {
	store, id := openGenerationStore(t)
	first := leaseTestMessages("one", "two")
	if err := store.Save(id, 0, first, "model", "provider"); err != nil {
		t.Fatal(err)
	}
	lease, err := store.AcquireRun(id, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	h, msgs, err := store.History(id, first[:1])
	if err != nil {
		t.Fatal(err)
	}
	edited := leaseTestMessages("one edited", "two")
	if err := store.Save(id, 0, edited, "model", "provider"); err != nil {
		t.Fatal(err)
	}
	msgs = append(msgs, ai.Message{Role: "user", Content: "three"}, ai.Message{Role: "assistant", Content: "tool round"})
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatalf("step save over edited history: %v", err)
	}
	// 同一回合的下一次保存仍然只追加。
	msgs = append(msgs, ai.Message{Role: "assistant", Content: "final answer"})
	if err := store.SaveHistory(id, h, msgs, "model", "provider"); err != nil {
		t.Fatalf("final save over edited history: %v", err)
	}
	_, stored, err := store.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, m := range stored {
		got = append(got, m.Content)
	}
	want := []string{"system", "one edited", "two", "three", "tool round", "final answer"}
	if !slices.Equal(got, want) {
		t.Fatalf("stored = %q, want %q", got, want)
	}
	// 下一个回合开始前要从磁盘重新加载。
	if stale, err := store.HistoryStale(id, h); err != nil || !stale {
		t.Fatalf("stale after appending over edited history = %v, %v", stale, err)
	}
}

// 接不上的三种情况都拒绝：没有运行租约、别处也追加了消息、原来的末尾被删了。
func TestStaleSaveRefusals(t *testing.T) {
	first := leaseTestMessages("one", "two")
	cases := map[string]struct {
		lease  bool
		change func(t *testing.T, store *Store, id string)
	}{
		"no run lease": {false, func(t *testing.T, store *Store, id string) {
			if err := store.Save(id, 0, leaseTestMessages("one edited", "two"), "model", "provider"); err != nil {
				t.Fatal(err)
			}
		}},
		"appended elsewhere": {true, func(t *testing.T, store *Store, id string) {
			if err := store.Save(id, 0, leaseTestMessages("one", "two", "elsewhere"), "model", "provider"); err != nil {
				t.Fatal(err)
			}
		}},
		"tail deleted": {true, func(t *testing.T, store *Store, id string) {
			if err := store.DeleteFrom(id, 2); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			store, id := openGenerationStore(t)
			if err := store.Save(id, 0, first, "model", "provider"); err != nil {
				t.Fatal(err)
			}
			if tc.lease {
				lease, err := store.AcquireRun(id, "test")
				if err != nil {
					t.Fatal(err)
				}
				defer lease.Release()
			}
			h, msgs, err := store.History(id, first[:1])
			if err != nil {
				t.Fatal(err)
			}
			tc.change(t, store, id)
			before := store.RawMessages(id)
			msgs = append(msgs, ai.Message{Role: "assistant", Content: "final answer"})
			if err := store.SaveHistory(id, h, msgs, "model", "provider"); !errors.Is(err, ErrHistoryStale) {
				t.Fatalf("save = %v, want ErrHistoryStale", err)
			}
			if after := store.RawMessages(id); len(after) != len(before) {
				t.Fatalf("refused save changed the transcript: %d -> %d messages", len(before), len(after))
			}
		})
	}
}
