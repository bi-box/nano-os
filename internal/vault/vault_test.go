package vault

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash"
	"bytes"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRFC6238VectorsSHA1(t *testing.T) {
	seed := []byte("12345678901234567890")
	secret := base32.StdEncoding.EncodeToString(seed)
	cases := []struct {
		unix int64
		c8   string
		c6   string
	}{
		{59, "94287082", "287082"},
		{1111111109, "07081804", "081804"},
		{1111111111, "14050471", "050471"},
		{1234567890, "89005924", "005924"},
		{2000000000, "69279037", "279037"},
		{20000000000, "65353130", "353130"},
	}
	for _, tc := range cases {
		r8, err := GenerateTOTP(secret, 8, 30, "SHA1", time.Unix(tc.unix, 0))
		if err != nil || r8.Code != tc.c8 {
			t.Fatalf("T= %d 8-digit got %s err=%v want %s", tc.unix, r8.Code, err, tc.c8)
		}
		r6, err := GenerateTOTP(secret, 6, 30, "SHA1", time.Unix(tc.unix, 0))
		if err != nil || r6.Code != tc.c6 {
			t.Fatalf("T=%d 6-digit got %s err=%v want %s", tc.unix, r6.Code, err, tc.c6)
		}
		// Same window must produce same code, remaining must be within (0, period].
		rSame, _ := GenerateTOTP(secret, 8, 30, "SHA1", time.Unix((tc.unix/30)*30+29, 0))
		if rSame.Code != tc.c8 || rSame.Remaining <= 0 || rSame.Remaining > 30 {
			t.Fatalf("window consistency failed at T=%d: %+v", tc.unix, rSame)
		}
	}
}

func TestParseTOTPSecretFormats(t *testing.T) {
	sec, d, p, alg, err := ParseTOTPSecret("otpauth://totp/Example:alice?secret=jbswy3dpehpk3pxp&issuer=Example&digits=8&period=60&algorithm=SHA256")
	if err != nil || sec != "JBSWY3DPEHPK3PXP" || d != 8 || p != 60 || alg != "SHA256" {
		t.Fatalf("otpauth parse got (%q,%d,%d,%s,%v)", sec, d, p, alg, err)
	}
	sec2, d2, p2, _, err := ParseTOTPSecret("jbsw y3dp-ehpk3pxp")
	if err != nil || sec2 != "JBSWY3DPEHPK3PXP" || d2 != 6 || p2 != 30 {
		t.Fatalf("raw base32 parse got (%q,%d,%d,%v)", sec2, d2, p2, err)
	}
	if _, _, _, _, err := ParseTOTPSecret("abc!@#"); err == nil {
		t.Fatal("expected invalid base32 error")
	}
	if _, _, _, _, err := ParseTOTPSecret("otpauth://totp/x?secret=JBSWY3DPEHPK3PXP&digits=12"); err == nil {
		t.Fatal("expected invalid digits error")
	}
}

