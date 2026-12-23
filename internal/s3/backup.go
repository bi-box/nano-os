package s3

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CreateArchive packs the nano state (state.json, env.sh, scripts/) into a
// gzip-compressed tar at outPath. Bulky or transient directories (logs, tmp,
// downloads) are excluded so the backup stays small on a 1 GiB disk.
// outPath must live on real disk (data/tmp), never on tmpfs /tmp.
func CreateArchive(dataDir, outPath string) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	gz := gzip.NewWriter(f)
	gz.Header.ModTime = time.Now().UTC()
	tw := tar.NewWriter(gz)

	// Collect regular files only (no symlinks, no traversal).
	type entry struct {
		disk string
		rel  string
	}
	var files []entry
	addFile := func(disk, rel string) {
		files = append(files, entry{disk, rel})
	}
	for _, name := range []string{"state.json", "env.sh"} {
		p := filepath.Join(dataDir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			addFile(p, name)
		}
	}
	_ = filepath.Walk(filepath.Join(dataDir, "scripts"), func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil {
			return nil
		}
		if info.Mode().IsRegular() {
			rel, rerr := filepath.Rel(dataDir, p)
			if rerr == nil && !strings.HasPrefix(rel, "..") {
				addFile(p, filepath.ToSlash(rel))
			}
		}
		return nil
	})

	for _, e := range files {
		st, err := os.Stat(e.disk)
		if err != nil {
			continue
		}
		hdr, err := tar.FileInfoHeader(st, "")
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, err
		}
		hdr.Name = e.rel
		if err := tw.WriteHeader(hdr); err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, err
		}
		in, err := os.Open(e.disk)
		if err != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, err
		}
		_, cerr := io.Copy(tw, in)
		_ = in.Close()
		if cerr != nil {
			_ = tw.Close()
			_ = gz.Close()
			_ = f.Close()
			return 0, cerr
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		_ = f.Close()
		return 0, err
	}
	if err := gz.Close(); err != nil {
		_ = f.Close()
		return 0, err
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	st, err := os.Stat(outPath)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// UploadBackup streams a local archive to S3 with a complete SHA-256 payload
// signature and known Content-Length (auto-detected by net/http for *os.File).
// First pass computes the hash in bounded chunks; second pass streams the PUT.
// Peak memory is O(64 KiB) regardless of archive size; no extra temp copy.
func UploadBackup(client *http.Client, endpoint string, cred Credentials, bucket, key, archivePath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	payloadHash := fmt.Sprintf("%x", hash.Sum(nil))
	return PutObject(client, endpoint, cred, bucket, key, "application/gzip", payloadHash, f)
}
