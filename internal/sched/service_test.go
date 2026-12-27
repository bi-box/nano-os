package sched

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"nano/internal/s3"
	"nano/internal/store"
)

func TestS3CredentialsScopedToS3BackupKind(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, nil)

	// No target configured yet: even s3backup tasks get no credentials.
	envNone := svc.buildChildEnv(&store.Run{ID: "r0", TaskID: "t0", Kind: "s3backup"}, store.DefaultSettings())
	for _, kv := range envNone {
		if strings.HasPrefix(kv, "NANO_S3_") {
			t.Fatalf("unexpected S3 env without target: %s", kv)
		}
	}

	tgt := &s3.Target{
		Endpoint: "https://example.r2.cloudflarestorage.com", Bucket: "bk",
		AccessKey: "AKIATEST1234", SecretKey: "supersecretvalue99", Region: "auto",
		EncryptKey: "enc-passphrase-123",
	}
	if err := s3.SaveTarget(st.Dir(), tgt); err != nil {
		t.Fatal(err)
	}

	envS3 := svc.buildChildEnv(&store.Run{ID: "r1", TaskID: "t1", Kind: "s3backup"}, store.DefaultSettings())
	joinedS3 := strings.Join(envS3, "\n")
	if !strings.Contains(joinedS3, "NANO_S3_ACCESS_KEY=AKIATEST1234") || !strings.Contains(joinedS3, "NANO_S3_SECRET_KEY=supersecretvalue99") || !strings.Contains(joinedS3, "NANO_S3_ENCRYPT_KEY=enc-passphrase-123") {
		t.Fatalf("s3backup child missing credentials/encrypt key:\n%s", joinedS3)
	}

	// Shell / download / sub tasks must never receive S3 secrets.
	for _, kind := range []string{"", "shell", "download", "sub"} {
		envOther := svc.buildChildEnv(&store.Run{ID: "rx", TaskID: "t0", Kind: kind}, store.DefaultSettings())
		for _, kv := range envOther {
			if strings.HasPrefix(kv, "NANO_S3_") {
				t.Fatalf("S3 credential leaked to kind=%q: %s", kind, kv)
			}
		}
	}

}

func TestS3BackupTaskTriggerAllowsEmptyCommand(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	svc := New(st, nil)
	if err := s3.SaveTarget(st.Dir(), &s3.Target{
		Endpoint: "https://example.r2.cloudflarestorage.com", Bucket: "bk",
		AccessKey: "AK", SecretKey: "SK-secret-value", Region: "auto",
	}); err != nil {
		t.Fatal(err)
	}
	// A task with empty Command must be accepted for s3backup (Command is optional object key).
	// Use a non-started service to avoid spawning a real process; verify validation passes by
	// observing the resulting error (should be queue/disk related, not "task command is empty").
	_, err = svc.Trigger("nonexistent", "manual")
	if err == nil {
		t.Fatal("expected error for unknown task")
	}
	_ = st.Update(func(d *store.Data) error {
		d.Tasks["tk"] = &store.Task{ID: "tk", Name: "bak", Kind: "s3backup", Command: "", Enabled: true}
		return nil
	})
	// Do not call svc.Start(): enqueueing verifies Trigger accepts empty Command for s3backup
	// without spawning `sched.test backup ...` recursively under `go test`.
	runID, err := svc.Trigger("tk", "manual")
	if err != nil {
		t.Fatalf("s3backup with empty command was rejected: %v", err)
	}
	if runID == "" {
		t.Fatal("expected non-empty runID for queued s3backup task")
	}
}

// TestConcurrentTriggerDuringShutdownRaces exercises HTTP-triggered enqueue while
// Shutdown concurrently calls wg.Wait, which previously panicked with
// "sync: WaitGroup is reused before previous Wait has returned".
func TestConcurrentTriggerDuringShutdownRaces(t *testing.T) {
	for iter := 0; iter < 12; iter++ {
		st, err := store.Open(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		svc := New(st, nil)
		svc.Start()
		go func(i int) {
			time.Sleep(time.Duration(i%5) * time.Millisecond)
			svc.Shutdown()
		}(iter)
		var wg sync.WaitGroup
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				for k := 0; k < 20; k++ {
					_ = st.Update(func(d *store.Data) error {
						id := fmt.Sprintf("t%d_%d_%d", n, iter, k)
						d.Tasks[id] = &store.Task{ID: id, Name: id, Command: "true", Enabled: true, InheritEnv: true}
						return nil
					})
					_, _ = svc.Trigger(fmt.Sprintf("t%d_%d_%d", n, iter, k), "manual")
				}
			}(g)
		}
		wg.Wait()
		svc.Shutdown()
	}
}
