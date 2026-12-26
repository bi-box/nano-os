//go:build !panel_tasks && !panel_media && !panel_tools && !panel_vault && !panel_ops && !panel_studio

package web

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"nano/internal/store"
)

func TestAuthCRUDAndSecurity(t *testing.T) {
	ts, _, _ := testServer(t)
	// Client without redirect following issues: default client stores no cookies automatically (no Jar), good.
	client := &http.Client{Timeout: 15 * time.Second}

	// 1. Unauthorized API access must 401.
	code, _, _ := doReq(t, client, "GET", ts.URL+"/api/tasks", "", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without cookie, got %d", code)
	}

	// 2. Wrong password rejected.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/login", `{"password":"wrong"}`, nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for wrong password, got %d", code)
	}

	// 3. Correct login yields HttpOnly cookie.
	code, _, ck := doReq(t, client, "POST", ts.URL+"/api/login", `{"password":"test-admin-pass-123"}`, nil, "")
	if code != http.StatusOK || ck == nil || !ck.HttpOnly {
		t.Fatalf("login failed code=%d ck=%+v", code, ck)
	}

	// 4. Cross-origin mutating request rejected (CSRF).
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/tasks", `{"name":"evil","command":"echo bad"}`, ck, "https://evil.example.com")
	if code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin POST, got %d", code)
	}

	// 5. Valid task creation with bad cron rejected; good cron accepted; @every accepted.
	code, m, _ := doReq(t, client, "POST", ts.URL+"/api/tasks", `{"name":"bad","command":"echo hi","cron":"99 * * * *"}`, ck, ts.URL)
	if code != http.StatusBadRequest {
		t.Fatalf("expected bad cron rejection, got %d %v", code, m)
	}
	code, m, _ = doReq(t, client, "POST", ts.URL+"/api/tasks", `{"name":"good","command":"echo hello-nano","cron":"*/5 * * * *"}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("create task failed: %d %v", code, m)
	}
	taskMap := m["task"].(map[string]any)
	tid := taskMap["id"].(string)

	// 6. Manual run and log retrieval.
	code, m, _ = doReq(t, client, "POST", ts.URL+"/api/tasks/"+tid+"/run", `{}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("run task failed: %d %v", code, m)
	}
	rid := m["run_id"].(string)
	var logText string
	for i := 0; i < 50; i++ {
		code, lm, _ := doReq(t, client, "GET", ts.URL+"/api/runs/"+rid+"/log", "", ck, "")
		if code != http.StatusOK {
			t.Fatalf("log fetch failed: %d", code)
		}
		logText = lm["text"].(string)
		if lm["status"] != "running" && lm["status"] != "queued" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !strings.Contains(logText, "hello-nano") {
		t.Fatalf("task output not found in log: %s", logText)
	}

	// 7. File API blocks path traversal.
	code, _, _ = doReq(t, client, "GET", ts.URL+"/api/files/content?path=../state.json", "", ck, "")
	if code != http.StatusBadRequest {
		t.Fatalf("path traversal not blocked: %d", code)
	}

	// 8. Batch env import.
	code, m, _ = doReq(t, client, "POST", ts.URL+"/api/envs/import", `{"text":"export FOO=bar\n# comment\nBAD-NAME=x\nTOKEN=\"abc 123\"\n"}`, ck, ts.URL)
	if code != http.StatusOK || m["imported"].(float64) != 2 {
		t.Fatalf("env import unexpected: %d %v", code, m)
	}

	// 9. Backup roundtrip works.
	code, _, _ = doReq(t, client, "GET", ts.URL+"/api/backup", "", ck, "")
	if code != http.StatusOK {
		t.Fatalf("backup failed: %d", code)
	}

	// 10. Web terminal executes command and returns output; tunnel endpoints safe.
	code, m, _ = doReq(t, client, "POST", ts.URL+"/api/terminal", `{"command":"echo webterm_ok_123","timeout_sec":15}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("terminal exec failed: %d %v", code, m)
	}
	termRid := m["run_id"].(string)
	foundTerm := false
	for i := 0; i < 40; i++ {
		_, lm, _ := doReq(t, client, "GET", ts.URL+"/api/runs/"+termRid+"/log", "", ck, "")
		if txt, _ := lm["text"].(string); strings.Contains(txt, "webterm_ok_123") && lm["status"] != "running" && lm["status"] != "queued" {
			foundTerm = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !foundTerm {
		t.Fatal("web terminal command output not observed")
	}
	code, _, _ = doReq(t, client, "GET", ts.URL+"/api/tunnel", "", ck, "")
	if code != http.StatusOK {
		t.Fatalf("tunnel status failed: %d", code)
	}
}

func TestS3BackupTargetAPIMasksSecretAndNeverLeaksInLogs(t *testing.T) {
	ts, st, _ := testServer(t)
	client := &http.Client{Timeout: 15 * time.Second}

	code, _, ck := doReq(t, client, "POST", ts.URL+"/api/login", `{"password":"test-admin-pass-123"}`, nil, "")
	if code != http.StatusOK || ck == nil {
		t.Fatalf("login failed code=%d ck=%+v", code, ck)
	}

	const secret = "S3-TopSecret-Value-987654321"
	putBody := `{"endpoint":"http://127.0.0.1:1","bucket":"bk","region":"auto","access_key":"AKTEST1234","secret_key":"` + secret + `","prefix":"nano"}`
	code, _, _ = doReq(t, client, "PUT", ts.URL+"/api/backup/target", putBody, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("PUT target status=%d", code)
	}
	_, got, _ := doReq(t, client, "GET", ts.URL+"/api/backup/target", "", ck, "")
	if b, _ := json.Marshal(got); strings.Contains(string(b), secret) {
		t.Fatalf("API returned plaintext secret: %s", string(b))
	}

	// Cross-origin mutating request must be rejected (CSRF applies to new routes too).
	code, _, _ = doReq(t, client, "PUT", ts.URL+"/api/backup/target", putBody, ck, "https://evil.example")
	if code != http.StatusForbidden {
		t.Fatalf("cross-origin PUT status=%d want 403", code)
	}

	// Unauthenticated access rejected.
	code, _, _ = doReq(t, client, "GET", ts.URL+"/api/backup/target", "", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET status=%d want 401", code)
	}

	// Trigger a backup run; connection to 127.0.0.1:1 fails, but the run log must
	// never contain the secret key (it travels via env, never argv).
	code, res, _ := doReq(t, client, "POST", ts.URL+"/api/backup/s3/run", `{}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("run trigger status=%d body=%v", code, res)
	}
	runID, _ := res["run_id"].(string)
	if runID == "" {
		t.Fatal("missing run_id")
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		st.View(func(d *store.Data) {
			if r := d.Runs[runID]; r != nil {
				status = r.Status
			}
		})
		if status != "" && status != "queued" && status != "running" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	lb, _ := os.ReadFile(st.LogPath(runID))
	if strings.Contains(string(lb), secret) {
		t.Fatalf("secret leaked into run log://n%s", string(lb))
	}
}