func TestVaultEncryptedLifecycleAndMemoryWipe(t *testing.T) {
	dir := t.TempDir()
	pass := "Master-Pass-123!"
	if _, err := Init(dir, "short"); err == nil {
		t.Fatal("short password must be rejected")
	}
	s, err := Init(dir, pass)
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if _, err := Init(dir, pass); err == nil {
		t.Fatal("second Init must refuse to overwrite")
	}

	e1, err := s.Put(Entry{Title: "达拉斯小鸡", Username: "root", Password: "SuperSecretPW!999", URL: "ssh://2602:fdb7:0:aa3::2c", Notes: "nano panel pass"})
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	e2, err := s.Put(Entry{Title: "GitHub", Username: "octocat", Password: "ghp_topsecret_token_123", TOTPSecret: "otpauth://totp/GitHub:octo?secret=JBSWY3DPEHPK3PXP"})
	if err != nil {
		t.Fatalf("Put totp: %v", err)
	}
	if e2.TOTPDigits != 6 || e2.TOTPPeriod != 30 {
		t.Fatalf("totp defaults not applied: %+v", e2)
	}

	// Raw file on disk must never contain plaintext secrets, titles or passwords.
	raw, err := os.ReadFile(filepath.Join(dir, fileName))
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"SuperSecretPW!999", "ghp_topsecret_token_123", "JBSWY3DPEHPK3PXP", "达拉斯小鸡", "Master-Pass-123!"} {
		if bytes.Contains(raw, []byte(needle)) {
			t.Fatalf("plaintext leak on disk: found %q in vault.json", needle)
		}
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(dir, fileName))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("vault.json perm want 0600 got %v err=%v", fi, err)
		}
	}
	// No leftover .tmp files.
	files, _ := os.ReadDir(dir)
	if len(files) != 1 {
		t.Fatalf("expected only vault.json in dir, got %d entries", len(files))
	}

	// Wrong password fails without unlocking.
	if _, err := Unlock(dir, "Wrong-Pass-999"); err == nil {
		t.Fatal("wrong password unlock must fail")
	}

	// Tamper ciphertext -> GCM auth must reject.
	tampered := append([]byte(nil), raw...)
	var env map[string]any
	if err := json.Unmarshal(tampered, &env); err != nil {
		t.Fatal(err)
	}
	ct, _ := base64.StdEncoding.DecodeString(env["data"].(string))
	ct[len(ct)/2] ^= 0x80
	env["data"] = base64.StdEncoding.EncodeToString(ct)
	tb, _ := json.Marshal(env)
	tpath := filepath.Join(dir, fileName)
	if err := os.WriteFile(tpath, tb, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Unlock(dir, pass); err == nil {
		t.Fatal("tampered ciphertext must fail authentication")
	}
	// Restore good bytes.
	if err := os.WriteFile(tpath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Lock zeroizes the underlying key slice and drops entries.
	keyRef := s.key
	s.Lock()
	if s.key != nil || s.entries != nil {
		t.Fatal("Lock did not clear key/entries")
	}
	for i, b := range keyRef {
		if b != 0 {
			t.Fatalf("key byte %d not zeroed", i)
		}
	}
	if _, err := s.List(); err == nil {
		t.Fatal("locked store List must fail")
	}

	s2, err := Unlock(dir, pass)
	if err != nil {
		t.Fatalf("Unlock correct pass: %v", err)
	}
	defer s2.Lock()

	// Update existing preserves CreatedAt and updates password.
	updated, err := s2.Put(Entry{ID: e1.ID, Title: "达拉斯小鸡", Username: "root", Password: "NewItemPW-777"})
	if err != nil || updated.CreatedAt != e1.CreatedAt || updated.Password != "NewItemPW-777" {
		t.Fatalf("update failed: %+v err=%v", updated, err)
	}

	// TOTP code generation on entry.
	codeRes, err := s2.TOTPFor(e2.ID, time.Unix(59, 0))
	if err != nil || len(codeRes.Code) != 6 {
		t.Fatalf("TOTPFor failed: %+v err=%v", codeRes, err)
	}

	// Change master password -> old pass rejected, new pass works, data intact.
	if err := s2.ChangePassword("BrandNew-Master-456"); err != nil {
		t.Fatalf("ChangePassword: %v", err)
	}
	if _, err := Unlock(dir, pass); err == nil {
		t.Fatal("old master password should be invalid after ChangePassword")
	}
	s3, err := Unlock(dir, "BrandNew-Master-456")
	if err != nil {
		t.Fatalf("unlock with new master password failed: %v", err)
	}
	list, _ := s3.List()
	if len(list) != 2 {
		t.Fatalf("expected 2 entries after re-key, got %d", len(list))
	}
	ok, err := s3.Delete(e1.ID)
	if err != nil || !ok {
		t.Fatalf("delete failed: %v", err)
	}
	ok2, _ := s3.Delete(e1.ID)
	if ok2 {
		t.Fatal("second delete of same id should report false")
	}
	if _, err := s3.Put(Entry{Title: "", Password: "x"}); err == nil || !strings.Contains(err.Error(), "标题") {
		t.Fatalf("empty title must fail, got %v", err)
	}
}

func BenchmarkVaultDeriveKey(b *testing.B) {
	salt := []byte("0123456789abcdef")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		k, err := deriveKey("Benchmark-Pass-1", salt, keyIters)
		if err != nil {
			b.Fatal(err)
		}
		wipe(k)
	}
}

