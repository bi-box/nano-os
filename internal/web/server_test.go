package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nano/internal/auth"
	"nano/internal/dl"
	"nano/internal/sched"
	"nano/internal/store"
)

func testServer(t *testing.T) (*httptest.Server, *store.Store, *sched.Service) {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dlSvc := dl.NewService(func() dl.Config { return dl.Config{} })
	sc := sched.New(st, dlSvc)
	sc.Start()
	srv, _, err := NewServer(st, "127.0.0.1:0", "test-admin-pass-123")
	srv.SetSched(sc)
	srv.SetDL(dlSvc)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		sc.Shutdown()
	})
	return ts, st, sc
}

func doReq(t *testing.T, client *http.Client, method, url, body string, cookie *http.Cookie, origin string) (int, map[string]any, *http.Cookie) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	var sessCookie *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == auth.SessionCookie {
			sessCookie = c
		}
	}
	return resp.StatusCode, m, sessCookie
}

func TestLoginRateLimit(t *testing.T) {
	srv, _, err := NewServer(mustStore(t), "127.0.0.1:0", "pw12345")
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	client := ts.Client()

	// 8 failed attempts allowed, 9th rate limited with 429.
	saw429 := false
	for i := 0; i < 10; i++ {
		req, _ := http.NewRequest("POST", ts.URL+"/api/login", strings.NewReader(`{"password":"nope"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusTooManyRequests {
			saw429 = true
			break
		}
	}
	if !saw429 {
		t.Fatal("login brute force was not rate-limited")
	}
}

func TestRootETagAndHubStartAlias(t *testing.T) {
	ts, _, _ := testServer(t)
	client := ts.Client()

	resp, err := client.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	etag := resp.Header.Get("ETag")
	if etag == "" || !strings.HasPrefix(etag, `"go-`) {
		t.Fatalf("GET / ETag = %q, want \"go-...\"", etag)
	}
	if cc := resp.Header.Get("Cache-Control"); !strings.Contains(cc, "no-cache") {
		t.Fatalf("GET / Cache-Control = %q, want no-cache", cc)
	}
	req304, _ := http.NewRequest("GET", ts.URL+"/", nil)
	req304.Header.Set("If-None-Match", etag)
	resp304, err := client.Do(req304)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp304.Body)
	resp304.Body.Close()
	if resp304.StatusCode != http.StatusNotModified {
		t.Fatalf("GET / with ETag = %d, want 304", resp304.StatusCode)
	}

	code, _, cookie := doReq(t, client, "POST", ts.URL+"/api/login", `{"password":"test-admin-pass-123"}`, nil, "")
	if code != http.StatusOK || cookie == nil {
		t.Fatalf("login failed: code=%d cookie=%v", code, cookie)
	}
	_, health, _ := doReq(t, client, "GET", ts.URL+"/api/health", "", nil, "")
	activeMode, _ := health["mode"].(string)
	if activeMode == "" {
		activeMode = "full"
	}
	// Requesting the currently active panel mode via /api/hub/start must succeed immediately without 404.
	code, m, _ := doReq(t, client, "POST", ts.URL+"/api/hub/start", `{"module":"`+activeMode+`"}`, cookie, "")
	if code != http.StatusOK || m["ok"] != true || m["already"] != true {
		t.Fatalf("POST /api/hub/start %s = %d %v, want 200 ok+already", activeMode, code, m)
	}
}

func mustStore(t *testing.T) *store.Store {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st
}
