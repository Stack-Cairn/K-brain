package imagelink

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAdvReadRejectsNonLoopbackOrigins(t *testing.T) {
	for _, u := range []string{
		`http://127.0.0.1:80\@evil.example`,
		"http://evil.example@127.0.0.1:80",
		"http://localhost:80",
		"https://127.0.0.1:80",
		"http://127.0.0.1",
		"http://127.0.0.1:80/x",
		"http://127.1:80",
		"http://0x7f.0.0.1:80",
		"http://[fe80::1%25lo]:80",
		"http://10.0.0.1:80",
		"//127.0.0.1:80",
		"http:127.0.0.1:80",
		"http://127.0.0.1:80?x=1",
	} {
		root := t.TempDir()
		raw := `{"url":"` + jsonEscape(u) + `","imageToken":"t","maxJobCount":1,"pid":1}`
		if err := os.WriteFile(Path(root), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if d, err := Read(root); err == nil {
			t.Errorf("%q accepted as %q", u, d.URL)
		}
	}
	for _, u := range []string{"http://127.0.0.1:1", "HTTP://127.0.0.1:1", "http://[::1]:1", "http://127.0.0.2:1"} {
		root := t.TempDir()
		if err := os.WriteFile(Path(root), []byte(`{"url":"`+u+`","imageToken":"t","maxJobCount":1,"pid":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Read(root); err != nil {
			t.Errorf("%q rejected: %v", u, err)
		}
	}
}

// holdBriefly opens the discovery file the way a reader or a virus scanner
// does: for a moment, without allowing rename or delete on Windows. A handle
// that is never released cannot be replaced on Windows at all, so the contract
// is that publishing and cleanup outlast a short hold.
func holdBriefly(t *testing.T, root string) {
	t.Helper()
	f, err := os.Open(Path(root))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = f.Close()
	}()
}

func TestAdvWriteWhileReaderHoldsFile(t *testing.T) {
	root := t.TempDir()
	if err := Write(root, Discovery{URL: "http://127.0.0.1:1", ImageToken: "a", MaxJobCount: 1, PID: 1}); err != nil {
		t.Fatal(err)
	}
	holdBriefly(t, root)
	if err := Write(root, Discovery{URL: "http://127.0.0.1:2", ImageToken: "b", MaxJobCount: 1, PID: 2}); err != nil {
		t.Fatalf("write while open: %v", err)
	}
	if d, err := Read(root); err != nil || d.PID != 2 {
		t.Fatalf("published = %+v %v", d, err)
	}
	left, _ := filepath.Glob(filepath.Join(root, ".image-backend-*"))
	if len(left) != 0 {
		t.Fatalf("temp left: %v", left)
	}
}

func TestAdvRemoveWhileReaderHoldsFile(t *testing.T) {
	root := t.TempDir()
	if err := Write(root, Discovery{URL: "http://127.0.0.1:1", ImageToken: "a", MaxJobCount: 1, PID: 1}); err != nil {
		t.Fatal(err)
	}
	holdBriefly(t, root)
	Remove(root, 1)
	if _, err := os.Stat(Path(root)); err == nil {
		t.Fatal("discovery file survived Remove while a reader held it briefly")
	}
}

func jsonEscape(s string) string {
	out := ""
	for _, r := range s {
		if r == '\\' || r == '"' {
			out += `\`
		}
		out += string(r)
	}
	return out
}
