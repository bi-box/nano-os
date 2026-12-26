package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestPruneGroupsWebTerminalRuns(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	_ = st.Update(func(d *Data) error {
		d.Settings.KeepRunsPerTask = 10
		for i := 0; i < 40; i++ {
			id := fmt.Sprintf("r_term_%d", i)
			d.Runs[id] = &Run{ID: id, TaskID: fmt.Sprintf("terminal:%d", i), Status: "success", StartedAt: now + int64(i)}
		}
		return nil
	})
	n := 0
	st.View(func(d *Data) {
		for _, r := range d.Runs {
			if strings.HasPrefix(r.TaskID, "terminal:") {
				n++
			}
		}
	})
	if n > 10 {
		t.Fatalf("terminal runs not pruned as a group: got %d, want <= 10", n)
	}
}

func TestOpenPrunesRecoveredTerminalRuns(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	// Simulate a crash: 50 running terminal runs on disk bypassing normal finish flow.
	_ = st.Update(func(d *Data) error {
		d.Settings.KeepRunsPerTask = 10
		for i := 0; i < 50; i++ {
			id := fmt.Sprintf("r_crash_%d", i)
			d.Runs[id] = &Run{ID: id, TaskID: fmt.Sprintf("terminal:%d", i), Status: "success", StartedAt: now + int64(i)}
		}
		return nil
	})
	// Write raw JSON with running statuses directly to simulate crash leftovers.
	var d Data
	d = st.data
	for id, r := range d.Runs {
		r.Status = "running"
		d.Runs[id] = r
	}
	if err := st.saveLocked(); err != nil {
		t.Fatal(err)
	}
	st2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	st2.View(func(dd *Data) {
		for _, r := range dd.Runs {
			if strings.HasPrefix(r.TaskID, "terminal:") {
				n++
			}
		}
	})
	if n > 10 {
		t.Fatalf("recovered terminal runs not pruned on Open: got %d, want <= 10", n)
	}
}
