package web

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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
