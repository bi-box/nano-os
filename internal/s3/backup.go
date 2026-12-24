package s3

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"errors"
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
	return writeArchiveFile(outPath, func(w io.Writer) error {
		return writeTarGz(dataDir, w)
	})
}

// CreateEncryptedArchive writes tar.gz piped straight through AES-256-GCM
// EncryptStream to outPath via an in-memory pipe. Plaintext tar/tar.gz NEVER
// touches disk, so cookies/tokens in state.json never hit a bucket in clear.
// Peak extra memory is bounded (256 KiB frame + small gzip window), independent
// of archive size. Partial output is removed on any error.
func CreateEncryptedArchive(dataDir, outPath, pass string) (int64, error) {
	if pass == "" {
		return 0, errors.New("s3: empty encryption passphrase")
	}
	return writeArchiveFile(outPath, func(w io.Writer) error {
		pr, pw := io.Pipe()
		go func() {
			pw.CloseWithError(writeTarGz(dataDir, pw))
		}()
		return EncryptStream(w, pr, pass)
	})
}

func writeArchiveFile(outPath string, fn func(w io.Writer) error) (int64, error) {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, err
	}
	err = fn(f)
	cerr := f.Close()
	if err != nil || cerr != nil {
		_ = os.Remove(outPath) // never leave a partial/corrupt archive behind
		if err != nil {
			return 0, err
		}
		return 0, cerr
	}
	st, err := os.Stat(outPath)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func writeTarGz(dataDir string, w io.Writer) error {
	gz := gzip.NewWriter(w)
	// Deterministic gzip/tar metadata: reproducible archives for identical state.
	gz.Header.ModTime = time.Unix(0, 0).UTC()
	gz.Header.OS = 255
	tw := tar.NewWriter(gz)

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

	closeAll := func() {
		_ = tw.Close()
		_ = gz.Close()
	}
	epoch := time.Unix(0, 0).UTC()
	for _, e := range files {
		st, err := os.Stat(e.disk)
		if err != nil {
			continue
		}
		hdr, err := tar.FileInfoHeader(st, "")
		if err != nil {
			closeAll()
			return err
		}
		hdr.Name = e.rel
		hdr.ModTime = epoch
		hdr.Uid, hdr.Gid = 0, 0
		hdr.Uname, hdr.Gname = "", ""
		if err := tw.WriteHeader(hdr); err != nil {
			closeAll()
			return err
		}
		in, err := os.Open(e.disk)
		if err != nil {
			closeAll()
			return err
		}
		_, cerr := io.Copy(tw, in)
		_ = in.Close()
		if cerr != nil {
			closeAll()
			return cerr
		}
	}
	if err := tw.Close(); err != nil {
		_ = gz.Close()
		return err
	}
	return gz.Close()
}

// UploadBackup streams a local archive to S3 with a complete SHA-256 payload
// signature and known Content-Length (explicitly set from *os.File).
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
	ct := "application/gzip"
	if strings.HasSuffix(archivePath, ".enc") {
		ct = "application/octet-stream"
	}
	return PutObject(client, endpoint, cred, bucket, key, ct, payloadHash, f)
}

// ExtractEncryptedArchive decrypts a NCBK1-encrypted tar.gz archive and restores
// its regular files into outDir atomically: all files are written to temporary
// staging files first and renamed into place ONLY after full GCM stream + tar
// authentication succeeds. On wrong key / tamper / truncation / bad path, no
// destination file is created or modified.
func ExtractEncryptedArchive(encPath, pass, outDir string) error {
	f, err := os.Open(encPath)
	if err != nil {
		return err
	}
	defer f.Close()

	pr, pw := io.Pipe()
	errCh := make(chan error, 1)
	go func() {
		err := DecryptStream(pw, f, pass)
		_ = pw.CloseWithError(err)
		errCh <- err
	}()

	gz, err := gzip.NewReader(pr)
	if err != nil {
		_ = pr.Close()
		<-errCh
		return fmt.Errorf("decrypt/gzip init failed (wrong passphrase or corrupt archive): %w", err)
	}
	type staged struct{ tmp, final string }
	var stagedFiles []staged
	cleanup := func() {
		_ = gz.Close()
		_ = pr.Close()
		<-errCh // wait for decrypt goroutine so no leaked pipe/goroutine
		for _, s := range stagedFiles {
			_ = os.Remove(s.tmp)
		}
	}

	absOut, err := filepath.Abs(outDir)
	if err != nil {
		cleanup()
		return err
	}
	if err := os.MkdirAll(absOut, 0o700); err != nil {
		cleanup()
		return err
	}

	tr := tar.NewReader(gz)
	for {
		hdr, terr := tr.Next()
		if errors.Is(terr, io.EOF) {
			break
		}
		if terr != nil {
			cleanup()
			return fmt.Errorf("read tar entry: %w", terr)
		}
		clean := filepath.Clean(filepath.FromSlash(hdr.Name))
		if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
			cleanup()
			return fmt.Errorf("unsafe archive path %q rejected", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			continue
		case tar.TypeReg, tar.TypeRegA:
		default:
			continue // skip symlinks/hardlinks/devices: never restore links from backups
		}
		dst := filepath.Join(absOut, clean)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			cleanup()
			return err
		}
		// Stage in the SAME directory as dst so os.Rename is atomic on one filesystem.
		tmp, err := os.CreateTemp(filepath.Dir(dst), ".nano-restore-*.tmp")
		if err != nil {
			cleanup()
			return err
		}
		st := staged{tmp: tmp.Name(), final: dst}
		stagedFiles = append(stagedFiles, st)
		_, cerr := io.Copy(tmp, tr)
		_ = tmp.Close()
		if cerr != nil {
			cleanup()
			return cerr
		}
	}
	_ = gz.Close()
	// Drain remaining decrypted stream bytes and confirm GCM final-frame auth passed.
	_, drainErr := io.Copy(io.Discard, pr)
	_ = pr.Close()
	decErr := <-errCh
	if decErr != nil || drainErr != nil {
		for _, s := range stagedFiles {
			_ = os.Remove(s.tmp)
		}
		if decErr != nil {
			return decErr
		}
		return drainErr
	}
	for _, s := range stagedFiles {
		_ = os.Chmod(s.tmp, 0o600)
		if err := os.Rename(s.tmp, s.final); err != nil {
			return err
		}
	}
	return nil
}
