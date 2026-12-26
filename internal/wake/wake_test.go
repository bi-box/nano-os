package wake

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nano/internal/store"
)

func TestComputeNextWakeAndStatusHTML(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Update(func(d *store.Data) error {
		d.Tasks["t1"] = &store.Task{
			ID: "t1", Name: "every-min", Kind: "shell",
			Command: "echo wake_ok", Cron: "* * * * *", Enabled: true,
		}
		return nil
	})

	now := time.Now()
	nxt := ComputeNextWake(dir, now)
	if nxt <= now.Unix() || nxt > now.Unix()+120 {
		t.Fatalf("unexpected next_wake=%d (now=%d)", nxt, now.Unix())
	}
	if err := WriteNextWake(dir, nxt); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "next_wake"))
	if err != nil || strings.TrimSpace(string(b)) == "0" {
		t.Fatalf("next_wake file invalid: %q err=%v", string(b), err)
	}

	if err := RenderStatusHTML(dir); err != nil {
		t.Fatal(err)
	}
	hb, err := os.ReadFile(filepath.Join(dir, "status.html"))
	if err != nil || !strings.Contains(string(hb), "NanoEngine") {
		t.Fatalf("status.html missing expected content: %v", err)
	}

	// RunDue should execute cleanly and refresh next_wake without panicking.
	if err := RunDue(context.Background(), dir, nil); err != nil {
		t.Fatalf("RunDue failed: %v", err)
	}
}
