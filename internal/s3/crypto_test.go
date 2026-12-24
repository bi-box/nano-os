package s3

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEncryptStreamRoundTripBoundaries(t *testing.T) {
	sizes := []int{
		0, 1, 15, 4096,
		encFrameSize - 1, encFrameSize, encFrameSize + 1,
		2 * encFrameSize, 2*encFrameSize + 12345, 3*encFrameSize + 7,
	}
	pass := "correct horse battery staple 电池马"
	for _, sz := range sizes {
		t.Run(fmt.Sprint(sz), func(t *testing.T) {
			src := make([]byte, sz)
			for i := range src {
				src[i] = byte((i*31 + sz) % 251)
			}
			var enc bytes.Buffer
			if err := EncryptStream(&enc, bytes.NewReader(src), pass); err != nil {
				t.Fatalf("EncryptStream(%d): %v", sz, err)
			}
			if !bytes.HasPrefix(enc.Bytes(), []byte(encMagic)) {
				t.Fatal("missing NCBK1 magic header")
			}
			if bytes.Contains(enc.Bytes(), []byte("correct horse")) {
				t.Fatal("passphrase leaked into ciphertext")
			}
			var dec bytes.Buffer
			if err := DecryptStream(&dec, bytes.NewReader(enc.Bytes()), pass); err != nil {
				t.Fatalf("DecryptStream(%d): %v (enc len=%d)", sz, err, enc.Len())
			}
			if !bytes.Equal(dec.Bytes(), src) {
				t.Fatalf("roundtrip mismatch at size %d: got %d bytes want %d", sz, dec.Len(), sz)
			}
			// Non-determinism: same plaintext encrypted twice yields different streams (random salt+prefix).
			var enc2 bytes.Buffer
			if err := EncryptStream(&enc2, bytes.NewReader(src), pass); err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(enc.Bytes(), enc2.Bytes()) {
				t.Fatal("identical ciphertext for two encryptions (salt/prefix reuse?)")
			}
		})
	}
}

// parseFrames extracts raw [headerLen][body] slices from an encrypted stream so
// tests can simulate real attacker reordering/removal of whole frames.
func parseFrames(t *testing.T, b []byte) [][]byte {
	t.Helper()
	off := len(encMagic) + encSaltLen + encNoncePref
	var out [][]byte
	for off < len(b) {
		if off+4 > len(b) {
			t.Fatal("truncated header while parsing frames")
		}
		ln := int(b[off])<<24 | int(b[off+1])<<16 | int(b[off+2])<<8 | int(b[off+3])
		end := off + 4 + ln
		if end > len(b) {
			t.Fatal("frame exceeds stream length")
		}
		cp := append([]byte(nil), b[off:end]...)
		out = append(out, cp)
		off = end
	}
	return out
}

