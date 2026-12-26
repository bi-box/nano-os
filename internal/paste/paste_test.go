package paste

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPasteEncryptionBurnAndPassword(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	secretText := "SUPER-SECRET-BURNER-NOTE-999"
	meta, err := st.Create("Top Secret", secretText, "txt", "s3cr3t", true, 3600)
	if err != nil {
		t.Fatal(err)
	}
	// Verify ciphertext on disk never contains plaintext.
	raw, err := os.ReadFile(filepath.Join(dir, "pastes", meta.ID+".enc"))
	if err != nil || strings.Contains(string(raw), secretText) {
		t.Fatalf("plaintext leaked on disk or unreadable: err=%v", err)
	}
	// Wrong password must fail and NOT burn the paste.
	if _, _, _, err := st.Read(meta.ID, "wrong"); err != ErrWrongPassword {
		t.Fatalf("expected ErrWrongPassword, got %v", err)
	}
	// Correct password returns plaintext and burns file.
	gotMeta, content, burned, err := st.Read(meta.ID, "s3cr3t")
	if err != nil || content != secretText || !burned || gotMeta.Views != 1 {
		t.Fatalf("read failed: content=%q burned=%v err=%v", content, burned, err)
	}
	// Second read must return not found.
	if _, _, _, err := st.Read(meta.ID, "s3cr3t"); err == nil {
		t.Fatal("expected paste burned after first read")
	}
}
