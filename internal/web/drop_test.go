package web

import (
	"bytes"
	"time"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func loginClient(t *testing.T, ts *httptest.Server) (*http.Client, *http.Cookie) {
	t.Helper()
	client := &http.Client{Timeout: 15 * time.Second}
	code, _, ck := doReq(t, client, "POST", ts.URL+"/api/login", `{"password":"test-admin-pass-123"}`, nil, "")
	if code != http.StatusOK || ck == nil {
		t.Fatalf("login failed: %d", code)
	}
	return client, ck
}

func TestDropAPIPublicDownloadAndOneTime(t *testing.T) {
	ts, _, _ := testServer(t)
	client, ck := loginClient(t, ts)

	// Unauthenticated management API rejected.
	code, _, _ := doReq(t, client, "GET", ts.URL+"/api/drop", "", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated list status=%d", code)
	}
	// Cross-origin upload rejected.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/drop?name=x.txt&ttl=600", "data", ck, "https://evil.example")
	if code != http.StatusForbidden {
		t.Fatalf("cross-origin upload status=%d", code)
	}

	// 1) Time-limited link: public download works without cookies and supports Range.
	payload := bytes.Repeat([]byte("0123456789abcdef"), 1024) // 16 KiB
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/drop?name=hello.bin&ttl=600", bytes.NewReader(payload))
	req.AddCookie(ck)
	req.Header.Set("Origin", ts.URL)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("upload failed %d: %s", resp.StatusCode, string(b))
	}
	var created struct {
		URL  string `json:"url"`
		Item struct {
			ID string `json:"id"`
		} `json:"item"`
	}
	_ = json.Unmarshal(b, &created)
	if created.URL == "" || !strings.HasPrefix(created.URL, "/f/") {
		t.Fatalf("bad share url: %s", created.URL)
	}

	// Public GET with no auth cookie.
	r2, _ := http.NewRequest(http.MethodGet, ts.URL+created.URL, nil)
	r2.Header.Set("Range", "bytes=0-9")
	r2Resp, err := client.Do(r2)
	if err != nil {
		t.Fatal(err)
	}
	r2Body, _ := io.ReadAll(r2Resp.Body)
	_ = r2Resp.Body.Close()
	if r2Resp.StatusCode != http.StatusPartialContent || string(r2Body) != "0123456789" {
		t.Fatalf("public Range download failed: status=%d body=%q", r2Resp.StatusCode, string(r2Body))
	}
	// Content-Disposition must be attachment (never inline executable).
	if cd := r2Resp.Header.Get("Content-Disposition"); !strings.HasPrefix(cd, "attachment") {
		t.Fatalf("missing attachment disposition: %q", cd)
	}

	// 2) One-time link: first GET succeeds, second GET returns 410 Gone.
	reqOnce, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/drop?name=once.txt&ttl=600&once=1", strings.NewReader("single-use-secret"))
	reqOnce.AddCookie(ck)
	reqOnce.Header.Set("Origin", ts.URL)
	rOnce, err := client.Do(reqOnce)
	if err != nil {
		t.Fatal(err)
	}
	bOnce, _ := io.ReadAll(rOnce.Body)
	_ = rOnce.Body.Close()
	var onceRes struct {
		URL string `json:"url"`
	}
	_ = json.Unmarshal(bOnce, &onceRes)

	for i, wantStatus := range []int{http.StatusOK, http.StatusGone} {
		r, _ := http.NewRequest(http.MethodGet, ts.URL+onceRes.URL, nil)
		rp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(rp.Body)
		_ = rp.Body.Close()
		if rp.StatusCode != wantStatus {
			t.Fatalf("one-time request #%d: got status %d, want %d (body %s)", i+1, rp.StatusCode, wantStatus, string(body))
		}
		if i == 0 && string(body) != "single-use-secret" {
			t.Fatalf("one-time body mismatch: %q", string(body))
		}
	}
}

func TestDropFromURLStreamsRemoteFile(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("remote-payload-123"))
	}))
	defer upstream.Close()

	ts, _, _ := testServer(t)
	client, ck := loginClient(t, ts)
	body := `{"url":"` + upstream.URL + `/pkg.tar.gz","ttl_sec":600}`
	code, m, _ := doReq(t, client, "POST", ts.URL+"/api/drop/from-url", body, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("from-url status=%d body=%v", code, m)
	}
	u, _ := m["url"].(string)
	r, _ := http.NewRequest(http.MethodGet, ts.URL+u, nil)
	rp, err := client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rp.Body)
	_ = rp.Body.Close()
	if string(got) != "remote-payload-123" {
		t.Fatalf("downloaded content mismatch: %q", string(got))
	}
}
