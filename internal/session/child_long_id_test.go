package session

import (
	"strings"
	"testing"
	"time"
)

// History import accepts any validID without a length cap, so a session whose
// ID is longer than maxParentIDLen exists and can be listed; CreateChild must
// still accept it as a parent instead of answering "parent not found".
func TestReview2ImportedLongIDCanBeParent(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	id := "imported-" + strings.Repeat("a", 140)
	if _, err := store.ImportHistory(id, id, "source", "content", "{}", t.TempDir(), "m", "p", "long", time.Now(), time.Now(), false, false, false, "", nil, nil); err != nil {
		t.Fatalf("import %d-byte id: %v", len(id), err)
	}
	if _, err := store.Meta(id); err != nil {
		t.Fatalf("imported session is readable: %v", err)
	}
	if _, err := store.CreateChild(id, OriginUser, "", "m", "p"); err != nil {
		t.Fatalf("CreateChild under an existing %d-byte session: %v", len(id), err)
	}
}
