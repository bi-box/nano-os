//go:build !panel_tasks && !panel_media && !panel_vault && !panel_studio

package web

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestDiagRoutesAuthAndMatrix(t *testing.T) {
	ts, _, _ := testServer(t)
	client := &http.Client{Timeout: 20 * time.Second}

	if code, _, _ := doReq(t, client, "POST", ts.URL+"/api/diag", `{"kind":"ports","hosts":["127.0.0.1"],"ports":[80]}`, nil, ""); code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", code)
	}
	code, _, ck := doReq(t, client, "POST", ts.URL+"/api/login", `{"password":"test-admin-pass-123"}`, nil, "")
	if code != http.StatusOK || ck == nil {
		t.Fatalf("login failed: %d", code)
	}
	if code, _, _ := doReq(t, client, "POST", ts.URL+"/api/diag", `{"kind":"ports","hosts":["127.0.0.1"],"ports":[80]}`, ck, "https://evil.example"); code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin, got %d", code)
	}
	if code, _, _ := doReq(t, client, "POST", ts.URL+"/api/diag", `{"kind":"bogus"}`, ck, ""); code != http.StatusBadRequest {
		t.Fatalf("expected 400 for bad kind, got %d", code)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	openPort := ln.Addr().(*net.TCPAddr).Port

	code, body, _ := doReq(t, client, "POST", ts.URL+"/api/diag",
		fmt.Sprintf(`{"kind":"ports","hosts":["127.0.0.1"],"ports":[%d],"timeout_ms":500}`, openPort), ck, "")
	if code != http.StatusOK || body["kind"] != "ports" {
		t.Fatalf("ports diag failed: %d %+v", code, body)
	}
	result := body["result"].(map[string]any)
	if result["total_open"].(float64) != 1 {
		t.Fatalf("expected 1 open port, got %+v", result)
	}

	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/diag", `{"kind":"trace","host":"127.0.0.1\r\nEVIL"}`, ck, "")
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for host injection, got %d", code)
	}

	// Local mock TCP/43 server to verify WHOIS end-to-end through the API.
	wln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wln.Close()
	go func() {
		for {
			c, err := wln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				buf := make([]byte, 256)
				n, _ := c.Read(buf)
				if !strings.Contains(strings.ToLower(string(buf[:n])), "example.com") {
					return
				}
				fmt.Fprint(c, "Registrar: Test Registrar\r\nRegistry Expiry Date: 2027-06-15T00:00:00Z\r\n")
			}(c)
		}
	}()
	code, body, _ = doReq(t, client, "POST", ts.URL+"/api/diag",
		fmt.Sprintf(`{"kind":"whois","domain":"example.com","server":%q}`, wln.Addr().String()), ck, "")
	if code != http.StatusOK || body["kind"] != "whois" {
		t.Fatalf("whois diag failed: %d %+v", code, body)
	}
	wres := body["result"].(map[string]any)
	if wres["expiry"] != "2027-06-15" || wres["registrar"] != "Test Registrar" {
		t.Fatalf("unexpected whois result: %+v", wres)
	}
}
