package s3

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCreateArchiveAndUploadBackup(t *testing.T) {
	data := t.TempDir()
	_ = os.MkdirAll(filepath.Join(data, "scripts"), 0o700)
	_ = os.MkdirAll(filepath.Join(data, "logs"), 0o700)
	_ = os.MkdirAll(filepath.Join(data, "tmp"), 0o700)
	_ = os.WriteFile(filepath.Join(data, "state.json"), []byte(`{"tasks":{}}`), 0o600)
	_ = os.WriteFile(filepath.Join(data, "env.sh"), []byte("export A=1\n"), 0o600)
	_ = os.WriteFile(filepath.Join(data, "scripts", "job.sh"), []byte("echo hi"), 0o700)
	// These must be excluded from the archive.
	_ = os.WriteFile(filepath.Join(data, "logs", "big.log"), []byte("LOG-SHOULD-NOT-APPEAR"), 0o600)
	_ = os.WriteFile(filepath.Join(data, "tmp", "junk"), []byte("TMP-SHOULD-NOT-APPEAR"), 0o600)

	archive := filepath.Join(data, "tmp", "backup.tar.gz")
	size, err := CreateArchive(data, archive)
	if err != nil || size <= 0 {
		t.Fatalf("CreateArchive: size=%d err=%v", size, err)
	}
	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	// Verify archive contents and exclusions.
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	seen := map[string]bool{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		seen[h.Name] = true
	}
	_ = gz.Close()
	for _, want := range []string{"state.json", "env.sh", "scripts/job.sh"} {
		if !seen[want] {
			t.Fatalf("missing %q in archive: %v", want, seen)
		}
	}
	if len(seen) != 3 {
		t.Fatalf("excluded dirs leaked into archive: %v", seen)
	}

	// Verify upload sends exact payload, correct Content-Length and full SHA-256 signature.
	wantHash := fmt.Sprintf("%x", sha256.Sum256(raw))
	cred := Credentials{AccessKey: "AK", SecretKey: "SK", Region: "auto"}
	var gotHash, gotBody, gotPath string
	var gotLen int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHash = r.Header.Get("X-Amz-Content-Sha256")
		gotLen = r.ContentLength
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if err := UploadBackup(srv.Client(), srv.URL, cred, "backups", "nano/2026-12-24.tar.gz", archive); err != nil {
		t.Fatal(err)
	}
	if gotHash != wantHash {
		t.Fatalf("payload hash mismatch: got %s want %s", gotHash, wantHash)
	}
	if gotLen != int64(len(raw)) {
		t.Fatalf("Content-Length=%d want %d", gotLen, len(raw))
	}
	if gotBody != string(raw) || gotPath != "/backups/nano/2026-12-24.tar.gz" {
		t.Fatalf("upload body/path mismatch")
	}
}

