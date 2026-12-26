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
	// Expect 4K VP9 first, 4K AV1 second, 1080p H.264 third.
	if len(muxIDs) != 3 || muxIDs[0] != "mux:313" || muxIDs[1] != "mux:401" || muxIDs[2] != "mux:137" {
		t.Fatalf("unexpected mux options order: %v", muxIDs)
	}
}
