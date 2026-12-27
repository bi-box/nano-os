package dl

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nano/internal/core"
	"nano/internal/mp4"
)

func tBox(typ string, parts ...[]byte) []byte {
	n := 8
	for _, p := range parts {
		n += len(p)
	}
	out := make([]byte, n)
	binary.BigEndian.PutUint32(out[0:4], uint32(n))
	copy(out[4:8], typ)
	off := 8
	for _, p := range parts {
		copy(out[off:], p)
		off += len(p)
	}
	return out
}

func tU32(v uint32) []byte {
	b := make([]byte, 4)
	binary.BigEndian.PutUint32(b, v)
	return b
}

func tVF(v, f uint32) []byte {
	return []byte{byte(v), byte(f >> 16), byte(f >> 8), byte(f)}
}

func synthInit(timescale uint32) []byte {
	mvhd := make([]byte, 100)
	binary.BigEndian.PutUint32(mvhd[12:16], timescale)
	tkhd := make([]byte, 84)
	binary.BigEndian.PutUint32(tkhd[12:16], 1)
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:16], timescale)
	trak := tBox("trak", tBox("tkhd", tkhd), tBox("mdia", tBox("mdhd", mdhd)))
	trexP := make([]byte, 24)
	binary.BigEndian.PutUint32(trexP[4:8], 1)
	return tBox("moov", tBox("mvhd", mvhd), trak, tBox("mvex", tBox("trex", trexP)))
}

func synthFMP4(prefix byte, segs int, interval uint32, payloadBytes int) []byte {
	out := append([]byte(nil), tBox("ftyp", []byte("iso60000\x01iso6mp41"))...)
	out = append(out, synthInit(1000)...)
	for i := 0; i < segs; i++ {
		mfhd := tBox("mfhd", tVF(0, 0), tU32(uint32(i+1)))
		// tfhd flags: default-sample-duration (0x8) + default-base-is-moof (0x20000)
		tfhdP := append(tVF(0, 0x20008), tU32(1)...)
		tfhdP = append(tfhdP, tU32(interval)...)
		tfdtP := append(tVF(1, 0), make([]byte, 8)...)
		binary.BigEndian.PutUint64(tfdtP[4:12], uint64(i)*uint64(interval))
		trunP := append(tVF(0, 0x101), tU32(1)...) // sample_count=1
		// placeholder data-offset -> offset from moof start to mdat payload = len(moof)+8
		// compute moof size with placeholder:
		trunTmp := tBox("trun", trunP, tU32(interval))
		tfhdTmp := tBox("tfhd", tfhdP)
		tfdtTmp := tBox("tfdt", tfdtP)
		moofTmp := tBox("moof", mfhd, tBox("traf", tfhdTmp, tfdtTmp, trunTmp))
		trunP = append(trunP, tU32(uint32(len(moofTmp)+8))...)
		trunP = append(trunP, tU32(interval)...)
		moof := tBox("moof", mfhd, tBox("traf", tfhdTmp, tBox("tfdt", tfdtP), tBox("trun", trunP)))
		payload := bytes.Repeat([]byte{prefix}, payloadBytes)
		payload[0] = byte(i) // segment index in first byte
		out = append(out, moof...)
		out = append(out, tBox("mdat", payload)...)
	}
	return out
}

// rangeHandler serves full bytes or 206 partial content.
func rangeHandler(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			w.Write(data)
			return
		}
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		start, err1 := strconv.Atoi(parts[0])
		end := len(data) - 1
		if len(parts) == 2 && parts[1] != "" {
			end, _ = strconv.Atoi(parts[1])
		}
		if err1 != nil || start < 0 || start >= len(data) || end < start {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end >= len(data) {
			end = len(data) - 1
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(data[start : end+1])
	}
}

