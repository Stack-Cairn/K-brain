package session

import (
	"errors"
	"testing"

	"github.com/Stack-Cairn/K-brain/internal/ai"
)

// Two or three new-version processes on one directory and an older K-brain
// that drops the stamp (metadata only, or editing a message). For every order,
// a process whose cached history is behind the disk must be refused, and one
// whose view still matches must be allowed.
func TestReview3StampSequences(t *testing.T) {
	type step struct {
		who  string // "A", "B", "C" save a turn; "O" older rename; "E" older message edit; "load:X" (re)load X
		want string // for saves: "ok" or "stale"
	}
	cases := map[string][]step{
		"old before A, B after A":           {{"O", ""}, {"A", "ok"}, {"A", "ok"}, {"B", "stale"}},
		"old between A saves":               {{"A", "ok"}, {"O", ""}, {"A", "ok"}, {"B", "stale"}},
		"old after A":                       {{"A", "ok"}, {"A", "ok"}, {"O", ""}, {"B", "stale"}},
		"old, B saves first, then A":        {{"O", ""}, {"B", "ok"}, {"A", "stale"}},
		"old twice around A":                {{"O", ""}, {"A", "ok"}, {"O", ""}, {"A", "ok"}, {"O", ""}, {"B", "stale"}},
		"B reloads after old, A then saves": {{"O", ""}, {"load:B", ""}, {"A", "ok"}, {"B", "stale"}},
		"old only, both still current":      {{"O", ""}, {"O", ""}, {"B", "ok"}, {"A", "stale"}},
		"old edits a message":               {{"E", ""}, {"A", "stale"}, {"B", "stale"}},
		"old edit, A reloads and saves":     {{"E", ""}, {"load:A", ""}, {"A", "ok"}, {"B", "stale"}},
		"three processes":                   {{"O", ""}, {"A", "ok"}, {"O", ""}, {"C", "stale"}, {"load:C", ""}, {"C", "ok"}, {"B", "stale"}, {"A", "stale"}},
	}
	system := []ai.Message{{Role: "system", Content: "system"}}
	for name, steps := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			stores := map[string]*Store{}
			for _, who := range []string{"A", "B", "C"} {
				s, err := OpenProjectHome(dir)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = s.Close() })
				stores[who] = s
			}
			id, err := stores["A"].Create(t.TempDir(), "model", "provider")
			if err != nil {
				t.Fatal(err)
			}
			if err := stores["A"].Save(id, 0, []ai.Message{{Role: "user", Content: "one"}, {Role: "assistant", Content: "two"}}, "model", "provider"); err != nil {
				t.Fatal(err)
			}
			hs, msgs := map[string]*History{}, map[string][]ai.Message{}
			load := func(who string) {
				h, m, err := stores[who].History(id, system)
				if err != nil {
					t.Fatal(err)
				}
				hs[who], msgs[who] = h, m
			}
			for _, who := range []string{"A", "B", "C"} {
				load(who)
			}
			n := 0
			for i, st := range steps {
				switch {
				case st.who == "O":
					stripGeneration(t, stores["A"], id)
				case st.who == "E":
					stripGeneration(t, stores["A"], id)
					if err := stores["A"].withLock(func() error {
						d, err := stores["A"].read(id)
						if err != nil {
							return err
						}
						m := d.Messages[0]
						m.Content = "edited by older kn"
						d.Messages[0] = m
						d.hasBaseline, d.baseline = true, d.revision() // keep stamp empty, as an older writer would
						return stores["A"].write(d)
					}); err != nil {
						t.Fatal(err)
					}
				case len(st.who) > 5 && st.who[:5] == "load:":
					load(st.who[5:])
				default:
					n++
					who := st.who
					msgs[who] = append(msgs[who], ai.Message{Role: "assistant", Content: who + " turn " + string(rune('0'+n))})
					err := stores[who].SaveHistory(id, hs[who], msgs[who], "model", "provider")
					got := "ok"
					if errors.Is(err, ErrHistoryStale) {
						got = "stale"
					} else if err != nil {
						t.Fatalf("step %d %s: %v", i, who, err)
					}
					if got != st.want {
						t.Fatalf("step %d: %s save = %s, want %s (err %v)", i, who, got, st.want, err)
					}
				}
			}
		})
	}
}
