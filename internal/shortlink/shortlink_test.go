package shortlink

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestShortlinkLifecycleTSVAndCHits(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	l, err := st.Create("gh", "https://github.com/example", "GitHub", 0)
	if err != nil || l.Code != "gh" {
		t.Fatalf("create failed: %+v %v", l, err)
	}
	tsv, err := os.ReadFile(filepath.Join(dir, "shortlinks.tsv"))
	if err != nil || !strings.Contains(string(tsv), "gh\thttps://github.com/example\t0") {
		t.Fatalf("unexpected tsv: %q err=%v", string(tsv), err)
	}

	// Simulate C hub recording 2 hits.
	_ = os.WriteFile(filepath.Join(dir, "shortlinks.hits"), []byte("gh\t1700000100\ngh\t1700000200\n"), 0o600)
	list := st.List()
	if len(list) != 1 || list[0].Hits != 2 || list[0].LastHitAt != 1700000200 {
		t.Fatalf("expected C hits absorbed, got %+v", list)
	}

	// Resolve increments again.
	u, ok, exp := st.Resolve("gh")
	if !ok || exp || u != "https://github.com/example" {
		t.Fatalf("resolve failed: u=%q ok=%v exp=%v", u, ok, exp)
	}
	if list := st.List(); list[0].Hits != 3 {
		t.Fatalf("expected 3 hits, got %d", list[0].Hits)
	}

	// Invalid URL rejected.
	if _, err := st.Create("bad", "javascript:alert(1)", "", 0); err == nil {
		t.Fatal("expected javascript: rejected")
	}
}
