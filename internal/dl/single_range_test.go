package dl

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestYouTubeSingleStreamSendsBoundedClosedRange locks in the 1 MiB closed-range strategy
// required by Google's ANDROID 20.x googlevideo URLs (open-ended Range / bare GET / >1 MiB
// windows all answer 403).
func TestYouTubeSingleStreamSendsBoundedClosedRange(t *testing.T) {
	fullData := bytes.Repeat([]byte("YT-AUDIO-140!"), 8192) // ~106 KiB
	var mu sync.Mutex
	var seenRanges []string

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			resp := map[string]any{
				"playabilityStatus": map[string]any{"status": "OK"},
				"videoDetails": map[string]any{
					"videoId": "dQw4w9WgXcQ", "title": "mock", "author": "u", "lengthSeconds": "200",
				},
				"streamingData": map[string]any{
					"adaptiveFormats": []map[string]any{
						{
							"itag": 140, "url": srv.URL + "/aud.m4a", "mimeType": `audio/mp4; codecs="mp4a.40.2"`,
							"bitrate": 128000, "contentLength": strconv.Itoa(len(fullData)),
						},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/aud.m4a":
			rng := r.Header.Get("Range")
			mu.Lock()
			seenRanges = append(seenRanges, rng)
			mu.Unlock()
			w.Header().Set("Content-Type", "audio/mp4")
			// Mimic Google ANDROID 20.x: bare GET, open-ended Range, and >1 MiB windows -> 403.
			if rng == "" || strings.HasSuffix(rng, "-") {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			spec := strings.TrimPrefix(rng, "bytes=")
			parts := strings.SplitN(spec, "-", 2)
			start, _ := strconv.Atoi(parts[0])
			end, _ := strconv.Atoi(parts[1])
			if start < 0 || start >= len(fullData) || end-start+1 > 1<<20 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if end >= len(fullData) {
				end = len(fullData) - 1
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(fullData)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(fullData[start : end+1])
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	ctx := context.Background()
	const ytURL = "https://www.youtube.com/watch?v=dQw4w9WgXcQ"

	// 1. Empty client Range -> upstream gets bytes=0-, downstream gets normalized 200 with full body.
	sp, err := s.OpenStream(ctx, ytURL, "aonly:140", "")
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if sp.StatusCode != http.StatusOK || sp.ContentRange != "" || sp.ContentLength != int64(len(fullData)) {
		sp.Close()
		t.Fatalf("unexpected normalized StreamPlan: status=%d cr=%q clen=%d", sp.StatusCode, sp.ContentRange, sp.ContentLength)
	}
	var got bytes.Buffer
	if _, err := sp.Stream(ctx, &got); err != nil {
		t.Fatalf("sp.Stream: %v", err)
	}
	sp.Close()
	if !bytes.Equal(got.Bytes(), fullData) {
		t.Fatalf("body mismatch: got %d bytes want %d", got.Len(), len(fullData))
	}

	// 2. Explicit client Range -> passthrough 206 + Content-Range.
	sp2, err := s.OpenStream(ctx, ytURL, "aonly:140", "bytes=1024-")
	if err != nil {
		t.Fatalf("OpenStream range: %v", err)
	}
	defer sp2.Close()
	if sp2.StatusCode != http.StatusPartialContent || sp2.ContentRange == "" {
		t.Fatalf("expected 206 with Content-Range, got status=%d cr=%q", sp2.StatusCode, sp2.ContentRange)
	}
	b2, err := io.ReadAll(sp2.body)
	if err != nil || !bytes.Equal(b2, fullData[1024:]) {
		t.Fatalf("range body mismatch: n=%d err=%v", len(b2), err)
	}

	// 3. SaveToFile without resume must also send Range upstream and write exact bytes.
	destDir := t.TempDir()
	out, err := s.SaveToFile(ctx, ytURL, "aonly:140", destDir, "", 1, nil)
	if err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	gotFile, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(gotFile, fullData) {
		t.Fatalf("saved file mismatch: n=%d err=%v", len(gotFile), err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenRanges) < 3 || seenRanges[0] != "bytes=0-1048575" ||
		!strings.HasPrefix(seenRanges[1], "bytes=1024-") || seenRanges[2] != "bytes=0-1048575" {
		t.Fatalf("unexpected upstream Range sequence: %v", seenRanges)
	}
}

func TestSaveToFileStallWatchdogRecovers(t *testing.T) {
	oldTimeout := saveStallTimeout
	saveStallTimeout = 300 * time.Millisecond
	defer func() { saveStallTimeout = oldTimeout }()

	full := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	prefixLen := 4096
	var hungOnce atomic.Bool
	var totalGets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			return
		}
		totalGets.Add(1)
		rng := r.Header.Get("Range")
		if rng == "" && hungOnce.CompareAndSwap(false, true) {
			// Send a small prefix then hang the connection open (trickle/stalled upstream).
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(full[:prefixLen])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			<-r.Context().Done()
			return
		}
		start := 0
		if rng != "" {
			if _, err := fmt.Sscanf(rng, "bytes=%d-", &start); err != nil || start < 0 || start >= len(full) {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
		}
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(full)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(full)-1, len(full)))
		w.Header().Set("Content-Length", strconv.Itoa(len(full)-start))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(full[start:])
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{} })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var logsMu sync.Mutex
	var logs strings.Builder
	start := time.Now()
	out, err := s.SaveToFile(ctx, srv.URL+"/stall.bin", "http", t.TempDir(), "", 1, func(f string, a ...any) {
		logsMu.Lock()
		logs.WriteString(fmt.Sprintf(f, a...))
		logsMu.Unlock()
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("SaveToFile failed to recover from stall: %v\n%s", err, logs.String())
	}
	if elapsed > 8*time.Second {
		t.Fatalf("stall recovery took too long: %s", elapsed)
	}
	got, err := os.ReadFile(out)
	if err != nil || !bytes.Equal(got, full) {
		t.Fatalf("resumed content mismatch: n=%d err=%v", len(got), err)
	}
	if totalGets.Load() < 2 {
		t.Fatalf("expected reconnect attempt, got %d requests", totalGets.Load())
	}
	logsMu.Lock()
	defer logsMu.Unlock()
	if !strings.Contains(logs.String(), "无数据到达") {
		t.Fatalf("expected stall watchdog log entry, got: %s", logs.String())
	}
}

func TestParseHTTPByteRangeAndClosedWindow(t *testing.T) {
	st, en, ok, bad := parseHTTPByteRange("bytes=10-29", 100)
	if !ok || bad || st != 10 || en != 29 {
		t.Fatalf("closed range got (%d,%d,%v,%v)", st, en, ok, bad)
	}
	st, en, ok, bad = parseHTTPByteRange("bytes=-20", 100)
	if !ok || bad || st != 80 || en != 99 {
		t.Fatalf("suffix range got (%d,%d,%v,%v)", st, en, ok, bad)
	}
	st, en, ok, bad = parseHTTPByteRange("bytes=150-", 100)
	if ok || !bad {
		t.Fatalf("out-of-range should be unsatisfiable: (%d,%d,%v,%v)", st, en, ok, bad)
	}
	// Verify YouTube closed-range response honours end offset instead of returning full tail.
	full := bytes.Repeat([]byte("0123456789"), 20) // 200 B
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			resp := map[string]any{
				"playabilityStatus": map[string]any{"status": "OK"},
				"videoDetails":      map[string]any{"videoId": "dQw4w9WgXcQ", "title": "rng", "author": "u", "lengthSeconds": "10"},
				"streamingData": map[string]any{
					"formats": []map[string]any{
						{"itag": 18, "url": srv.URL + "/p.mp4", "mimeType": `video/mp4; codecs="avc1.42001E"`, "qualityLabel": "360p", "height": 360, "contentLength": strconv.Itoa(len(full))},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/p.mp4":
			rangeHandler(full)(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	sp, err := s.OpenStream(context.Background(), "https://www.youtube.com/watch?v=dQw4w9WgXcQ", "prog:18", "bytes=10-29")
	if err != nil {
		t.Fatalf("OpenStream closed range: %v", err)
	}
	if sp.StatusCode != 206 || sp.ContentLength != 20 || sp.ContentRange != "bytes 10-29/200" {
		sp.Close()
		t.Fatalf("bad closed range plan: status=%d len=%d cr=%q", sp.StatusCode, sp.ContentLength, sp.ContentRange)
	}
	var got bytes.Buffer
	if _, err := sp.Stream(context.Background(), &got); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if !bytes.Equal(got.Bytes(), full[10:30]) {
		t.Fatalf("got %q want %q", got.Bytes(), full[10:30])
	}
	sp416, err := s.OpenStream(context.Background(), "https://www.youtube.com/watch?v=dQw4w9WgXcQ", "prog:18", "bytes=500-")
	if err != nil || sp416.StatusCode != 416 || sp416.ContentRange != "bytes */200" {
		t.Fatalf("expected 416, got err=%v status=%d cr=%q", err, sp416.StatusCode, sp416.ContentRange)
	}
}

func TestYouTubeExposes4KVP9AndAV1(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{
			"playabilityStatus": map[string]any{"status": "OK"},
			"videoDetails":      map[string]any{"videoId": "1u921CXaVI4", "title": "4K test", "author": "ch", "lengthSeconds": "100"},
			"streamingData": map[string]any{
				"adaptiveFormats": []map[string]any{
					{"itag": 401, "url": srv.URL + "/v4k_av1", "mimeType": `video/mp4; codecs="av01.0.12M.08"`, "qualityLabel": "2160p", "height": 2160, "fps": 30, "bitrate": 8000000, "contentLength": "100000"},
					{"itag": 313, "url": srv.URL + "/v4k_vp9", "mimeType": `video/mp4; codecs="vp09.00.50.08"`, "qualityLabel": "2160p", "height": 2160, "fps": 30, "bitrate": 9000000, "contentLength": "120000"},
					{"itag": 137, "url": srv.URL + "/v1080_avc", "mimeType": `video/mp4; codecs="avc1.640028"`, "qualityLabel": "1080p", "height": 1080, "fps": 30, "bitrate": 3000000, "contentLength": "40000"},
					{"itag": 140, "url": srv.URL + "/a140", "mimeType": `audio/mp4; codecs="mp4a.40.2"`, "bitrate": 128000, "contentLength": "10000"},
				},
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	info, err := s.Parse(context.Background(), "https://www.youtube.com/watch?v=1u921CXaVI4")
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	var muxIDs []string
	for _, o := range info.Options {
		if o.Kind == "mux" {
			muxIDs = append(muxIDs, o.ID)
		}
	}
	// Expect universally playable H.264 first (1080p), followed by high-efficiency 4K VP9 then 4K AV1,
	// so users clicking the top HD option never hit audio-only playback on stock system players.
	if len(muxIDs) != 3 || muxIDs[0] != "mux:137" || muxIDs[1] != "mux:313" || muxIDs[2] != "mux:401" {
		t.Fatalf("unexpected mux options order: %v", muxIDs)
	}
	// All mux options should appear before vonly options (no interleaving silent streams).
	lastMux, firstVonly := -1, len(info.Options)
	for i, o := range info.Options {
		if o.Kind == "mux" {
			lastMux = i
		}
		if o.Kind == "vonly" && i < firstVonly {
			firstVonly = i
		}
	}
	if lastMux >= firstVonly {
		t.Fatalf("expected all mux options before vonly: lastMux=%d firstVonly=%d", lastMux, firstVonly)
	}
}

func TestOpenStreamMuxPreflightAndAudioMirrorFallback(t *testing.T) {
	vData := synthFMP4('V', 2, 500, 4096)
	aData := synthFMP4('A', 2, 500, 2048)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`))
		case "/x/web-interface/view":
			_, _ = w.Write([]byte(`{"code":0,"data":{"bvid":"BV1test12345","aid":1,"cid":2,"title":"MirrorTest","duration":2,"owner":{"name":"up"}}}`))
		case "/x/player/playurl":
			if r.URL.Query().Get("fnval") == "1" {
				_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
				return
			}
			_, _ = w.Write([]byte(`{"code":0,"data":{"dash":{"video":[{"id":80,"baseUrl":"` + srv.URL + `/v_bad","backupUrl":["` + srv.URL + `/v_ok"],"codecs":"avc1.640028","bandwidth":500000}],"audio":[{"id":30280,"baseUrl":"` + srv.URL + `/a_bad","backupUrl":["` + srv.URL + `/a_ok"],"codecs":"mp4a.40.2","bandwidth":128000}]}}}`))
		case "/v_bad", "/a_bad":
			w.WriteHeader(http.StatusForbidden)
		case "/v_ok":
			rangeHandler(vData)(w, r)
		case "/a_ok":
			rangeHandler(aData)(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	sp, err := s.OpenStream(context.Background(), "https://www.bilibili.com/video/BV1test12345", "mux:80:avc1", "")
	if err != nil {
		t.Fatalf("OpenStream should fall back across both video and audio mirrors: %v", err)
	}
	defer sp.Close()
	var buf bytes.Buffer
	n, err := sp.Stream(context.Background(), &buf)
	if err != nil || n == 0 || !bytes.Contains(buf.Bytes()[:64], []byte("ftyp")) {
		t.Fatalf("mux stream after mirror fallback failed: n=%d err=%v", n, err)
	}
}

func TestOpenStreamMuxPreflightFailsBefore200(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			resp := map[string]any{
				"playabilityStatus": map[string]any{"status": "OK"},
				"videoDetails":      map[string]any{"videoId": "dQw4w9WgXcQ", "title": "fail", "author": "u", "lengthSeconds": "10"},
				"streamingData": map[string]any{
					"adaptiveFormats": []map[string]any{
						{"itag": 137, "url": srv.URL + "/v403", "mimeType": `video/mp4; codecs="avc1.640028"`, "qualityLabel": "1080p", "height": 1080, "bitrate": 1000000, "contentLength": "10000"},
						{"itag": 140, "url": srv.URL + "/a403", "mimeType": `audio/mp4; codecs="mp4a.40.2"`, "bitrate": 128000, "contentLength": "5000"},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	if _, err := s.OpenStream(context.Background(), "https://www.youtube.com/watch?v=dQw4w9WgXcQ", "mux:137", ""); err == nil {
		t.Fatal("expected OpenStream preflight error when upstream returns 403, got nil")
	}
}

func TestYouTubeQuotaProbeTailAndCookie(t *testing.T) {
	var gotCookie, gotRange string
	var statusToReturn atomic.Int32
	statusToReturn.Store(http.StatusPartialContent)
	const totalLen = int64(4_334_917) // 4.33 MiB (like 9RB3PYN8Vkg 480p < 5 MiB)
	wantStart := totalLen - 65536
	wantRange := fmt.Sprintf("bytes=%d-%d", wantStart, totalLen-1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotRange = r.Header.Get("Range")
		if statusToReturn.Load() == http.StatusForbidden {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if gotCookie == "SID=ok" && gotRange == wantRange {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", wantStart, totalLen-1, totalLen))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("ok"))
			return
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{YouTubeCookie: "SID=ok"} })
	if !s.probeYouTubeQuota(context.Background(), srv.Client(), srv.URL+"/v", totalLen, ytProfiles[0]) {
		t.Fatalf("probeYouTubeQuota should succeed when tail 64KiB returns 206 (gotCookie=%q gotRange=%q)", gotCookie, gotRange)
	}
	if gotCookie != "SID=ok" || gotRange != wantRange {
		t.Fatalf("cookie=%q range=%q want SID=ok, %s", gotCookie, gotRange, wantRange)
	}

	// Simulate Google's ~60s GVS cutoff returning 403 on the tail of a 4.33 MiB stream.
	statusToReturn.Store(http.StatusForbidden)
	if s.probeYouTubeQuota(context.Background(), srv.Client(), srv.URL+"/v", totalLen, ytProfiles[0]) {
		t.Fatal("probeYouTubeQuota should return false when tail 64KiB answers 403")
	}

	// Tiny (<256 KiB) streams skip the tail probe and always pass.
	if !s.probeYouTubeQuota(context.Background(), srv.Client(), srv.URL+"/v", 128<<10, ytProfiles[0]) {
		t.Fatal("probeYouTubeQuota should skip tiny streams")
	}
}

func TestYouTubeSAPISIDHashAndPoToken(t *testing.T) {
	hdr := ytSAPISIDHash("SID=abc; SAPISID=mysecret; __Secure-1PAPISID=p1; __Secure-3PAPISID=p3", "https://www.youtube.com", 1700000000)
	if !strings.Contains(hdr, "SAPISIDHASH 1700000000_") ||
		!strings.Contains(hdr, "SAPISID1PHASH 1700000000_") ||
		!strings.Contains(hdr, "SAPISID3PHASH 1700000000_") {
		t.Fatalf("unexpected SAPISIDHASH header: %q", hdr)
	}
	if empty := ytSAPISIDHash("SID=only", "https://www.youtube.com", 1700000000); empty != "" {
		t.Fatalf("expected empty auth without SAPISID cookies, got %q", empty)
	}

	u1 := attachYouTubePoToken("https://rr1.googlevideo.com/videoplayback?itag=137&ip=::1", "tok+1/2=")
	if !strings.HasSuffix(u1, "&pot=tok%2B1%2F2%3D") {
		t.Fatalf("unexpected pot URL: %q", u1)
	}
	if u2 := attachYouTubePoToken(u1, "other"); u2 != u1 {
		t.Fatalf("should not duplicate pot param: %q", u2)
	}
	if u3 := attachYouTubePoToken("https://example.com/clip.mp4", "tok"); u3 != "https://example.com/clip.mp4" {
		t.Fatalf("should not modify non-videoplayback URL: %q", u3)
	}
}

func TestYouTubeFallbackToIOSAndAuthHeaders(t *testing.T) {
	var seenClients []string
	var gotAuth, gotOrigin, gotBodyPoToken string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqBody struct {
			Context struct {
				Client struct {
					ClientName string `json:"clientName"`
					DeviceMake string `json:"deviceMake"`
				} `json:"client"`
			} `json:"context"`
			SID struct {
				PoToken string `json:"poToken"`
			} `json:"serviceIntegrityDimensions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&reqBody)
		seenClients = append(seenClients, reqBody.Context.Client.ClientName)
		gotAuth = r.Header.Get("Authorization")
		gotOrigin = r.Header.Get("Origin")
		gotBodyPoToken = reqBody.SID.PoToken

		if reqBody.Context.Client.ClientName == "ANDROID" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"playabilityStatus": map[string]any{"status": "LOGIN_REQUIRED", "reason": "Sign in to confirm you're not a bot"},
			})
			return
		}
		if reqBody.Context.Client.ClientName == "IOS" && reqBody.Context.Client.DeviceMake != "Apple" {
			t.Errorf("IOS profile missing deviceMake=Apple")
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"playabilityStatus": map[string]any{"status": "OK"},
			"videoDetails":      map[string]any{"videoId": "9RB3PYN8Vkg", "title": "Love is Blind", "author": "jinseoblue", "lengthSeconds": "97"},
			"streamingData": map[string]any{
				"adaptiveFormats": []map[string]any{
					{"itag": 137, "url": srv.URL + "/videoplayback?itag=137", "mimeType": `video/mp4; codecs="avc1.640028"`, "qualityLabel": "1080p", "height": 1080, "fps": 30, "bitrate": 1500000, "contentLength": "19193665"},
					{"itag": 140, "url": srv.URL + "/videoplayback?itag=140", "mimeType": `audio/mp4; codecs="mp4a.40.2"`, "bitrate": 128000, "contentLength": "1577497"},
				},
			},
		})
	}))
	defer srv.Close()

	s := NewService(func() Config {
		return Config{
			APIBase:        srv.URL,
			YouTubeCookie:  "SAPISID=testsecret; SID=123",
			YouTubePoToken: "MyGvsPoToken123",
		}
	})
	info, err := s.Parse(context.Background(), "https://www.youtube.com/watch?v=9RB3PYN8Vkg")
	if err != nil {
		t.Fatalf("Parse should fall back from ANDROID to IOS: %v (clients=%v)", err, seenClients)
	}
	if !strings.HasPrefix(gotAuth, "SAPISIDHASH ") || gotOrigin != "https://www.youtube.com" {
		t.Fatalf("missing SAPISIDHASH or Origin header: auth=%q origin=%q", gotAuth, gotOrigin)
	}
	if gotBodyPoToken != "MyGvsPoToken123" {
		t.Fatalf("missing body poToken: %q", gotBodyPoToken)
	}
	plan := info.plans["mux:137"]
	if len(plan.videoURLs) == 0 || !strings.Contains(plan.videoURLs[0], "&pot=MyGvsPoToken123") {
		t.Fatalf("expected &pot= on videoplayback URL, got %v", plan.videoURLs)
	}
	if len(plan.audioURLs) == 0 || !strings.Contains(plan.audioURLs[0], "&pot=MyGvsPoToken123") {
		t.Fatalf("expected &pot= on audio videoplayback URL, got %v", plan.audioURLs)
	}
	// ClearCache must drop cached entry.
	s.ClearCache()
	if s.cacheGet("youtube", "9RB3PYN8Vkg", "https://www.youtube.com/watch?v=9RB3PYN8Vkg") != nil {
		t.Fatal("ClearCache did not evict cached entry")
	}
}