func BenchmarkVaultTOTPGenerate(b *testing.B) {
	now := time.Unix(1700000000, 0)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := GenerateTOTP("JBSWY3DPEHPK3PXP", 6, 30, "SHA1", now); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkVaultListAndTOTP50(b *testing.B) {
	dir := b.TempDir()
	s, err := Init(dir, "Bench-Master-Pass-123")
	if err != nil {
		b.Fatal(err)
	}
	defer s.Lock()
	for i := 0; i < 50; i++ {
		if _, err := s.Put(Entry{Title: "svc", Password: "pw", TOTPSecret: "JBSWY3DPEHPK3PXP"}); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	b.ReportAllocs()
	now := time.Now()
	for i := 0; i < b.N; i++ {
		list, err := s.List()
		if err != nil || len(list) != 50 {
			b.Fatal("bad list")
		}
		for _, e := range list {
			if _, err := GenerateTOTP(e.TOTPSecret, e.TOTPDigits, e.TOTPPeriod, e.TOTPAlg, now); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func TestGenerateTOTPMatchesStdlibHMAC(t *testing.T) {
	refCode := func(t *testing.T, rawKey []byte, digits, period int, alg string, now time.Time) string {
		t.Helper()
		var counterB [8]byte
		binary.BigEndian.PutUint64(counterB[:], uint64(now.Unix())/uint64(period))
		var mh hash.Hash
		if alg == "SHA256" {
			mh = hmac.New(sha256.New, rawKey)
		} else {
			mh = hmac.New(sha1.New, rawKey)
		}
		mh.Write(counterB[:])
		sum := mh.Sum(nil)
		off := sum[len(sum)-1] & 0x0f
		bin := (uint32(sum[off])&0x7f)<<24 | uint32(sum[off+1])<<16 | uint32(sum[off+2])<<8 | uint32(sum[off+3])
		mod := uint32(1)
		for i := 0; i < digits; i++ {
			mod *= 10
		}
		return fmt.Sprintf("%0*d", digits, bin%mod)
	}

	rnd := make([]byte, 120)
	if _, err := rand.Read(rnd); err != nil {
		t.Fatal(err)
	}
	times := []int64{0, 1, 29, 30, 59, 1700000000, 20000000000}
	for _, keyLen := range []int{10, 20, 32, 63, 64, 65, 100} {
		secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rnd[:keyLen])
		for _, alg := range []string{"SHA1", "SHA256", "sha256"} {
			for _, period := range []int{30, 60} {
				for _, digits := range []int{6, 7, 8} {
					for _, ts := range times {
						got, err := GenerateTOTP(secret, digits, period, alg, time.Unix(ts, 0))
						if err != nil {
							t.Fatalf("GenerateTOTP keyLen=%d err=%v", keyLen, err)
						}
						normAlg := "SHA1"
						if strings.EqualFold(alg, "SHA256") {
							normAlg = "SHA256"
						}
						want := refCode(t, rnd[:keyLen], digits, period, normAlg, time.Unix(ts, 0))
						if got.Code != want {
							t.Fatalf("mismatch keyLen=%d alg=%s period=%d digits=%d ts=%d: got %s want %s", keyLen, alg, period, digits, ts, got.Code, want)
						}
					}
				}
			}
		}
	}
}
