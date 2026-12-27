package mp4

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// closedRangeOnlyServer mimics Bilibili overseas CDN mirrors: plain GET and open-ended
// "bytes=0-" get 403, only finite closed ranges are served (206).
func closedRangeOnlyServer(data []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rng := r.Header.Get("Range")
		if !strings.HasPrefix(rng, "bytes=") {
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte("Access Denied"))
			return
		}
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			w.WriteHeader(http.StatusForbidden) // open-ended range rejected
			return
		}
		start, _ := strconv.Atoi(parts[0])
		end, _ := strconv.Atoi(parts[1])
		if start < 0 || start >= len(data) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end >= len(data) {
			end = len(data) - 1
		}
		w.Header().Set("Content-Range", "bytes "+strconv.Itoa(start)+"-"+strconv.Itoa(end)+"/"+strconv.Itoa(len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(data[start : end+1])
	}
}

func TestRangeReaderClosedRangeOnlyServer(t *testing.T) {
	// 10 KiB payload with a non-power-of-two chunk size 3 KiB to exercise partial final chunks.
	data := make([]byte, 10*1024+123)
	for i := range data {
		data[i] = byte(i*7 + 3)
	}
	srv := httptest.NewServer(closedRangeOnlyServer(data))
	defer srv.Close()

	rr, total, err := OpenRangeReader(context.Background(), srv.Client(), srv.URL+"/x.m4s", http.Header{"Referer": {"https://www.bilibili.com/video/BVx"}}, 3000)
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Close()
	if total != int64(len(data)) {
		t.Fatalf("total=%d want=%d", total, len(data))
	}
	got, err := io.ReadAll(rr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("payload mismatch: got %d bytes, want %d", len(got), len(data))
	}
}

func TestRangeReaderFallsBackToPlainGETWhenRangeRejected(t *testing.T) {
	data := bytes.Repeat([]byte("hello-nano-"), 2000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Server rejects any Range request, only plain GET works.
		if r.Header.Get("Range") != "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		w.Write(data)
	}))
	defer srv.Close()

	rr, total, err := OpenRangeReader(context.Background(), srv.Client(), srv.URL+"/x.m4s", nil, 4096)
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Close()
	if total != int64(len(data)) {
		t.Fatalf("total=%d want=%d", total, len(data))
	}
	got, err := io.ReadAll(rr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("fallback payload mismatch")
	}
}

func TestRangeReaderRetriesTransient5xx(t *testing.T) {
	data := bytes.Repeat([]byte("stream-chunk-"), 400)
	var mu int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu++
		if mu == 2 {
			w.WriteHeader(http.StatusServiceUnavailable) // single transient failure
			return
		}
		closedRangeOnlyServer(data)(w, r)
	}))
	defer srv.Close()

	rr, _, err := OpenRangeReader(context.Background(), srv.Client(), srv.URL+"/x.m4s", nil, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Close()
	got, err := io.ReadAll(rr)
	if err != nil {
		t.Fatalf("transient 503 should be retried, got: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("payload mismatch after retry")
	}
	if mu < 3 {
		t.Fatalf("expected >=3 requests (1 success + 1 503 + retry), got %d", mu)
	}
}

func TestRangeReaderRecoversMidChunkDrop(t *testing.T) {
	data := make([]byte, 8192)
	for i := range data {
		data[i] = byte(i*13 + 5)
	}
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		rng := r.Header.Get("Range")
		spec := strings.TrimPrefix(rng, "bytes=")
		parts := strings.SplitN(spec, "-", 2)
		start, _ := strconv.Atoi(parts[0])
		end, _ := strconv.Atoi(parts[1])
		if end >= len(data) {
			end = len(data) - 1
		}
		if calls == 2 {
			// Simulate CDN TCP drop halfway through chunk #2 (declare full length, write only 300 bytes, hijack & close).
			hj, ok := w.(http.Hijacker)
			if !ok {
				closedRangeOnlyServer(data)(w, r)
				return
			}
			conn, bw, err := hj.Hijack()
			if err != nil {
				return
			}
			chunkLen := end - start + 1
			_, _ = bw.WriteString("HTTP/1.1 206 Partial Content\r\n")
			_, _ = bw.WriteString("Content-Range: bytes " + strconv.Itoa(start) + "-" + strconv.Itoa(end) + "/" + strconv.Itoa(len(data)) + "\r\n")
			_, _ = bw.WriteString("Content-Length: " + strconv.Itoa(chunkLen) + "\r\n\r\n")
			cut := start + 300
			if cut > end+1 {
				cut = end + 1
			}
			_, _ = bw.Write(data[start:cut])
			_ = bw.Flush()
			_ = conn.Close()
			return
		}
		closedRangeOnlyServer(data)(w, r)
	}))
	defer srv.Close()

	rr, _, err := OpenRangeReader(context.Background(), srv.Client(), srv.URL+"/x.m4s", nil, 2048)
	if err != nil {
		t.Fatal(err)
	}
	defer rr.Close()
	got, err := io.ReadAll(rr)
	if err != nil {
		t.Fatalf("mid-chunk drop should recover seamlessly, got: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("recovered payload mismatch: got %d bytes want %d", len(got), len(data))
	}
}
