//go:build !panel_tasks && !panel_media && !panel_vault && !panel_studio

package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDDNSAPIAuthCSRFMaskingAndPersistence(t *testing.T) {
	ts, st, _ := testServer(t)
	client, ck := loginClient(t, ts)

	// 1. Unauthenticated access rejected.
	code, _, _ := doReq(t, client, "GET", ts.URL+"/api/ddns", "", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated ddns status=%d, want 401", code)
	}
	// 2. Cross-origin write rejected by CSRF Origin check.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/ddns/run", `{}`, ck, "https://evil.example")
	if code != http.StatusForbidden {
		t.Fatalf("cross-origin ddns run status=%d, want 403", code)
	}

	// 3. Save Cloudflare config with token: response masks token.
	body := `{"provider":"cloudflare","token":"cf-super-secret","ip_url":"","records":[{"name":"nas.example.com","type":"AAAA","zone":"example.com","interval_sec":120,"enabled":true}]}`
	code, resp, _ := doReq(t, client, "PUT", ts.URL+"/api/ddns", body, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("put ddns failed: %d %v", code, resp)
	}
	cfgMap := resp["config"].(map[string]any)
	if cfgMap["token"] != "****" {
		t.Fatalf("token not masked in PUT response: %v", cfgMap["token"])
	}
	recs := cfgMap["records"].([]any)
	if len(recs) != 1 {
		t.Fatalf("expected 1 record, got %d", len(recs))
	}
	rec := recs[0].(map[string]any)
	recID, _ := rec["id"].(string)
	if recID == "" {
		t.Fatalf("record id missing: %v", rec)
	}

	// 4. GET masks secret and never echoes plaintext.
	code, listMap, _ := doReq(t, client, "GET", ts.URL+"/api/ddns", "", ck, "")
	if code != http.StatusOK {
		t.Fatalf("get ddns status=%d", code)
	}
	if listMap["token"] != "****" || listMap["provider"] != "cloudflare" {
		t.Fatalf("unexpected ddns view: %v", listMap)
	}

	// 5. Credentials are persisted in data/ddns.json (0600 on unix) for the daemon.
	statePath := filepath.Join(st.Dir(), "ddns.json")
	b, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ddns.json not written: %v", err)
	}
	if !strings.Contains(string(b), "cf-super-secret") {
		t.Fatalf("token not persisted: %s", b)
	}

	// 6. Update with empty token keeps existing credential (UI sends empty when unchanged).
	body2 := `{"provider":"cloudflare","token":"","ip_url":"","records":[{"id":"` + recID + `","name":"nas.example.com","type":"AAAA","zone":"example.com","interval_sec":120,"enabled":true}]}`
	code, _, _ = doReq(t, client, "PUT", ts.URL+"/api/ddns", body2, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("second put failed: %d", code)
	}
	b2, _ := os.ReadFile(statePath)
	if !strings.Contains(string(b2), "cf-super-secret") {
		t.Fatalf("empty token wiped stored credential: %s", b2)
	}

	// 7. Invalid config rejected (bad provider / bad domain).
	code, _, _ = doReq(t, client, "PUT", ts.URL+"/api/ddns", `{"provider":"route53","records":[]}`, ck, ts.URL)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid provider accepted: %d", code)
	}
	code, _, _ = doReq(t, client, "PUT", ts.URL+"/api/ddns", `{"provider":"cloudflare","token":"x","records":[{"name":"not a domain","type":"AAAA","enabled":true}]}`, ck, ts.URL)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid domain accepted: %d", code)
	}

	// 8. Run without any record configured returns 400 (fresh server).
	ts2, _, _ := testServer(t)
	client2, ck2 := loginClient(t, ts2)
	code, _, _ = doReq(t, client2, "POST", ts2.URL+"/api/ddns/run", `{}`, ck2, ts2.URL)
	if code != http.StatusBadRequest {
		t.Fatalf("run with empty config status=%d, want 400", code)
	}
}
