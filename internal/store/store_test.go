package store

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStorePersistenceAndRecovery(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	err = s.Update(func(d *Data) error {
		d.Tasks["t1"] = &Task{ID: "t1", Name: "demo", Command: "echo hi", Enabled: true}
		d.Envs["e1"] = &EnvVar{ID: "e1", Name: "FOO", Value: "it's ok", Enabled: true}
		d.Runs["r1"] = &Run{ID: "r1", TaskID: "t1", Status: "running", StartedAt: 123}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate orphan log and tmp leftovers.
	os.WriteFile(filepath.Join(s.LogDir(), "orphan.log"), []byte("x"), 0o600)
	os.WriteFile(filepath.Join(s.TmpDir(), "leftover.bin"), []byte("x"), 0o600)

	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var r Run
	s2.View(func(d *Data) { r = *d.Runs["r1"] })
	if r.Status != "interrupted" {
		t.Fatalf("expected interrupted recovery, got %s", r.Status)
	}
	if _, err := os.Stat(filepath.Join(s2.LogDir(), "orphan.log")); !os.IsNotExist(err) {
		t.Fatal("orphan log not cleaned")
	}
	if _, err := os.Stat(filepath.Join(s2.TmpDir(), "leftover.bin")); !os.IsNotExist(err) {
		t.Fatal("tmp leftover not cleaned")
	}
	b, err := os.ReadFile(s2.EnvScriptPath())
	if err != nil {
		t.Fatal(err)
	}
	// Verify value quoting round-trips safely via shell when available (unit check string here)
	if string(b) == "" || !containsAll(string(b), "export FOO='it'\\''s ok'") {
		t.Fatalf("unexpected env.sh: %s", b)
	}
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		found := false
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestSafeScriptPathBlocksTraversal(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../x", "../../etc/passwd", "/etc/passwd", "a/../../b"} {
		if _, err := s.SafeScriptPath(bad); err == nil {
			t.Fatalf("expected rejection for %q", bad)
		}
	}
	if _, err := s.SafeScriptPath("dir/demo.sh"); err != nil {
		t.Fatalf("valid path rejected: %v", err)
	}
}

func TestPruneAndRestore(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	s.Update(func(d *Data) error {
		d.Settings.KeepRunsPerTask = 2
		for i := 0; i < 6; i++ {
			id := string(rune('a' + i))
			d.Runs[id] = &Run{ID: id, TaskID: "t", Status: "success", StartedAt: int64(i)}
		}
		return nil
	})
	count := 0
	s.View(func(d *Data) { count = len(d.Runs) })
	if count != 2 {
		t.Fatalf("expected 2 runs after prune, got %d", count)
	}
	snap, err := s.SnapshotJSON()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RestoreJSON(snap); err != nil {
		t.Fatal(err)
	}
}
