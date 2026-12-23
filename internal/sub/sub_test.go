package sub

import (
	"archive/zip"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func makeZip(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, content := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(content))
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestSubZipSyncStripsRootAndFilters(t *testing.T) {
	zb := makeZip(t, map[string]string{
		"repo-main/scripts/a.sh": "echo A",
		"repo-main/scripts/b.py": "print('B')",
		"repo-main/.git/config":  "should be skipped",
		"repo-main/README.md":    "ignored by include",
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(zb)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "pull")
	res, err := Sync(context.Background(), Options{URL: srv.URL + "/repo.zip", DestDir: dest, MinFreeDiskMB: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 2 {
		t.Fatalf("expected 2 files after top-dir strip and include filter, got %d (res=%+v)", res.Files, res)
	}
	b, err := os.ReadFile(filepath.Join(dest, "scripts", "a.sh"))
	if err != nil || string(b) != "echo A" {
		t.Fatalf("expected stripped path scripts/a.sh: %v", err)
	}
	// Verify existing files replaced on next sync (stale files removed with old dir).
	zb2 := makeZip(t, map[string]string{"top/new.sh": "echo new"})
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(zb2) }))
	defer srv2.Close()
	if _, err := Sync(context.Background(), Options{URL: srv2.URL, DestDir: dest, MinFreeDiskMB: 1}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "scripts", "a.sh")); !os.IsNotExist(err) {
		t.Fatal("stale files from previous sync were not removed by atomic swap")
	}
	if b, err := os.ReadFile(filepath.Join(dest, "new.sh")); err != nil || string(b) != "echo new" {
		t.Fatalf("new sync file missing: %v", err)
	}
}

func TestZipSlipRejectedAndOldDataPreserved(t *testing.T) {
	dest := filepath.Join(t.TempDir(), "safe")
	os.MkdirAll(dest, 0o755)
	os.WriteFile(filepath.Join(dest, "keep.sh"), []byte("keep me"), 0o755)

	zb := makeZip(t, map[string]string{"../evil.sh": "malicious", "ok.sh": "echo ok"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(zb) }))
	defer srv.Close()

	_, err := Sync(context.Background(), Options{URL: srv.URL, DestDir: dest, MinFreeDiskMB: 1}, nil)
	if err == nil || !strings.Contains(err.Error(), "path traversal") {
		t.Fatalf("expected zip slip rejection, got %v", err)
	}
	// Old directory untouched because validation happened before swap
	if b, err := os.ReadFile(filepath.Join(dest, "keep.sh")); err != nil || string(b) != "keep me" {
		t.Fatalf("existing good files lost on failed sync: %v %s", err, b)
	}
}

func TestRawScriptURL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("echo raw_script"))
	}))
	defer srv.Close()
	dest := filepath.Join(t.TempDir(), "raw")
	res, err := Sync(context.Background(), Options{URL: srv.URL + "/checkin.sh", DestDir: dest, MinFreeDiskMB: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 1 {
		t.Fatalf("expected 1 raw file")
	}
	if b, _ := os.ReadFile(filepath.Join(dest, "checkin.sh")); string(b) != "echo raw_script" {
		t.Fatalf("raw content mismatch: %s", b)
	}
}
