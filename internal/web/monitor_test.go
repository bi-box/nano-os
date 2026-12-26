//go:build !panel_tasks && !panel_media && !panel_vault && !panel_studio

package web

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMonitorAPIAuthPublicSanitizationAndCRUD(t *testing.T) {
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer targetSrv.Close()

	ts, _, _ := testServer(t)
	client, ck := loginClient(t, ts)

	// 1. Management API requires login.
	code, _, _ := doReq(t, client, "GET", ts.URL+"/api/monitor", "", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated monitor list status=%d, want 401", code)
	}
	// 2. Cross-origin creation rejected by CSRF Origin check.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/monitor", `{"url":"https://example.com"}`, ck, "https://evil.example")
	if code != http.StatusForbidden {
		t.Fatalf("cross-origin monitor create status=%d, want 403", code)
	}

	// 3. Create public monitor + private monitor.
	body := `{"name":"公开服务A","url":"` + targetSrv.URL + `","public":true,"enabled":true,"interval_sec":60}`
	code, respMap, _ := doReq(t, client, "POST", ts.URL+"/api/monitor", body, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("create monitor failed: %d %v", code, respMap)
	}
	id, _ := respMap["target"].(map[string]any)["id"].(string)
	if id == "" {
		t.Fatalf("missing target id: %v", respMap)
	}
	privBody := `{"name":"内网私隐服务B","url":"http://10.91.0.40:5432","public":false,"enabled":true}`
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/monitor", privBody, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("create private monitor failed: %d", code)
	}

	// 4. Manual immediate check performs real HTTP probe.
	code, chkMap, _ := doReq(t, client, "POST", ts.URL+"/api/monitor/"+id+"/check", `{}`, ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("manual check failed: %d %v", code, chkMap)
	}
	entry := chkMap["entry"].(map[string]any)
	if entry["state"].(map[string]any)["status"] != "up" {
		t.Fatalf("expected status up, got %v", entry["state"])
	}

	// 5. Public /status HTML & /status.json are reachable WITHOUT auth cookie,
	//    contain public monitor name, and NEVER leak URL or private monitor name.
	pubClient := &http.Client{}
	htmlResp, err := pubClient.Get(ts.URL + "/status")
	if err != nil {
		t.Fatal(err)
	}
	htmlBytes, _ := io.ReadAll(htmlResp.Body)
	_ = htmlResp.Body.Close()
	htmlStr := string(htmlBytes)
	if htmlResp.StatusCode != http.StatusOK {
		t.Fatalf("public /status status=%d", htmlResp.StatusCode)
	}
	if !strings.Contains(htmlStr, "公开服务A") || strings.Contains(htmlStr, targetSrv.URL) || strings.Contains(htmlStr, "内网私隐服务B") {
		t.Fatalf("public status HTML leaked private data or missing public name: %s", htmlStr)
	}

	jResp, err := pubClient.Get(ts.URL + "/status.json")
	if err != nil {
		t.Fatal(err)
	}
	jBytes, _ := io.ReadAll(jResp.Body)
	_ = jResp.Body.Close()
	js := string(jBytes)
	if strings.Contains(js, targetSrv.URL) || strings.Contains(js, "内网私隐服务B") || strings.Contains(js, `"url"`) {
		t.Fatalf("status.json leaked URL or private monitor: %s", js)
	}
	var parsed map[string]any
	if err := json.Unmarshal(jBytes, &parsed); err != nil {
		t.Fatalf("status.json invalid JSON: %v", err)
	}

	// 6. Invalid URL rejected.
	code, _, _ = doReq(t, client, "POST", ts.URL+"/api/monitor", `{"url":"ftp://bad"}`, ck, ts.URL)
	if code != http.StatusBadRequest {
		t.Fatalf("ftp:// monitor URL accepted, got %d", code)
	}

	// 7. Delete monitor.
	code, _, _ = doReq(t, client, "DELETE", ts.URL+"/api/monitor/"+id, "", ck, ts.URL)
	if code != http.StatusOK {
		t.Fatalf("delete monitor status=%d", code)
	}
	code, listMap, _ := doReq(t, client, "GET", ts.URL+"/api/monitor", "", ck, "")
	if code != http.StatusOK {
		t.Fatal("list failed after delete")
	}
	items := listMap["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("expected 1 remaining monitor, got %d", len(items))
	}
}