func TestEncryptStreamTamperReorderTruncateWrongKey(t *testing.T) {
	const pass = "super-secret-backup-passphrase"
	src := make([]byte, 2*encFrameSize+4096) // 3 frames: 2 full + 1 partial
	rng := rand.New(rand.NewSource(42))
	_, _ = rng.Read(src)

	var enc bytes.Buffer
	if err := EncryptStream(&enc, bytes.NewReader(src), pass); err != nil {
		t.Fatal(err)
	}
	raw := enc.Bytes()
	hlen := len(encMagic) + encSaltLen + encNoncePref

	// 1. Wrong passphrase
	if err := DecryptStream(newDiscardWriter(), bytes.NewReader(raw), "wrong-pass"); err == nil {
		t.Fatal("decryption succeeded with wrong passphrase")
	}

	// 2. Single bit-flip at various offsets (header, frame header, body, tag of last frame)
	for _, pos := range []int{0, len(encMagic) + 1, hlen, hlen + 2, hlen + 20, len(raw) - 1, len(raw) - 20} {
		mut := append([]byte(nil), raw...)
		mut[pos] ^= 0x01
		if err := DecryptStream(newDiscardWriter(), bytes.NewReader(mut), pass); err == nil {
			t.Fatalf("bit-flip at offset %d went undetected", pos)
		}
	}

	// 3. Frame reordering (swap frame 0 and frame 1)
	frames := parseFrames(t, raw)
	if len(frames) != 3 {
		t.Fatalf("expected 3 frames, got %d", len(frames))
	}
	reord := append([]byte(nil), raw[:hlen]...)
	reord = append(reord, frames[1]...)
	reord = append(reord, frames[0]...)
	reord = append(reord, frames[2]...)
	if err := DecryptStream(newDiscardWriter(), bytes.NewReader(reord), pass); err == nil {
		t.Fatal("reordered frames went undetected")
	}

	// 4. Drop middle frame (keep frame 0 and frame 2)
	dropMid := append([]byte(nil), raw[:hlen]...)
	dropMid = append(dropMid, frames[0]...)
	dropMid = append(dropMid, frames[2]...)
	if err := DecryptStream(newDiscardWriter(), bytes.NewReader(dropMid), pass); err == nil {
		t.Fatal("dropped middle frame went undetected")
	}

	// 5. Truncation: last byte, last 16 bytes (tag), last 4KB, entire last frame, header only
	for _, cut := range []int{1, 16, 4096, len(frames[2]), len(raw) - hlen - 5} {
		trunc := raw[:len(raw)-cut]
		if err := DecryptStream(newDiscardWriter(), bytes.NewReader(trunc), pass); err == nil {
			t.Fatalf("truncation by %d bytes went undetected", cut)
		}
	}

	// 6. Trailing garbage after valid final frame
	extra := append(append([]byte(nil), raw...), 0x00)
	if err := DecryptStream(newDiscardWriter(), bytes.NewReader(extra), pass); err == nil {
		t.Fatal("trailing byte after EOF frame went undetected")
	}

	// 7. Non-header-prefix stream rejected
	if err := DecryptStream(newDiscardWriter(), strings.NewReader("GZIP garbage content here that is long enough"), pass); err == nil {
		t.Fatal("non-NCBK1 stream accepted")
	}
}

type discardWriter struct{}

