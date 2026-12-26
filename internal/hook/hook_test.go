package hook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestHookVerifyAndSummarize(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	r, err := st.Upsert(Rule{Name: "GH Push", Action: "notify", Secret: "my-secret"})
	if err != nil || r.ID == "" {
		t.Fatalf("upsert failed: %+v %v", r, err)
	}
	body := []byte(`{"ref":"refs/heads/main","repository":{"full_name":"me/nano"},"head_commit":{"message":"feat: 59KB C hub\nbody"}}`)
	mac := hmac.New(sha256.New, []byte("my-secret"))
	mac.Write(body)
	sig := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	if !Verify(r.Secret, "", sig, body) {
		t.Fatal("valid GitHub HMAC signature rejected")
	}
	if !Verify(r.Secret, "my-secret", "", body) {
		t.Fatal("valid direct secret rejected")
	}
	if Verify(r.Secret, "wrong", "sha256=deadbeef", body) {
		t.Fatal("invalid credentials accepted")
	}
	sum := SummarizePayload(r.Name, "push", body)
	if !strings.Contains(sum, "me/nano") || !strings.Contains(sum, "59KB C hub") {
		t.Fatalf("unexpected summary: %s", sum)
	}
	st.RecordHit(r.ID, "1.2.3.4")
	got, _ := st.Get(r.ID)
	if got.Hits != 1 {
		t.Fatalf("expected 1 hit, got %d", got.Hits)
	}
}
