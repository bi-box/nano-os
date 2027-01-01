package web

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode"

	"nano/internal/i18n"
	"nano/internal/store"
)

func containsCJK(s string) bool {
	for _, r := range s {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func TestI18nAPILanguageSwitching(t *testing.T) {
	t.Setenv("NANO_LANG", "")
	dir := t.TempDir()
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	srv, _, err := NewServer(st, "127.0.0.1:0", "pw-i18n-test")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Default unauthenticated error stays Chinese (backward compatibility).
	resp, err := http.Get(ts.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	var errBody map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || !containsCJK(errBody["error"]) {
		t.Fatalf("expected Chinese 401 by default, got %d %q", resp.StatusCode, errBody["error"])
	}

	// 2. X-Nano-Lang: en returns pure English error.
	req, _ := http.NewRequest("GET", ts.URL+"/api/overview", nil)
	req.Header.Set("X-Nano-Lang", "en")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	errBody = map[string]string{}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || errBody["error"] == "" || containsCJK(errBody["error"]) {
		t.Fatalf("expected English 401 with X-Nano-Lang: en, got %d %q", resp.StatusCode, errBody["error"])
	}

	// 3. Accept-Language: en-US also returns English error.
	req, _ = http.NewRequest("GET", ts.URL+"/api/overview", nil)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	errBody = map[string]string{}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	resp.Body.Close()
	if errBody["error"] == "" || containsCJK(errBody["error"]) {
		t.Fatalf("expected English 401 with Accept-Language en-US, got %q", errBody["error"])
	}

	// 4. Wrong login password in English mode returns English error.
	req, _ = http.NewRequest("POST", ts.URL+"/api/login", bytes.NewBufferString(`{"password":"wrong"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Nano-Lang", "en")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	errBody = map[string]string{}
	_ = json.NewDecoder(resp.Body).Decode(&errBody)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || containsCJK(errBody["error"]) {
		t.Fatalf("expected English wrong-password error, got %d %q", resp.StatusCode, errBody["error"])
	}

	// 5. Public POST /api/lang before login sets cookie but must NOT persist server file.
	req, _ = http.NewRequest("POST", ts.URL+"/api/lang", bytes.NewBufferString(`{"lang":"en"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/lang unauth failed: %d", resp.StatusCode)
	}
	if got := i18n.LoadFile(dir); got != "" {
		t.Fatalf("unauthenticated POST /api/lang must not persist server lang, got %q", got)
	}

	// 6. Login and persist language via POST /api/lang.
	req, _ = http.NewRequest("POST", ts.URL+"/api/login", bytes.NewBufferString(`{"password":"pw-i18n-test"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || len(resp.Cookies()) == 0 {
		t.Fatalf("login failed: %d", resp.StatusCode)
	}
	sessCookie := resp.Cookies()[0]

	req, _ = http.NewRequest("POST", ts.URL+"/api/lang", bytes.NewBufferString(`{"lang":"en"}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sessCookie)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var langResp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&langResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || langResp["lang"] != "en" || langResp["setting"] != "en" {
		t.Fatalf("unexpected POST /api/lang response: %d %+v", resp.StatusCode, langResp)
	}
	if got := i18n.LoadFile(dir); got != "en" {
		t.Fatalf("expected <data>/lang == en after authenticated POST /api/lang, got %q", got)
	}

	// 7. GET /api/session exposes lang & lang_setting.
	req, _ = http.NewRequest("GET", ts.URL+"/api/session", nil)
	req.AddCookie(sessCookie)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var sessData map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&sessData)
	resp.Body.Close()
	if sessData["lang"] != "en" || sessData["lang_setting"] != "en" {
		t.Fatalf("expected session lang=en lang_setting=en, got %+v", sessData)
	}

	// 8. PUT /api/settings omitting lang must preserve saved "en", while lang="auto" clears it.
	req, _ = http.NewRequest("PUT", ts.URL+"/api/settings", bytes.NewBufferString(`{"timezone":"UTC","max_parallel":1,"default_mem_mb":24,"min_free_disk_mb":128}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sessCookie)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	getLang := func() string {
		var l string
		st.View(func(d *store.Data) { l = d.Settings.Lang })
		return l
	}
	if got := getLang(); got != "en" {
		t.Fatalf("omitting lang in PUT /api/settings clobbered setting: got %q, want en", got)
	}

	req, _ = http.NewRequest("PUT", ts.URL+"/api/settings", bytes.NewBufferString(`{"lang":"auto","timezone":"UTC","max_parallel":1,"default_mem_mb":24,"min_free_disk_mb":128}`))
	req.Header.Set("Content-Type", "application/json")
	req.AddCookie(sessCookie)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := getLang(); got != "" {
		t.Fatalf("lang=auto should clear settings.Lang, got %q", got)
	}
	if got := i18n.LoadFile(dir); got != "" {
		t.Fatalf("lang=auto should clear <data>/lang, got %q", got)
	}

	// 9. Embedded UI (index.html.gz) contains English localization & switcher.
	req, _ = http.NewRequest("GET", ts.URL+"/", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var rawUI []byte
	if resp.Header.Get("Content-Encoding") == "gzip" {
		gr, err := gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		rawUI, _ = io.ReadAll(gr)
		gr.Close()
	} else {
		rawUI, _ = io.ReadAll(resp.Body)
	}
	resp.Body.Close()
	uiText := string(rawUI)
	for _, needle := range []string{"Unlock Console", "System Language", "toggleLang", "X-Nano-Lang"} {
		if !strings.Contains(uiText, needle) {
			t.Errorf("embedded UI missing %q", needle)
		}
	}

	// 10. Full-mode public HTML pages & API localization checks.
	if pm, _ := sessData["panel_mode"].(string); pm == "full" {
		resp, err = http.Get(ts.URL + "/status?lang=en")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "Service Status") {
			t.Fatalf("expected English /status page, got %d", resp.StatusCode)
		}

		resp, err = http.Get(ts.URL + "/p/nonexistent?lang=en")
		if err != nil {
			t.Fatal(err)
		}
		b, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(string(b), "Paste Not Found") {
			t.Fatalf("expected English /p/ 404 page, got %d %s", resp.StatusCode, string(b))
		}
	}
}
