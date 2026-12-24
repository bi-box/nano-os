package drop

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDropCreateListDeleteAndRestart(t *testing.T) {
	data := t.TempDir()
	s, err := Open(data, 32, 64)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("hello-drop-"), 5000)
	it, err := s.Create("../../evil \"name\"\r\n.sh", "text/plain", bytes.NewReader(payload), 600, false)
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(it.Name, "/\r\n\"") {
		t.Fatalf("unsafe name kept: %q", it.Name)
	}
	cd := ContentDisposition(it.Name)
	if strings.ContainsAny(cd, "\r\n") {
		t.Fatalf("header injection in Content-Disposition: %q", cd)
	}

	// Simulate leftover crash artifacts and orphan .bin.
	_ = os.WriteFile(filepath.Join(s.dir, "deadbeef.part"), []byte("junk"), 0o600)
	_ = os.WriteFile(filepath.Join(s.dir, strings.Repeat("a", 32)+".bin"), []byte("orphan"), 0o600)

	s2, err := Open(data, 32, 64)
	if err != nil {
		t.Fatal(err)
	}
	list := s2.List()
	if len(list) != 1 || list[0].ID != it.ID || list[0].Size != int64(len(payload)) {
		t.Fatalf("unexpected list after restart: %+v", list)
	}
	entries, _ := os.ReadDir(s.dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".part") || strings.TrimSuffix(e.Name(), ".bin") == strings.Repeat("a", 32) {
			t.Fatalf("crash leftover not cleaned: %s", e.Name())
		}
	}

	// Claim non-once multiple times.
	for i := 0; i < 3; i++ {
		claimed, err := s2.ClaimDownload(it.ID)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(s2.FilePath(claimed.ID))
		if !bytes.Equal(b, payload) {
			t.Fatal("file content mismatch")
		}
	}
	if err := s2.Delete(it.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(s2.FilePath(it.ID)); !os.IsNotExist(err) {
		t.Fatal("file not removed on Delete")
	}
}

func TestDropOneTimeConcurrentClaimOnlyOneWins(t *testing.T) {
	s, err := Open(t.TempDir(), 32, 64)
	if err != nil {
		t.Fatal(err)
	}
	it, err := s.Create("secret.bin", "", strings.NewReader("TOP-SECRET-CONTENT"), 600, true)
	if err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.ClaimDownload(it.ID); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("one-time link allowed %d concurrent winners, want 1", wins.Load())
	}
	s.FinishOneTime(it.ID)
	if _, err := os.Stat(s.FilePath(it.ID)); !os.IsNotExist(err) {
		t.Fatal("one-time file not deleted after FinishOneTime")
	}
	if len(s.List()) != 0 {
		t.Fatal("one-time item still in list")
	}
}

func TestDropSizeLimitAndExpiry(t *testing.T) {
	s, err := Open(t.TempDir(), 32, 1) // 1 MiB cap
	if err != nil {
		t.Fatal(err)
	}
	// 2 MiB upload must be rejected and leave no .part file.
	_, err = s.Create("big.bin", "", bytes.NewReader(make([]byte, 2<<20)), 600, false)
	if err == nil || !strings.Contains(err.Error(), "上限") {
		t.Fatalf("expected size limit error, got %v", err)
	}
	entries, _ := os.ReadDir(s.dir)
	if len(entries) != 0 {
		t.Fatalf("oversized upload left files behind: %d entries", len(entries))
	}

	// Expiry purge.
	it, err := s.Create("ttl.txt", "", strings.NewReader("expire me"), 60, false)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.items[it.ID].ExpiresAt = time.Now().Add(-time.Second).Unix()
	s.mu.Unlock()
	if n := s.PurgeExpired(); n != 1 {
		t.Fatalf("expected 1 purged item, got %d", n)
	}
	if _, err := s.ClaimDownload(it.ID); err == nil {
		t.Fatal("expired item still claimable")
	}
	if s.FilePath("../etc/passwd") != "" || !ValidID(it.ID) {
		t.Fatal("ID validation broken")
	}
}

func TestDropCleanerExitsOnContextCancel(t *testing.T) {
	s, err := Open(t.TempDir(), 32, 16)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { s.RunCleaner(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunCleaner ignored ctx cancellation")
	}
}
