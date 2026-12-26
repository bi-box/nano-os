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

func mustStore(t *testing.T) *store.Store {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return st
}
