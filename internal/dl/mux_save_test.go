package dl

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"nano/internal/mp4"
)

// TestSaveToFileMuxWritesMergedMP4 verifies that background download of a "mux" option
// (the default for Bilibili/YouTube in the panel) writes the live-merged fMP4 to disk
// instead of dereferencing the nil single-stream body.
func TestSaveToFileMuxWritesMergedMP4(t *testing.T) {
	v137 := synthFMP4('V', 3, 500, 32*1024)
	a140 := synthFMP4('A', 4, 375, 8*1024)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/youtubei/v1/player":
			w.Write([]byte(`{"playabilityStatus":{"status":"OK"},"videoDetails":{"videoId":"dQw4w9WgXcQ","title":"Mux Save Test","author":"Creator","lengthSeconds":"30","thumbnail":{"thumbnails":[{"url":"https://i.ytimg.com/vi/x/1.jpg"}]}},"streamingData":{"formats":[],"adaptiveFormats":[` +
				`{"itag":137,"url":"` + srv.URL + `/yt/v137","mimeType":"video/mp4; codecs=\"avc1.640028\"","qualityLabel":"1080p","height":1080,"fps":30,"bitrate":800000,"contentLength":"` + fmt.Sprint(len(v137)) + `"},` +
				`{"itag":140,"url":"` + srv.URL + `/yt/a140","mimeType":"audio/mp4; codecs=\"mp4a.40.2\"","bitrate":129000,"contentLength":"` + fmt.Sprint(len(a140)) + `"}]}}}`))
		case "/yt/v137":
			rangeHandler(v137)(w, r)
		case "/yt/a140":
			rangeHandler(a140)(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	s := NewService(func() Config { return Config{APIBase: srv.URL} })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var logs []string
	path, err := s.SaveToFile(ctx, "https://www.youtube.com/watch?v=dQw4w9WgXcQ", "mux:137", t.TempDir(), "", 1, func(f string, a ...any) {
		logs = append(logs, fmt.Sprintf(f, a...))
	})
	if err != nil {
		t.Fatalf("SaveToFile mux failed: %v\nlogs: %s", err, strings.Join(logs, ""))
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	boxes, err := mp4.ParseBoxes(got)
	if err != nil || len(boxes) < 3 || boxes[0].Type != "ftyp" || boxes[1].Type != "moov" {
		t.Fatalf("saved mux output is not valid MP4: err=%v boxes=%d", err, len(boxes))
	}
	moofCount := 0
	for _, b := range boxes {
		if b.Type == "moof" {
			moofCount++
		}
	}
	if moofCount != 7 {
		t.Fatalf("expected 7 moof fragments in saved mux, got %d", moofCount)
	}
	if _, err := os.Stat(path + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part file still present after mux save")
	}
}

// TestMuxSaveWriterWatermarkAbort verifies the mux-to-disk writer aborts the stream as soon
// as the free-disk watermark is crossed, instead of filling the 1 GiB overlay.
func TestMuxSaveWriterWatermarkAbort(t *testing.T) {
	var buf strings.Builder
	now := time.Unix(1000, 0)
	mw := &muxSaveWriter{
		w:       &buf,
		dir:     ".",
		minFree: 128 << 20,
		freeFn:  func(string) (uint64, error) { return 64 << 20, nil },
		nowFn:   func() time.Time { return now },
		logf:    func(string, ...any) {},
		start:   now,
	}
	// First write initializes timers only.
	if _, err := mw.Write([]byte("abc")); err != nil {
		t.Fatalf("unexpected early error: %v", err)
	}
	now = now.Add(3 * time.Second)
	_, err := mw.Write([]byte("def"))
	if !errors.Is(err, errDiskWatermark) {
		t.Fatalf("expected errDiskWatermark after watermark breach, got %v", err)
	}
	if buf.String() != "abcdef" {
		t.Fatalf("unexpected written bytes %q", buf.String())
	}
}
