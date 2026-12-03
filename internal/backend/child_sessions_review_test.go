package backend

import (
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Stack-Cairn/K-brain/internal/protocol"
)

func createListedChild(t *testing.T, base, parentID, title string) protocol.Session {
	t.Helper()
	var created protocol.Session
	code := doJSON(t, http.MethodPost, base+"/v1/sessions", protocol.CreateSessionRequest{
		ParentSessionID: parentID,
		Title:           title,
		Model:           protocol.ModelRef{Provider: "fixture", Model: "fixture-model"},
		Messages:        []protocol.Message{{Role: protocol.RoleUser, Content: []protocol.ContentBlock{{Type: protocol.ContentText, Text: title}}}},
	}, &created)
	if code != http.StatusCreated {
		t.Fatalf("create child %q status = %d", title, code)
	}
	return created
}

// Deleting an ancestor changes the depth of its descendants. GET /v1/sessions
// recomputes it, but the changes feed only reports the deleted session, so a
// client syncing from a snapshot keeps the old depth forever.
func TestReviewChangesFeedReportsDepthAfterAncestorDeleted(t *testing.T) {
	_, _, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	root := createListedSession(t, base, t.TempDir(), "root")
	child := createListedChild(t, base, root.ID, "child")
	grandchild := createListedChild(t, base, child.ID, "grandchild")
	if grandchild.Depth != 2 {
		t.Fatalf("grandchild depth = %d", grandchild.Depth)
	}
	var info protocol.SessionSnapshotInfo
	if code := doJSON(t, http.MethodPost, base+"/v1/sessions/snapshots", nil, &info); code != http.StatusOK {
		t.Fatal(code)
	}
	if code := doJSON(t, http.MethodDelete, base+"/v1/sessions/"+root.ID, nil, nil); code/100 != 2 {
		t.Fatalf("delete root = %d", code)
	}

	var page protocol.SessionPage
	if code := doJSON(t, http.MethodGet, base+"/v1/sessions", nil, &page); code != http.StatusOK {
		t.Fatal(code)
	}
	listed := map[string]int{}
	for _, s := range page.Sessions {
		listed[s.ID] = s.Depth
	}
	if listed[grandchild.ID] != 1 || listed[child.ID] != 0 {
		t.Fatalf("listed depths = %v", listed)
	}

	changes := changesSince(t, base, info.Epoch, info.Revision, "")
	synced := map[string]int{child.ID: 1, grandchild.ID: 2} // from the snapshot
	for _, c := range changes.Changes {
		if c.Kind == "upsert" && c.Session != nil {
			synced[c.ID] = c.Session.Depth
		}
	}
	if synced[child.ID] != listed[child.ID] || synced[grandchild.ID] != listed[grandchild.ID] {
		t.Fatalf("after deleting the root, changes feed leaves depth child=%d grandchild=%d; GET /v1/sessions says child=%d grandchild=%d (changes: %+v)",
			synced[child.ID], synced[grandchild.ID], listed[child.ID], listed[grandchild.ID], changes.Changes)
	}
}

// Many clients open children under the same parent while another deletes it.
// Run with -race; every 201 must carry the parent and depth 1.
func TestReviewConcurrentChildCreateAndParentDelete(t *testing.T) {
	_, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	for round := 0; round < 5; round++ {
		parent := createTestSession(t, base)
		var wg sync.WaitGroup
		results := make(chan protocol.Session, 16)
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				status, out, _ := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: parent.ID})
				if status == http.StatusCreated {
					results <- out
				} else if status != http.StatusNotFound {
					t.Errorf("status = %d", status)
				}
			}()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			time.Sleep(time.Millisecond)
			_ = store.Delete(parent.ID)
		}()
		wg.Wait()
		close(results)
		for out := range results {
			if out.ParentSessionID != parent.ID || out.Origin != "user" {
				t.Fatalf("child = parent %q origin %q", out.ParentSessionID, out.Origin)
			}
			if meta, err := store.Meta(out.ID); err != nil || meta.ParentSessionID != parent.ID {
				t.Fatalf("stored child = %+v %v", meta, err)
			}
		}
	}
}

// Hostile parent ids never create a session or reach the filesystem outside
// the store; they are 404, not 500.
func TestReviewHostileParentIDs(t *testing.T) {
	_, _, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	for _, id := range []string{"../../etc", `..\..\x`, "a/b", "%2e%2e", strings.Repeat("a", 10000), "x\x00y", "conversation:abc"} {
		status, _, raw := createChildSession(t, base, protocol.CreateSessionRequest{ParentSessionID: id})
		if status != http.StatusNotFound {
			t.Errorf("parent %.20q (len %d) = %d: %.160s", id, len(id), status, raw)
		}
	}
	// For comparison: the existing GET route with the same long id.
	resp, err := http.Get(base + "/v1/sessions/" + strings.Repeat("a", 10000))
	if err == nil {
		t.Logf("GET /v1/sessions/<10000 a> = %d", resp.StatusCode)
		resp.Body.Close()
	}
}

// Times the family lookups a run makes and the list view with depth in a
// store of several hundred sessions.
func TestReviewFamilyLookupCostWithManySessions(t *testing.T) {
	if testing.Short() {
		t.Skip("timing")
	}
	backend, store, base := childSessionFixture(t, &scriptedClient{response: "ok"})
	root := createListedSession(t, base, t.TempDir(), "root")
	child := createListedChild(t, base, root.ID, "child")
	cwd := t.TempDir()
	for i := 0; i < 500; i++ {
		if _, err := store.Create(cwd, "fixture-model", "fixture"); err != nil {
			t.Fatal(err)
		}
	}
	rt := &runtimeSession{id: child.ID}
	_ = backend.familyNote(rt) // warm the summary cache
	const n = 50
	start := time.Now()
	for i := 0; i < n; i++ {
		_ = backend.hasConversationFamily(root.ID)
		_ = backend.hasConversationFamily(root.ID)
		_ = backend.familyNote(&runtimeSession{id: root.ID})
	}
	perRun := time.Since(start) / n
	start = time.Now()
	for i := 0; i < 10; i++ {
		var page protocol.SessionPage
		if code := doJSON(t, http.MethodGet, base+"/v1/sessions?limit=200", nil, &page); code != http.StatusOK {
			t.Fatal(code)
		}
	}
	perList := time.Since(start) / 10
	t.Logf("502 sessions: family lookups per run %v, GET /v1/sessions %v", perRun, perList)
	_ = rt
}
