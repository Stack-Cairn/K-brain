package session

import (
	"fmt"
	"slices"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

type History struct {
	prefix      int
	start       int
	refs        []int
	raw         []int
	next        int
	pending     map[int]ai.Message
	compactions []Compaction
	// generation 是这个 History 最后一次与磁盘同步（加载或保存）时会话的写入计数
	// （sessionData.Generation）。别处随后改写消息会推进磁盘上的计数，保存时据此拒绝覆盖。
	// 比的是计数而不是内容：消息写进文件再读出来形状可能变，按内容比会把自己的
	// 写入当成别处的改写。
	generation uint64
	// tracked 为真表示这个 History 来自磁盘上的会话；零值 History 不参与过期判断。
	tracked bool
	// revision 是同步时的记录版本（内容哈希），只在磁盘计数为 0 时使用：
	// 旧版本写的文件没有计数，旧版本进程改写文件时也会把计数丢掉，
	// 这两种情况下靠内容比对判断消息有没有变。
	revision string
	// synced 是最后一次与磁盘同步时的 next：序号小于它的消息磁盘上已有，
	// 大于等于它的是此后在内存里新增、还没写进磁盘的消息。
	synced int
}

// HistoryStale 报告磁盘上会话 id 的消息是否已被别处修改，与 h 最后一次加载或保存时不同。
func (s *Store) HistoryStale(id string, h *History) (bool, error) {
	if h == nil || !h.tracked {
		return false, nil
	}
	d, err := s.get(id)
	if err != nil {
		return false, err
	}
	return h.staleAgainst(d), nil
}

// staleAgainst 报告磁盘上的记录 d 是否在 h 最后一次同步之后被别处改写。
func (h *History) staleAgainst(d *sessionData) bool {
	if !h.tracked {
		return false
	}
	// 磁盘上没有计数：文件是旧版本写的，或者旧版本进程重写时把计数丢掉了。
	// 旧版本只改标题、用量这类元数据也会走到这里，所以看消息内容有没有变。
	if d.Generation == 0 {
		return h.revision != d.revision()
	}
	return d.Generation != h.generation
}

func (h *History) staleError(d *sessionData) error {
	return fmt.Errorf("%w (history generation %d, expected %d)", ErrHistoryStale, d.Generation, h.generation)
}

// syncedWith 记下 h 与磁盘上的记录 d 一致。
func (h *History) syncedWith(d *sessionData) {
	h.tracked, h.generation = true, d.Generation
	// write 刚算过写出内容的记录版本，放在 baseline 里；从磁盘读出的 d 现算。
	if d.hasBaseline {
		h.revision = d.baseline
	} else {
		h.revision = d.revision()
	}
}

func (h *History) Clone() *History {
	if h == nil {
		return nil
	}
	clone := *h
	clone.refs = append([]int(nil), h.refs...)
	clone.raw = append([]int(nil), h.raw...)
	clone.pending = make(map[int]ai.Message, len(h.pending))
	for seq, msg := range h.pending {
		clone.pending[seq] = msg
	}
	clone.compactions = append([]Compaction(nil), h.compactions...)
	return &clone
}

func (s *Store) History(id string, initial []ai.Message) (*History, []ai.Message, error) {
	d, err := s.get(id)
	if err != nil {
		return nil, nil, err
	}
	h, msgs := d.history(initial)
	return h, msgs, nil
}

func (d *sessionData) history(initial []ai.Message) (*History, []ai.Message) {
	h := &History{prefix: len(initial), raw: sortedKeys(d.Messages), pending: map[int]ai.Message{}}
	h.syncedWith(d)
	if len(h.raw) > 0 {
		h.next = h.raw[len(h.raw)-1] + 1
		h.start = h.raw[0]
		if d.Messages[h.start].Role == "system" {
			h.start++
		}
	}
	h.synced = h.next
	msgs, refs := d.contextEntries()
	if len(msgs) > 0 && msgs[0].Role == "system" && refs[0] >= 0 {
		msgs, refs = msgs[1:], refs[1:]
	}
	h.refs = make([]int, len(initial))
	for i := range h.refs {
		h.refs[i] = -1
	}
	h.refs = append(h.refs, refs...)
	return h, append(slices.Clone(initial), msgs...)
}

func (h *History) Observe(msgs []ai.Message) error {
	if len(msgs) < len(h.refs) {
		return fmt.Errorf("session history shortened without a compaction: %d < %d", len(msgs), len(h.refs))
	}
	for i, msg := range msgs {
		if i >= len(h.refs) {
			h.refs = append(h.refs, h.next)
			h.raw = append(h.raw, h.next)
			h.next++
		}
		if seq := h.refs[i]; seq >= 0 {
			h.pending[seq] = msg
		}
	}
	return nil
}

func (h *History) Compact(summary string, cutoff int, model string, usage ai.Usage) error {
	if cutoff <= 1 || cutoff > len(h.refs) {
		return fmt.Errorf("invalid compaction cutoff %d for %d messages", cutoff, len(h.refs))
	}
	rawCutoff := len(h.raw)
	for _, seq := range h.refs[cutoff:] {
		if seq >= 0 {
			rawCutoff = slices.Index(h.raw, seq)
			break
		}
	}
	h.compactions = append(h.compactions, Compaction{Cutoff: rawCutoff, Summary: summary, Model: model, Usage: usage, DropPrior: true})
	h.refs = append([]int{h.refs[0], -1}, h.refs[cutoff:]...)
	return nil
}

func (h *History) NewContext(cutoff int) error {
	if cutoff <= 1 || cutoff > len(h.refs) {
		return fmt.Errorf("invalid new-context cutoff %d for %d messages", cutoff, len(h.refs))
	}
	rawCutoff := len(h.raw)
	for _, seq := range h.refs[cutoff:] {
		if seq >= 0 {
			rawCutoff = slices.Index(h.raw, seq)
			break
		}
	}
	h.compactions = append(h.compactions, Compaction{Cutoff: rawCutoff, Fresh: true})
	h.refs = []int{h.refs[0]}
	return nil
}

func (s *Store) SaveHistory(id string, h *History, msgs []ai.Message, model, provider string) error {
	return s.saveHistory(id, h, msgs, model, provider, nil, "")
}

func (s *Store) SaveHistoryWithUsage(id string, h *History, msgs []ai.Message, model, provider string, usage ai.UsageSummary) error {
	return s.saveHistory(id, h, msgs, model, provider, &usage, "")
}

func (s *Store) SaveHistoryWithUsageAtRevision(id string, h *History, msgs []ai.Message, model, provider string, usage ai.UsageSummary, expectedRevision string) error {
	return s.saveHistory(id, h, msgs, model, provider, &usage, expectedRevision)
}

func (s *Store) saveHistory(id string, h *History, msgs []ai.Message, model, provider string, usage *ai.UsageSummary, expectedRevision string) error {
	if err := h.Observe(msgs); err != nil {
		return err
	}
	var written *sessionData
	rebased := false
	err := s.update(id, func(d *sessionData) error {
		if expectedRevision != "" && expectedRevision != d.revision() {
			return ErrRevision
		}
		if err := s.guardExternalRunLocked(id); err != nil {
			return err
		}
		pending := h.pending
		if h.staleAgainst(d) {
			// 压缩记录的截断位置按磁盘上的原始消息计数，记录变了就对不上，不能带过去。
			if len(h.compactions) > 0 {
				return h.staleError(d)
			}
			pending = staleSaveWrites(d.Messages, h.pending, h.synced, s.runLeases[id] != nil)
			if pending == nil {
				return h.staleError(d)
			}
			rebased = true
		}
		if usage != nil {
			d.Meta.setUsage(*usage)
		}
		for seq, msg := range pending {
			d.Messages[seq] = msg
		}
		n := 0
		for seq := range d.Compactions {
			n = max(n, seq)
		}
		for _, c := range h.compactions {
			n++
			c.Seq = n
			d.Compactions[n] = c
		}
		raw := d.rawMessages()
		if err := saveMessages(d, len(raw), raw, model, provider); err != nil {
			return err
		}
		written = d
		return nil
	})
	if err == nil {
		clear(h.pending)
		h.compactions = nil
		h.synced = h.next
		// 接着过期记录写入后，内存里的旧消息仍可能与磁盘不同：保留过期的计数，
		// 之后的保存继续只走过期路径，下一次运行开始时再从磁盘重新加载。
		if !rebased {
			h.syncedWith(written)
		}
	}
	return err
}

// staleSaveWrites 决定持有的 History 已经过期时这次保存写什么。
// disk 是磁盘上现有的消息，pending 是内存里的全部消息（都按序号索引），
// synced 是上次同步时的下一个序号（小于它的磁盘上已有），ownsRun 表示本进程
// 持有这个会话的运行租约。返回要写入的消息；返回 nil 表示拒绝保存，
// 调用方收到 ErrHistoryStale。
func staleSaveWrites(disk, pending map[int]ai.Message, synced int, ownsRun bool) map[int]ai.Message {
	// 没有运行租约就不在回合里：没有刚生成的回复要保，照旧拒绝，不碰别处写入的消息。
	if !ownsRun {
		return nil
	}
	// 只接在原来的末尾后面：末尾那条被删了，或者别处也追加了消息，
	// 新消息就接不上（序号相撞，或工具结果找不到对应的调用），拒绝。
	if _, ok := disk[synced-1]; synced > 0 && !ok {
		return nil
	}
	writes := map[int]ai.Message{}
	for seq, msg := range pending {
		if seq < synced {
			continue // 磁盘上已有；内存里这份可能是旧的，写回去会盖掉别处的修改
		}
		if _, taken := disk[seq]; taken {
			return nil
		}
		writes[seq] = msg
	}
	for seq := range disk {
		if seq >= synced {
			return nil
		}
	}
	return writes
}

func (d *sessionData) contextEntries() ([]ai.Message, []int) {
	refs := sortedKeys(d.Messages)
	msgs := d.rawMessages()
	keys := sortedKeys(d.Compactions)
	if len(keys) > 0 {
		c := d.Compactions[keys[len(keys)-1]]
		indexes := compactionIndexes(c, msgs)
		if indexes != nil {
			view := make([]ai.Message, 0, len(indexes))
			mapped := make([]int, 0, len(indexes))
			for _, i := range indexes {
				if i < 0 {
					view = append(view, ai.Message{Role: "system", Content: "Summary of the conversation so far:\n\n" + c.Summary})
					mapped = append(mapped, -1)
				} else {
					view = append(view, msgs[i])
					mapped = append(mapped, refs[i])
				}
			}
			msgs, refs = view, mapped
		}
	}
	return answerDanglingToolCalls(msgs, refs)
}

func compactionIndexes(c Compaction, msgs []ai.Message) []int {
	if c.Cutoff < 0 || c.Cutoff > len(msgs) || (!c.DropPrior && c.Cutoff <= 1) {
		return nil
	}
	var out []int
	if c.Fresh {
		if len(msgs) > 0 && msgs[0].Role == "system" {
			out = append(out, 0)
		}
		for i := c.Cutoff; i < len(msgs); i++ {
			out = append(out, i)
		}
		return out
	}
	if len(msgs) > 0 && (!c.DropPrior || msgs[0].Role == "system") {
		out = append(out, 0)
	}
	out = append(out, -1)
	fold := c.Cutoff
	if !c.DropPrior {
		for fold < len(msgs) && msgs[fold].Role == "system" {
			fold++
		}
		prior := -1
		for i := 1; i < fold; i++ {
			if msgs[i].Role == "system" {
				prior = i
			}
		}
		if prior >= 0 {
			out = append(out, prior)
		}
	}
	for i := fold; i < len(msgs); i++ {
		out = append(out, i)
	}
	return out
}
