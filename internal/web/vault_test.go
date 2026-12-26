//go:build !panel_tasks && !panel_media && !panel_ops && !panel_studio

package web

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestVaultWebAPIAuthCRUDLockAndThrottle(t *testing.T) {
	ts, st, _ := testServer(t)
	client, ck := loginClient(t, ts)

	// Unauthenticated rejected.
	anon := &http.Client{}
	code, _, _ := doReq(t, anon, "GET", ts.URL+"/api/vault/status", "", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("unauth status=%d want 401", code)
	}

	// Cross-origin init rejected by CSRF Origin middleware.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/init", `{"password":"VaultMaster-888"}`, ck, "https://evil.example")
	if code != http.StatusForbidden {
		t.Fatalf("cross-origin init status=%d want 403", code)
	}

	// Status before init.
	code, stMap, _ := doReq(t, client, "GET", ts.URL+"/api/vault/status", "", ck, "")
	if code != http.StatusOK || stMap["exists"] != false || stMap["unlocked"] != false {
		t.Fatalf("initial status=%d body=%v", code, stMap)
	}

	// Short master password rejected.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/init", `{"password":"short"}`, ck, ts.URL)
	if code != http.StatusBadRequest {
		t.Fatalf("short pass init status=%d want 400", code)
	}

	// Init.
	code, initMap, _ := doReq(t, client, "POST", ts.URL+"/api/vault/init", `{"password":"VaultMaster-888"}`, ck, ts.URL)
	if code != http.StatusOK || initMap["unlocked"] != true {
		t.Fatalf("init status=%d body=%v", code, initMap)
	}

	// Create entry with TOTP.
	body := `{"title":"VPS Root","username":"root","password":"RootSecretXYZ","totp_secret":"otpauth://totp/VPS:root?secret=JBSWY3DPEHPK3PXP"}`
	code, putMap, _ := doReq(t, client, "POST", ts.URL+"/api/vault/entries", body, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("put entry status=%d body=%v", code, putMap)
	}
	id := putMap["entry"].(map[string]any)["id"].(string)
	if id == "" {
		t.Fatalf("missing entry id: %v", putMap)
	}

	// List entries includes TOTP code.
	code, listMap, _ := doReq(t, client, "GET", ts.URL+"/api/vault/entries", "", ck, "")
	if code != http.StatusOK || listMap["locked"] != false {
		t.Fatalf("list status=%d body=%v", code, listMap)
	}
	entries := listMap["entries"].([]any)
	if len(entries) != 1 {
		t.Fatalf("want 1 entry got %d", len(entries))
	}
	ev := entries[0].(map[string]any)
	if ev["password"] != "RootSecretXYZ" {
		t.Fatalf("unlocked list missing password: %v", ev)
	}
	if codeStr, _ := ev["totp_code"].(string); len(codeStr) != 6 {
		t.Fatalf("expected 6-digit totp_code, got %v", ev["totp_code"])
	}

	// Disk file must not contain plaintext secret.
	disk, err := os.ReadFile(filepath.Join(st.Dir(), "vault.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(disk, []byte("RootSecretXYZ")) || bytes.Contains(disk, []byte("JBSWY3DPEHPK3PXP")) {
		t.Fatal("vault.json on disk leaked plaintext")
	}

	// Lock -> entries returns locked:true without error toast.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/lock", `{}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("lock status=%d", code)
	}
	code, listLocked, _ := doReq(t, client, "GET", ts.URL+"/api/vault/entries", "", ck, "")
	if code != http.StatusOK || listLocked["locked"] != true {
		t.Fatalf("expected locked:true after lock, got %d %v", code, listLocked)
	}
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/entries", `{"title":"x"}`, ck, ts.URL)
	if code != http.StatusForbidden {
		t.Fatalf("write while locked status=%d want 403", code)
	}

	// Unlock wrong (2x) then right.
	for i := 0; i < 2; i++ {
		code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/unlock", `{"password":"bad-pass-000"}`, ck, ts.URL)
		if code != http.StatusUnauthorized {
			t.Fatalf("wrong pass %d status=%d want 401", i, code)
		}
	}
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/unlock", `{"password":"VaultMaster-888"}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("right pass unlock status=%d", code)
	}

	// Change master password, lock, unlock with new password.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/password", `{"new_password":"NewVaultPass-999"}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("change password status=%d", code)
	}
	doReq(t, client, "POST", ts.URL+"/api/vault/lock", `{}`, ck, ts.URL)
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/unlock", `{"password":"VaultMaster-888"}`, ck, ts.URL)
	if code != http.StatusUnauthorized {
		t.Fatalf("old master password unlock status=%d want 401", code)
	}
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/unlock", `{"password":"NewVaultPass-999"}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("new master password unlock status=%d want 200", code)
	}

	// Delete entry.
	code, _, _ = doReq(t, client, "DELETE", ts.URL+"/api/vault/entries/"+id, "", ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("delete entry status=%d", code)
	}
	code, listAfterDel, _ := doReq(t, client, "GET", ts.URL+"/api/vault/entries", "", ck, "")
	if code != http.StatusOK || len(listAfterDel["entries"].([]any)) != 0 {
		t.Fatalf("expected empty list after delete: %v", listAfterDel)
	}

	// Brute force throttle: 3 consecutive wrong passwords (unlocked session was fine, lock first).
	doReq(t, client, "POST", ts.URL+"/api/vault/lock", `{}`, ck, ts.URL)
	for i := 0; i < 3; i++ {
		code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/unlock", `{"password":"wrong-brute-123"}`, ck, ts.URL)
		if code != http.StatusUnauthorized {
			t.Fatalf("brute attempt %d status=%d want 401", i, code)
		}
	}
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/vault/unlock", `{"password":"NewVaultPass-999"}`, ck, ts.URL)
	if code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 backoff after 3 failures, got %d", code)
	}
}