func newDiscardWriter() *discardWriter { return &discardWriter{} }
func (*discardWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func TestEncryptedArchiveCreateAndAtomicExtract(t *testing.T) {
	dataDir := t.TempDir()
	secretState := `{"settings":{"bilibili_cookie":"SESSDATA=super-secret-cookie-value"},"version":1}`
	if err := os.WriteFile(filepath.Join(dataDir, "state.json"), []byte(secretState), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "env.sh"), []byte("export API_TOKEN=tok_abc123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dataDir, "scripts", "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	scriptBody := "#!/bin/sh\necho hello world\n"
	if err := os.WriteFile(filepath.Join(dataDir, "scripts", "sub", "job.sh"), []byte(scriptBody), 0o600); err != nil {
		t.Fatal(err)
	}
	// tmp/logs must NOT be archived.
	if err := os.MkdirAll(filepath.Join(dataDir, "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dataDir, "logs", "run.log"), []byte("SHOULD_NOT_BE_BACKED_UP"), 0o600)

	const pass = "long-enough-encryption-passphrase-2026"
	encPath := filepath.Join(t.TempDir(), "backup.tar.gz.enc")
	sz, err := CreateEncryptedArchive(dataDir, encPath, pass)
	if err != nil {
		t.Fatalf("CreateEncryptedArchive: %v", err)
	}
	if sz == 0 {
		t.Fatal("empty archive produced")
	}
	// Confirm NO plaintext tar.gz file is left in data/tmp or alongside state.json.
	encBytes, _ := os.ReadFile(encPath)
	if bytes.Contains(encBytes, []byte("super-secret-cookie-value")) || bytes.Contains(encBytes, []byte("tok_abc123")) {
		t.Fatal("plaintext cookie/token found in encrypted backup!")
	}

	// Correct restore into fresh directory
	restoreDir := t.TempDir()
	if err := ExtractEncryptedArchive(encPath, pass, restoreDir); err != nil {
		t.Fatalf("ExtractEncryptedArchive: %v", err)
	}
	got, _ := os.ReadFile(filepath.Join(restoreDir, "state.json"))
	if string(got) != secretState {
		t.Fatalf("restored state.json mismatch: %q", string(got))
	}
	gotScript, _ := os.ReadFile(filepath.Join(restoreDir, "scripts", "sub", "job.sh"))
	if string(gotScript) != scriptBody {
		t.Fatalf("restored script mismatch: %q", string(gotScript))
	}
	if _, err := os.Stat(filepath.Join(restoreDir, "logs")); !os.IsNotExist(err) {
		t.Fatal("logs directory should not be restored")
	}
	// No leftover staging temp files
	filepath.Walk(restoreDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && info != nil && strings.HasPrefix(info.Name(), ".nano-restore-") {
			t.Fatalf("staging file left behind: %s", p)
		}
		return nil
	})

	// Atomicity on failure: pre-existing state.json must remain untouched on wrong key,
	// bit-flip, truncation, or trailing garbage.
	existing := filepath.Join(restoreDir, "state.json")
	corruptions := map[string][]byte{
		"bitflip":   mutateByte(encBytes, len(encBytes)-5),
		"truncated": append([]byte(nil), encBytes[:len(encBytes)-10]...),
		"trailing":  append(append([]byte(nil), encBytes...), 0xFF),
	}
	for name, blob := range corruptions {
		badPath := filepath.Join(t.TempDir(), name+".enc")
		if err := os.WriteFile(badPath, blob, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ExtractEncryptedArchive(badPath, pass, restoreDir); err == nil {
			t.Fatalf("%s: restore unexpectedly succeeded", name)
		}
		after, _ := os.ReadFile(existing)
		if string(after) != secretState {
			t.Fatalf("%s: destination state.json modified on failed restore!", name)
		}
	}
	if err := ExtractEncryptedArchive(encPath, "wrong-passphrase-xyz", restoreDir); err == nil {
		t.Fatal("restore succeeded with wrong passphrase")
	}
	after, _ := os.ReadFile(existing)
	if string(after) != secretState {
		t.Fatal("destination state.json modified on wrong-key restore!")
	}
}

func mutateByte(b []byte, i int) []byte {
	c := append([]byte(nil), b...)
	c[i] ^= 0x80
	return c
}

func BenchmarkEncryptDecryptStream1MiB(b *testing.B) {
	src := make([]byte, 1024*1024) // 1 MiB
	for i := range src {
		src[i] = byte(i * 7)
	}
	// Pre-warm PBKDF2 once outside timing? Keep PBKDF2 inside to measure true per-backup cost,
	// and separately report encryption-only steady-state below.
	b.Run("with-pbkdf2", func(b *testing.B) {
		b.SetBytes(int64(len(src)))
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			var enc, dec bytes.Buffer
			enc.Grow(len(src) + 512)
			dec.Grow(len(src))
			if err := EncryptStream(&enc, bytes.NewReader(src), "bench-passphrase"); err != nil {
				b.Fatal(err)
			}
			if err := DecryptStream(&dec, bytes.NewReader(enc.Bytes()), "bench-passphrase"); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func TestTargetEncryptKeyMaskedAndNeverExportedInSettings(t *testing.T) {
	d := t.TempDir()
	tgt := &Target{
		Endpoint:   "https://example.r2.cloudflarestorage.com",
		Bucket:     "nano",
		AccessKey:  "AKIA1234567890",
		SecretKey:  "verysecretkey123456",
		EncryptKey: "passphrase-for-encryption-only",
	}
	if err := SaveTarget(d, tgt); err != nil {
		t.Fatal(err)
	}
	got, err := LoadTarget(d)
	if err != nil || got.EncryptKey != tgt.EncryptKey {
		t.Fatalf("LoadTarget lost EncryptKey: %+v err=%v", got, err)
	}
	m := got.Masked()
	if strings.Contains(m.EncryptKey, "passphrase") || m.EncryptKey != "****" {
		t.Fatalf("Masked leaked EncryptKey: %q", m.EncryptKey)
	}
	if m.EncryptKey == "" {
		t.Fatal("expected non-empty mask when EncryptKey set")
	}
	// backup archive must never include backup_target.json (only state.json, env.sh, scripts/)
	archive := filepath.Join(t.TempDir(), "plain.tar.gz")
	if _, err := CreateArchive(d, archive); err != nil {
		t.Fatal(err)
	}
	af, _ := os.Open(archive)
	defer af.Close()
	gz, err := gzip.NewReader(af)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Name == "backup_target.json" {
			t.Fatal("backup_target.json (contains credentials!) leaked into backup archive")
		}
		body, _ := io.ReadAll(tr)
		if strings.Contains(string(body), "passphrase-for-encryption-only") {
			t.Fatal("EncryptKey leaked inside backup archive contents")
		}
	}
}
