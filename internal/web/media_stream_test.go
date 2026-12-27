//go:build !panel_tasks && !panel_tools && !panel_vault && !panel_ops && !panel_studio

package web

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"nano/internal/dl"
	"nano/internal/store"
)

func testWrapMP4(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func synthTestFMP4(prefix byte, frags, payloadSize int) []byte {
	var out []byte
	ftyp := make([]byte, 16)
	copy(ftyp[0:4], "iso6")
	binary.BigEndian.PutUint32(ftyp[4:8], 1)
	copy(ftyp[8:12], "iso6")
	copy(ftyp[12:16], "mp41")
	out = append(out, testWrapMP4("ftyp", ftyp)...)

	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:16], 1000)
	binary.BigEndian.PutUint32(mvhd[96:100], 2)
	tkhd := make([]byte, 84)
	tkhd[3] = 3
	binary.BigEndian.PutUint32(tkhd[12:16], 1)
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:16], 1000)
	trak := testWrapMP4("trak", append(testWrapMP4("tkhd", tkhd), testWrapMP4("mdia", testWrapMP4("mdhd", mdhd))...))
	trex := make([]byte, 24)
	binary.BigEndian.PutUint32(trex[4:8], 1)
	mvex := testWrapMP4("mvex", testWrapMP4("trex", trex))
	moovBody := append(testWrapMP4("mvhd", mvhd), trak...)
	moovBody = append(moovBody, mvex...)
	out = append(out, testWrapMP4("moov", moovBody)...)

	for i := 0; i < frags; i++ {
		mfhd := make([]byte, 8)
		binary.BigEndian.PutUint32(mfhd[4:8], uint32(i+1))
		tfhd := make([]byte, 12)
		tfhd[1], tfhd[3] = 0x02, 0x08
		binary.BigEndian.PutUint32(tfhd[4:8], 1)
		binary.BigEndian.PutUint32(tfhd[8:12], 500)
		tfdt := make([]byte, 12)
		tfdt[0] = 1
		binary.BigEndian.PutUint64(tfdt[4:12], uint64(i*500))
		trun := make([]byte, 16)
		trun[2], trun[3] = 0x01, 0x01
		binary.BigEndian.PutUint32(trun[4:8], 1)
		binary.BigEndian.PutUint32(trun[12:16], 500)
		trafBody := append(testWrapMP4("tfhd", tfhd), testWrapMP4("tfdt", tfdt)...)
		trunBox := testWrapMP4("trun", trun)
		trafBody = append(trafBody, trunBox...)
		traf := testWrapMP4("traf", trafBody)
		moof := testWrapMP4("moof", append(testWrapMP4("mfhd", mfhd), traf...))
		// Patch trun data_offset to len(moof)+8.
		trunDataOffPos := len(moof) - 8
		binary.BigEndian.PutUint32(moof[trunDataOffPos:trunDataOffPos+4], uint32(len(moof)+8))
		out = append(out, moof...)
		out = append(out, testWrapMP4("mdat", bytes.Repeat([]byte{prefix}, payloadSize))...)
	}
	return out
}

// TestHandleDLStreamPreflight502AndMidStreamAbort verifies two critical safeguards:
// 1. Upstream init failure returns HTTP 502 instead of HTTP 200 with a 0-byte .mp4 download.
// 2. Mid-stream upstream failure (e.g. YouTube 5 MiB 403 quota) aborts the HTTP chunked response
//    instead of sending a clean chunked EOF (0\r\n\r\n) that makes browsers save a broken file.
func TestHandleDLStreamPreflight502AndMidStreamAbort(t *testing.T) {
	// Video stream > 1 MiB so the 2nd closed-range chunk crosses 1 MiB and triggers 403.
	vData := synthTestFMP4('V', 6, 300*1024)
	aData := synthTestFMP4('A', 6, 32*1024)

	var up *httptest.Server
	up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			resp := map[string]any{
				"playabilityStatus": map[string]any{"status": "OK"},
				"videoDetails":      map[string]any{"videoId": "dQw4w9WgXcQ", "title": "AbortTest", "author": "u", "lengthSeconds": "3"},
				"streamingData": map[string]any{
					"adaptiveFormats": []map[string]any{
						{"itag": 137, "url": up.URL + "/v_cut", "mimeType": `video/mp4; codecs="avc1.640028"`, "qualityLabel": "1080p", "height": 1080, "bitrate": 1000000, "contentLength": strconv.Itoa(len(vData))},
						{"itag": 136, "url": up.URL + "/v_403", "mimeType": `video/mp4; codecs="avc1.4d401f"`, "qualityLabel": "720p", "height": 720, "bitrate": 500000, "contentLength": "10000"},
						{"itag": 140, "url": up.URL + "/a_ok", "mimeType": `audio/mp4; codecs="mp4a.40.2"`, "bitrate": 128000, "contentLength": strconv.Itoa(len(aData))},
					},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/v_403":
			w.WriteHeader(http.StatusForbidden)
		case "/v_cut", "/a_ok":
			data := aData
			cutAt := -1
			if r.URL.Path == "/v_cut" {
				data = vData
				cutAt = 1 << 20 // simulate Google 403 quota past the first 1 MiB chunk
			}
			rng := strings.TrimPrefix(r.Header.Get("Range"), "bytes=")
			parts := strings.SplitN(rng, "-", 2)
			start, _ := strconv.Atoi(parts[0])
			end, _ := strconv.Atoi(parts[1])
			if cutAt > 0 && start >= cutAt {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if end >= len(data) {
				end = len(data) - 1
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
			w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(data[start : end+1])
		default:
			http.NotFound(w, r)
		}
	}))
	defer up.Close()

	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dlSvc := dl.NewService(func() dl.Config { return dl.Config{APIBase: up.URL} })
	srv, _, err := NewServer(st, "127.0.0.1:0", "test-admin-pass-123")
	if err != nil {
		t.Fatal(err)
	}
	srv.SetDL(dlSvc)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	client, ck := loginClient(t, ts)
	ytURL := url.QueryEscape("https://www.youtube.com/watch?v=dQw4w9WgXcQ")

	// 1. Upstream init 403 -> must return HTTP 502 (not 200 with 0-byte attachment).
	req1, _ := http.NewRequest("GET", ts.URL+"/api/dl/stream?url="+ytURL+"&id=mux:136", nil)
	req1.AddCookie(ck)
	resp1, err := client.Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on init 403, got %d body=%q", resp1.StatusCode, string(body1))
	}

	// 2. Mid-stream 403 past 1 MiB -> must abort chunked transfer so client gets an error.
	req2, _ := http.NewRequest("GET", ts.URL+"/api/dl/stream?url="+ytURL+"&id=mux:137", nil)
	req2.AddCookie(ck)
	resp2, err := client.Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 when init succeeds, got %d", resp2.StatusCode)
	}
	got, rerr := io.ReadAll(resp2.Body)
	if rerr == nil {
		t.Fatalf("expected aborted chunked transfer error on mid-stream 403, got clean EOF after %d bytes", len(got))
	}
}
