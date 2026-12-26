//go:build panel_tasks || panel_media || panel_tools || panel_vault || panel_ops || panel_studio

package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"nano/internal/auth"
	"nano/internal/store"
)

func TestPanelCoreBootAndRoutes(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv, _, err := NewServer(st, "127.0.0.1:0", "pw12345")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	resp, err := http.Get(ts.URL + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 before login, got %d", resp.StatusCode)
	}

	loginBody, _ := json.Marshal(map[string]string{"password": "pw12345"})
	resp, err = http.Post(ts.URL+"/api/login", "application/json", bytes.NewReader(loginBody))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: %d", resp.StatusCode)
	}
	cookie := resp.Cookies()[0]
	if cookie.Name != auth.SessionCookie {
		t.Fatalf("unexpected cookie %s", cookie.Name)
	}
	req, _ := http.NewRequest("GET", ts.URL+"/api/overview", nil)
	req.AddCookie(cookie)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var ov map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&ov)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("overview failed: %d", resp.StatusCode)
	}
	if pm, _ := ov["panel_mode"].(string); pm == "" || pm == "full" {
		t.Fatalf("expected sub-panel mode, got %q", pm)
	}

	// Verify endpoints that depend on an absent scheduler never panic in sub-panel builds.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{"POST", "/api/terminal", `{"command":"echo hi"}`},
		{"POST", "/api/dl/save", `{"url":"https://example.com/a.mp4"}`},
		{"POST", "/api/backup/s3/run", `{}`},
		{"POST", "/api/hub/switch", `{"module":"sys"}`},
	} {
		req, _ := http.NewRequest(tc.method, ts.URL+tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", ts.URL)
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s err: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 500 && resp.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("%s %s unexpectedly returned %d (possible panic)", tc.method, tc.path, resp.StatusCode)
		}
	}

	// Verify mode-specific expected endpoint is wired up properly.
	pm, _ := ov["panel_mode"].(string)
	wantPath := map[string]string{
		"tasks":  "/api/tasks",
		"media":  "/api/downloads",
		"vault":  "/api/vault/status",
		"ops":    "/api/monitor",
		"studio": "/api/rss",
		"tools":  "/api/vault/status",
	}[pm]
	if wantPath != "" {
		req, _ := http.NewRequest("GET", ts.URL+wantPath, nil)
		req.AddCookie(cookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", wantPath, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("mode=%s GET %s expected 200, got %d", pm, wantPath, resp.StatusCode)
		}
	}
}