func TestDownloadEngineOfflineEndToEnd(t *testing.T) {
	imgKey := "7cd084941338484aae1ad9425b84077c"
	subKey := "4932caff0ff746eab6f01bf08b70ac45"
	rawKey := imgKey + subKey
	var mixB strings.Builder
	for _, idx := range wbiMixinTab {
		mixB.WriteByte(rawKey[idx])
	}
	mixin := mixB.String()[:32]

	v137 := synthFMP4('V', 3, 500, 128*1024)
	a140 := synthFMP4('A', 4, 375, 32*1024)
	progBlob := bytes.Repeat([]byte("0123456789abcdef"), 8192) // 128KB single stream

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			http.SetCookie(w, &http.Cookie{Name: "buvid3", Value: "mock-buvid-123", Path: "/"})
			w.Write([]byte("<html>ok</html>"))
		case "/x/web-interface/nav":
			w.Write([]byte(`{"code":0,"data":{"wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/` + imgKey + `.png","sub_url":"https://i0.hdslb.com/bfs/wbi/` + subKey + `.png"}}}`))
		case "/x/web-interface/view", "/x/player/playurl":
			if _, err := r.Cookie("buvid3"); err != nil {
				t.Errorf("missing buvid3 cookie")
			}
			q := r.URL.Query()
			gotRid := q.Get("w_rid")
			q.Del("w_rid")
			expect := md5.Sum([]byte(q.Encode() + mixin))
			if gotRid != hex.EncodeToString(expect[:]) {
				t.Errorf("bad WBI signature: got %s want %s", gotRid, hex.EncodeToString(expect[:]))
			}
			if r.URL.Path == "/x/web-interface/view" {
				w.Write([]byte(`{"code":0,"data":{"bvid":"BV1xx411c7mD","aid":12345,"cid":99887,"title":"测试:视频/标题","duration":120,"owner":{"name":"测试UP"},"pages":[{"cid":99887,"page":1,"duration":120}]}}`))
			} else if r.URL.Query().Get("fnval") != "1" {
				if r.URL.Query().Get("try_look") != "1" {
					t.Errorf("expected try_look=1 on Bilibili DASH playurl request")
				}
				w.Write([]byte(`{"code":0,"data":{"quality":64,"accept_quality":[80,64,16],"accept_description":["1080P 高清","720P 高清","360P 流畅"],"dash":{"video":[` +
					`{"id":64,"baseUrl":"` + srv.URL + `/bili/v64","codecs":"avc1.64001f","bandwidth":500000},` +
					`{"id":80,"baseUrl":"` + srv.URL + `/bili/v80","codecs":"avc1.640032","bandwidth":900000},` +
					`{"id":80,"baseUrl":"` + srv.URL + `/bili/v80_hevc","codecs":"hev1.1.6","bandwidth":600000}],` +
					`"audio":[{"id":30216,"baseUrl":"` + srv.URL + `/bili/a64k","codecs":"mp4a.40.2","bandwidth":64000},` +
					`{"id":30280,"baseUrl":"` + srv.URL + `/bili/a192k","codecs":"mp4a.40.2","bandwidth":192000},` +
					`{"id":30250,"baseUrl":"` + srv.URL + `/bili/aopus","codecs":"opus","bandwidth":150000}]}}}`))
			} else {
				w.Write([]byte(`{"code":0,"data":{"quality":64,"durl":[{"url":"` + srv.URL + `/bili/prog64.mp4","size":131072,"length":120000}]}}`))
			}
		case "/youtubei/v1/player":
			w.Write([]byte(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"dQw4w9WgXcQ","title":"YT Test Clip","author":"Creator","lengthSeconds":"213","thumbnail":{"thumbnails":[{"url":"https://i.ytimg.com/vi/x/1.jpg"}]}},"streamingData":{"expiresInSeconds":"21540","formats":[{"itag":18,"url":"` + srv.URL + `/bili/prog64.mp4","mimeType":"video/mp4","qualityLabel":"360p","height":360,"contentLength":"131072"}],"adaptiveFormats":[` +
				`{"itag":137,"url":"` + srv.URL + `/yt/v137","mimeType":"video/mp4; codecs=\"avc1.640028\"","qualityLabel":"1080p","height":1080,"fps":30,"bitrate":800000,"contentLength":"393216"},` +
				`{"itag":136,"url":"` + srv.URL + `/yt/v136","mimeType":"video/mp4; codecs=\"avc1.4d401f\"","qualityLabel":"720p","height":720,"fps":30,"bitrate":400000,"contentLength":"196608"},` +
				`{"itag":140,"url":"` + srv.URL + `/yt/a140","mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","bitrate":129000,"contentLength":"98304"}]}}}`))
		case "/bili/v64", "/yt/v136":
			rangeHandler(v137[:len(v137)/2])(w, r)
		case "/bili/v80", "/yt/v137":
			rangeHandler(v137)(w, r)
		case "/bili/a192k", "/yt/a140":
			rangeHandler(a140)(w, r)
		case "/bili/prog64.mp4":
			rangeHandler(progBlob)(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// 1. Bilibili parse from pasted share text.
	bi, err := s.Parse(ctx, "快看这个视频 分享自哔哩哔哩 https://www.bilibili.com/video/BV1xx411c7mD 超好笑")
	if err != nil {
		t.Fatalf("Bilibili parse failed: %v", err)
	}
	if bi.Site != "bilibili" || bi.ID != "BV1xx411c7mD" || bi.Uploader != "测试UP" {
		t.Fatalf("unexpected Bilibili metadata: %+v", bi)
	}
	// Find mux:80:avc1 and prog.
	var hasMux80, hasProg, hasHevc bool
	for _, o := range bi.Options {
		if o.ID == "mux:80:avc1" {
			hasMux80 = true
			if o.Quality != 80 {
				t.Fatal("quality mismatch")
			}
		}
		if o.Kind == "prog" {
			hasProg = true
		}
		if strings.Contains(o.Label, "HEVC") {
			hasHevc = true
		}
	}
	if !hasMux80 || !hasProg {
		t.Fatalf("missing expected options: hasMux80=%v hasProg=%v all=%+v", hasMux80, hasProg, bi.Options)
	}
	if hasHevc {
		t.Fatal("HEVC should not be offered in universal MP4 mux options")
	}

	// 2. YouTube parse + live mux stream verification.
	yi, err := s.Parse(ctx, "https://www.youtube.com/watch?v=dQw4w9WgXcQ")
	if err != nil {
		t.Fatalf("YouTube parse failed: %v", err)
	}
	if yi.Title != "YT Test Clip" {
		t.Fatalf("wrong YT title: %s", yi.Title)
	}
	var out bytes.Buffer
	sp, err := s.OpenStream(ctx, "https://www.youtube.com/watch?v=dQw4w9WgXcQ", "mux:137", "")
	if err != nil {
		t.Fatalf("OpenStream mux failed: %v", err)
	}
	written, err := sp.Stream(ctx, &out)
	if err != nil {
		t.Fatalf("mux stream failed: %v", err)
	}
	if int64(out.Len()) != written || out.Len() == 0 {
		t.Fatalf("stream wrote nothing or mismatched count")
	}
	boxes, err := mp4.ParseBoxes(out.Bytes())
	if err != nil || boxes[0].Type != "ftyp" || boxes[1].Type != "moov" {
		t.Fatalf("mux output invalid MP4: err=%v", err)
	}
	// Expect 3 video segments + 4 audio segments = 7 moof boxes.
	moofCount := 0
	for _, b := range boxes {
		if b.Type == "moof" {
			moofCount++
		}
	}
	if moofCount != 7 {
		t.Fatalf("expected 7 moof fragments in merged output, got %d", moofCount)
	}

	// 3. SaveToFile with resume: pre-populate 64KB .part of progBlob, verify Range resume produces identical full file.
	dir := t.TempDir()
	resumeBlobLen := len(progBlob) / 2
	// Name returned uses plan.filename when filename arg is "":
	// Compute expected part path from plan directly (same package):
	partName := bi.plans["prog"].filename
	partPath := filepath.Join(dir, partName+".part")
	if err := os.WriteFile(partPath, progBlob[:resumeBlobLen], 0o644); err != nil {
		t.Fatal(err)
	}
	finalPath, err := s.SaveToFile(ctx, "https://www.bilibili.com/video/BV1xx411c7mD", "prog", dir, "", 1, nil)
	if err != nil {
		t.Fatalf("SaveToFile resume failed: %v", err)
	}
	got, err := os.ReadFile(finalPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, progBlob) {
		t.Fatalf("resumed file content mismatch: len got=%d want=%d", len(got), len(progBlob))
	}
	if _, err := os.Stat(partPath); !os.IsNotExist(err) {
		t.Fatal(".part file not renamed away after completion")
	}

	// 4. Disk watermark refusal (compute threshold above real free space so Linux runners with >5 GiB free still trip it).
	freeB, err := core.DiskFree(dir)
	if err != nil {
		t.Fatalf("DiskFree: %v", err)
	}
	tooHighMB := int(freeB>>20) + 1024
	if tooHighMB < 5000 {
		tooHighMB = 5000
	}
	_, err = s.SaveToFile(ctx, "https://www.bilibili.com/video/BV1xx411c7mD", "prog", dir, "nomatch.mp4", tooHighMB, nil)
	if err == nil || !strings.Contains(err.Error(), "watermark") {
		t.Fatalf("expected watermark refusal (minFree=%d MiB, free=%d B), got %v", tooHighMB, freeB, err)
	}

}

// TestSaveToFileAutoResumeAfterMidStreamDrop verifies that a mid-stream upstream disconnect
// (unexpected EOF) is retried automatically with an HTTP Range resume inside one SaveToFile call.
func TestSaveToFileAutoResumeAfterMidStreamDrop(t *testing.T) {
	full := bytes.Repeat([]byte("NANO-ENGINE-RESUME!"), 2048) // 36 KiB
	half := len(full) / 2
	var mu sync.Mutex
	drops := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			return
		}
		if r.URL.Path != "/clip.bin" {
			http.NotFound(w, r)
			return
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			mu.Lock()
			drops++
			mu.Unlock()
			// Announce the full length, send half, then abruptly kill the connection.
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(full)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(full[:half])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		start := 0
		if _, err := fmt.Sscanf(rng, "bytes=%d-", &start); err != nil || start < 0 || start > len(full) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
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
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var logs []string
	gotPath, err := s.SaveToFile(ctx, srv.URL+"/clip.bin", "http", t.TempDir(), "", 1, func(f string, a ...any) {
		logs = append(logs, fmt.Sprintf(f, a...))
	})
	if err != nil {
		t.Fatalf("SaveToFile should recover from mid-stream drop, got error: %v\nlogs: %s", err, strings.Join(logs, ""))
	}
	got, err := os.ReadFile(gotPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, full) {
		t.Fatalf("resumed content mismatch: got %d bytes want %d", len(got), len(full))
	}
	mu.Lock()
	defer mu.Unlock()
	if drops != 1 {
		t.Fatalf("expected exactly 1 dropped initial attempt, got %d", drops)
	}
	if !strings.Contains(strings.Join(logs, ""), "断点续传") {
		t.Fatalf("expected resume log entry, got: %s", strings.Join(logs, ""))
	}
}
