//go:build !panel_tasks && !panel_media && !panel_vault && !panel_ops && !panel_studio

package web

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"nano/internal/store"
)

func TestNanoExtrasEndToEnd(t *testing.T) {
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

	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	loginBody, _ := json.Marshal(map[string]string{"password": "pw12345"})
	resp, err := client.Post(ts.URL+"/api/login", "application/json", bytes.NewReader(loginBody))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("login failed: %v", err)
	}
	ck := resp.Cookies()[0]
	resp.Body.Close()

	apiCall := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", ts.URL)
		req.AddCookie(ck)
		r, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		return r.StatusCode, m
	}

	// 1. Shortlink CRUD + public 302 redirect.
	code, _ := apiCall("POST", "/api/shortlinks", `{"code":"nano","url":"https://example.org/hello","note":"demo"}`)
	if code != 200 {
		t.Fatalf("create shortlink status=%d", code)
	}
	r302, err := client.Get(ts.URL + "/s/nano")
	if err != nil || r302.StatusCode != 302 || r302.Header.Get("Location") != "https://example.org/hello" {
		t.Fatalf("shortlink redirect failed: status=%d loc=%q err=%v", r302.StatusCode, r302.Header.Get("Location"), err)
	}
	r302.Body.Close()

	// 2. Markdown static site save + build + public serve.
	code, _ = apiCall("POST", "/api/site/post", `{"slug":"welcome","body":"# Nano Blog\n\nZero-copy **sendfile**!","build":true}`)
	if code != 200 {
		t.Fatalf("site post build status=%d", code)
	}
	rsite, err := client.Get(ts.URL + "/site/welcome.html")
	if err != nil || rsite.StatusCode != 200 {
		t.Fatalf("public site fetch failed: %v", err)
	}
	siteBytes, _ := io.ReadAll(rsite.Body)
	rsite.Body.Close()
	if !strings.Contains(string(siteBytes), "<strong>sendfile</strong>") {
		t.Fatalf("unexpected rendered site html: %s", string(siteBytes))
	}

	// 3. Encrypted burn-after-read paste.
	code, pm := apiCall("POST", "/api/pastes", `{"title":"Secret","content":"ONE-TIME-CODE-777","password":"open","burn_after_read":true,"ttl_sec":300}`)
	if code != 200 {
		t.Fatalf("create paste failed: %d %v", code, pm)
	}
	pid := pm["paste"].(map[string]any)["id"].(string)
	// Public POST with correct password reads & burns it.
	rp, err := client.Post(ts.URL+"/p/"+pid, "application/json", strings.NewReader(`{"password":"open"}`))
	if err != nil || rp.StatusCode != 200 {
		t.Fatalf("open paste failed: %v", err)
	}
	var opened map[string]any
	_ = json.NewDecoder(rp.Body).Decode(&opened)
	rp.Body.Close()
	if opened["content"] != "ONE-TIME-CODE-777" || opened["burned"] != true {
		t.Fatalf("unexpected paste read: %+v", opened)
	}
	// Second open must 404.
	rp2, _ := client.Post(ts.URL+"/p/"+pid, "application/json", strings.NewReader(`{"password":"open"}`))
	rp2.Body.Close()
	if rp2.StatusCode != 404 {
		t.Fatalf("expected 404 after burn, got %d", rp2.StatusCode)
	}

	// 4. Webhook hub with GitHub HMAC verification.
	code, hm := apiCall("POST", "/api/hooks", `{"name":"Deploy","action":"notify","secret":"whsec123"}`)
	if code != 200 {
		t.Fatalf("create hook failed: %d", code)
	}
	hid := hm["hook"].(map[string]any)["id"].(string)
	payload := []byte(`{"message":"build passed"}`)
	mac := hmac.New(sha256.New, []byte("whsec123"))
	mac.Write(payload)
	req, _ := http.NewRequest("POST", ts.URL+"/hook/"+hid, bytes.NewReader(payload))
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	rh, err := client.Do(req)
	if err != nil || rh.StatusCode != 200 {
		t.Fatalf("webhook verify failed: status=%d err=%v", rh.StatusCode, err)
	}
	rh.Body.Close()

	// 5. External plugin save + sandboxed run.
	cmd := `echo "PLUG_$NANO_ARG_WHO"`
	if runtime.GOOS == "windows" {
		cmd = `echo PLUG_%NANO_ARG_WHO%`
	}
	code, _ = apiCall("POST", "/api/plugins", `{"id":"greet","name":"Greet","command":`+mustJSON(cmd)+`,"fields":[{"key":"WHO","label":"Who"}]}`)
	if code != 200 {
		t.Fatalf("save plugin failed: %d", code)
	}
	code, pr := apiCall("POST", "/api/plugins/greet/run", `{"args":{"WHO":"Nano"}}`)
	if code != 200 || !strings.Contains(pr["result"].(map[string]any)["output"].(string), "PLUG_Nano") {
		t.Fatalf("plugin run failed: %d %+v", code, pr)
	}

	// 6. Image optimizer endpoint (synthetic 64x64 JPEG -> resize max=32).
	im := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			im.Set(x, y, color.RGBA{uint8(x * 4), uint8(y * 4), 120, 255})
		}
	}
	var imgRaw bytes.Buffer
	_ = jpeg.Encode(&imgRaw, im, &jpeg.Options{Quality: 90})
	var mp bytes.Buffer
	mw := multipart.NewWriter(&mp)
	fw, _ := mw.CreateFormFile("file", "sample.jpg")
	_, _ = fw.Write(imgRaw.Bytes())
	_ = mw.WriteField("max", "32")
	_ = mw.WriteField("quality", "75")
	_ = mw.Close()
	ireq, _ := http.NewRequest("POST", ts.URL+"/api/img/process", &mp)
	ireq.Header.Set("Content-Type", mw.FormDataContentType())
	ireq.Header.Set("Origin", ts.URL)
	ireq.AddCookie(ck)
	iresp, err := client.Do(ireq)
	if err != nil || iresp.StatusCode != 200 {
		t.Fatalf("img process failed: status=%d err=%v", iresp.StatusCode, err)
	}
	var imRes map[string]any
	_ = json.NewDecoder(iresp.Body).Decode(&imRes)
	iresp.Body.Close()
	if !strings.HasPrefix(imRes["data_url"].(string), "data:image/jpeg;base64,") {
		t.Fatalf("unexpected img data_url: %+v", imRes)
	}

	// 7. rtun keygen + status + wake refresh + RSS overview.
	if code, _ := apiCall("POST", "/api/rtun/keygen", `{}`); code != 200 {
		t.Fatalf("rtun keygen failed: %d", code)
	}
	if code, rs := apiCall("GET", "/api/rtun/status", ""); code != 200 || rs["configured"] != true {
		t.Fatalf("rtun status failed: %d %+v", code, rs)
	}
	if code, _ := apiCall("POST", "/api/wake/refresh", `{}`); code != 200 {
		t.Fatalf("wake refresh failed: %d", code)
	}
	if code, _ := apiCall("GET", "/api/rss", ""); code != 200 {
		t.Fatalf("rss overview failed: %d", code)
	}
}

func mustJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
