package mp4

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// rangeTestServer serves a deterministic payload with configurable faults so the chunked
// downloader can be exercised without external network access.
type rangeTestServer struct {
	data []byte

	delay       time.Duration
	failFirstN  int // answer 503 to the first N requests
	forbidAll   bool
	throttleAll bool
	ignoreRange bool
	abortOnce   bool
	badTotal    bool

	mu          sync.Mutex
	requests    int
	concurrent  int
	maxConc     int
	rangeHdrs   []string
	abortedOnce bool
}

func (s *rangeTestServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.requests++
		reqNo := s.requests
		s.mu.Unlock()

		if s.forbidAll {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if s.throttleAll {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		if reqNo <= s.failFirstN {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if s.ignoreRange {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(s.data)
			return
		}
		rng := r.Header.Get("Range")
		if rng == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(s.data)
			return
		}
		s.mu.Lock()
		s.rangeHdrs = append(s.rangeHdrs, rng)
		s.mu.Unlock()
		spec := strings.TrimPrefix(rng, "bytes=")
		if spec == rng || strings.HasSuffix(spec, "-") {
			// Open-ended range is not what the chunked downloader should ever send.
			http.Error(w, "open range rejected", http.StatusForbidden)
			return
		}
		parts := strings.SplitN(spec, "-", 2)
		start, err1 := strconv.ParseInt(parts[0], 10, 64)
		end, err2 := strconv.ParseInt(parts[1], 10, 64)
		if err1 != nil || err2 != nil || start < 0 || end < start || start >= int64(len(s.data)) {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		if end >= int64(len(s.data)) {
			end = int64(len(s.data)) - 1
		}

		s.mu.Lock()
		s.concurrent++
		if s.concurrent > s.maxConc {
			s.maxConc = s.concurrent
		}
		abort := false
		if s.abortOnce && !s.abortedOnce {
			s.abortedOnce = true
			abort = true
		}
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			s.concurrent--
			s.mu.Unlock()
		}()

		if s.delay > 0 {
			select {
			case <-time.After(s.delay):
			case <-r.Context().Done():
				return
			}
		}
		chunk := s.data[start : end+1]
		total := len(s.data)
		if s.badTotal {
			total += 7
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.Header().Set("Accept-Ranges", "bytes")
		w.WriteHeader(http.StatusPartialContent)
		if abort {
			// Send half the promised body, then abort the connection to simulate a dropped stream.
			_, _ = w.Write(chunk[:len(chunk)/2])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			panic(http.ErrAbortHandler)
		}
		_, _ = w.Write(chunk)
	})
}

func makePayload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + i/251 + 7)
	}
	return b
}

// memWriterAt is a minimal in-memory WriterAt for tests.
type memWriterAt struct {
	buf []byte
	mu  sync.Mutex
}

func newMemWriterAt(n int) *memWriterAt { return &memWriterAt{buf: make([]byte, n)} }

func (m *memWriterAt) WriteAt(p []byte, off int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if off < 0 || off+int64(len(p)) > int64(len(m.buf)) {
		return 0, fmt.Errorf("out of range write at %d len %d (buf %d)", off, len(p), len(m.buf))
	}
	copy(m.buf[off:], p)
	return len(p), nil
}

func TestDownloadChunkedCorrectAndParallel(t *testing.T) {
	data := makePayload(4 << 20)
	ts := &rangeTestServer{data: data, delay: 30 * time.Millisecond}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	w := newMemWriterAt(len(data))
	var progressCalls atomic.Int64
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client:    srv.Client(),
		URL:       srv.URL + "/file.bin",
		Total:     int64(len(data)),
		ChunkSize: 256 << 10,
		Workers:   4,
		Progress: func(done, expected int64) {
			if expected != int64(len(data)) {
				t.Errorf("unexpected expected=%d", expected)
			}
			if done > expected {
				t.Errorf("done=%d exceeds expected=%d", done, expected)
			}
			progressCalls.Add(1)
		},
	})
	if err != nil {
		t.Fatalf("DownloadChunked: %v", err)
	}
	if n != int64(len(data)) {
		t.Fatalf("written=%d want=%d", n, len(data))
	}
	if !bytes.Equal(w.buf, data) {
		t.Fatalf("payload mismatch")
	}
	if progressCalls.Load() != int64((len(data)+(256<<10)-1)/(256<<10)) {
		t.Fatalf("progress calls=%d", progressCalls.Load())
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.maxConc < 2 {
		t.Fatalf("expected concurrent range requests, max concurrency=%d", ts.maxConc)
	}
	if ts.requests != 16 {
		t.Fatalf("requests=%d want 16", ts.requests)
	}
	for _, h := range ts.rangeHdrs {
		if strings.HasSuffix(h, "-") {
			t.Fatalf("open-ended Range sent: %q", h)
		}
	}
}

func TestDownloadChunkedSingleWorker(t *testing.T) {
	data := makePayload(1<<20 + 12345)
	ts := &rangeTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	w := newMemWriterAt(len(data))
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client: srv.Client(), URL: srv.URL, Total: int64(len(data)), ChunkSize: 256 << 10, Workers: 1,
	})
	if err != nil || n != int64(len(data)) || !bytes.Equal(w.buf, data) {
		t.Fatalf("n=%d err=%v equal=%v", n, err, bytes.Equal(w.buf, data))
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.maxConc != 1 {
		t.Fatalf("max concurrency=%d want 1", ts.maxConc)
	}
}

func TestDownloadChunkedFallbackOn200(t *testing.T) {
	data := makePayload(2 << 20)
	ts := &rangeTestServer{data: data, ignoreRange: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	w := newMemWriterAt(len(data))
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client: srv.Client(), URL: srv.URL, Total: int64(len(data)), ChunkSize: 256 << 10, Workers: 4,
	})
	if !errors.Is(err, ErrRangeUnsupported) {
		t.Fatalf("err=%v want ErrRangeUnsupported (n=%d)", err, n)
	}
	if n != 0 {
		t.Fatalf("expected 0 bytes written on 200 fallback, got %d", n)
	}
	for _, b := range w.buf {
		if b != 0 {
			t.Fatalf("buffer was modified despite range-unsupported fallback")
		}
	}
}

func TestDownloadChunkedRetriesTransient503(t *testing.T) {
	data := makePayload(2 << 20)
	ts := &rangeTestServer{data: data, failFirstN: 3}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	w := newMemWriterAt(len(data))
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client: srv.Client(), URL: srv.URL, Total: int64(len(data)), ChunkSize: 256 << 10, Workers: 4,
	})
	if err != nil || n != int64(len(data)) || !bytes.Equal(w.buf, data) {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestDownloadChunkedRetriesTruncatedBody(t *testing.T) {
	data := makePayload(2 << 20)
	ts := &rangeTestServer{data: data, abortOnce: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	w := newMemWriterAt(len(data))
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client: srv.Client(), URL: srv.URL, Total: int64(len(data)), ChunkSize: 256 << 10, Workers: 2,
	})
	if err != nil || n != int64(len(data)) || !bytes.Equal(w.buf, data) {
		t.Fatalf("n=%d err=%v equal=%v", n, err, bytes.Equal(w.buf, data))
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if !ts.abortedOnce {
		t.Fatal("abort fault was never triggered")
	}
	if ts.requests <= 8 {
		t.Fatalf("expected a retry after truncated body, requests=%d", ts.requests)
	}
}

func TestDownloadChunkedFatal403(t *testing.T) {
	data := makePayload(2 << 20)
	ts := &rangeTestServer{data: data, forbidAll: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	w := newMemWriterAt(len(data))
	_, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client: srv.Client(), URL: srv.URL, Total: int64(len(data)), ChunkSize: 256 << 10, Workers: 4,
	})
	if err == nil || errors.Is(err, ErrRangeUnsupported) {
		t.Fatalf("err=%v want fatal non-range error", err)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("err=%v should mention HTTP 403", err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.requests > 4 {
		t.Fatalf("403 must not be retried: requests=%d", ts.requests)
	}
}

func TestDownloadChunked429AbortsWithoutRetry(t *testing.T) {
	data := makePayload(2 << 20)
	ts := &rangeTestServer{data: data, throttleAll: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	w := newMemWriterAt(len(data))
	start := time.Now()
	_, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client: srv.Client(), URL: srv.URL, Total: int64(len(data)), ChunkSize: 256 << 10, Workers: 4,
	})
	if !errors.Is(err, ErrChunkedThrottled) {
		t.Fatalf("err=%v want ErrChunkedThrottled", err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("429 must abort immediately, took %s", time.Since(start))
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.requests > 4 {
		t.Fatalf("429 must not be retried: requests=%d", ts.requests)
	}
}

func TestDownloadChunkedSizeMismatch(t *testing.T) {
	data := makePayload(1 << 20)
	ts := &rangeTestServer{data: data, badTotal: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	w := newMemWriterAt(len(data))
	_, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client: srv.Client(), URL: srv.URL, Total: int64(len(data)), ChunkSize: 256 << 10, Workers: 2,
	})
	if err == nil || !strings.Contains(err.Error(), "object size changed") {
		t.Fatalf("err=%v want object size changed", err)
	}
}

func TestDownloadChunkedContextCancel(t *testing.T) {
	data := makePayload(2 << 20)
	ts := &rangeTestServer{data: data, delay: 2 * time.Second}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	w := newMemWriterAt(len(data))
	_, err := DownloadChunked(ctx, w, ChunkedOptions{
		Client: srv.Client(), URL: srv.URL, Total: int64(len(data)), ChunkSize: 256 << 10, Workers: 4,
	})
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatalf("cancellation took too long: %s", time.Since(start))
	}
}

func TestProbeRangeTotal(t *testing.T) {
	data := makePayload(300_000)
	ts := &rangeTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	total, err := ProbeRangeTotal(context.Background(), srv.Client(), srv.URL, nil)
	if err != nil || total != int64(len(data)) {
		t.Fatalf("total=%d err=%v", total, err)
	}

	tsIgnore := &rangeTestServer{data: data, ignoreRange: true}
	srv2 := httptest.NewServer(tsIgnore.handler())
	defer srv2.Close()
	if _, err := ProbeRangeTotal(context.Background(), srv2.Client(), srv2.URL, nil); !errors.Is(err, ErrRangeUnsupported) {
		t.Fatalf("err=%v want ErrRangeUnsupported", err)
	}
}

// BenchmarkDownloadChunked measures a full 8 MiB / 4-worker download over loopback.
func BenchmarkDownloadChunked(b *testing.B) {
	data := makePayload(8 << 20)
	ts := &rangeTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()
	client := srv.Client()
	w := newMemWriterAt(len(data)) // reused across iterations: B/op reflects engine allocations only
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := DownloadChunked(context.Background(), w, ChunkedOptions{
			Client: client, URL: srv.URL, Total: int64(len(data)), ChunkSize: 1 << 20, Workers: 4,
		}); err != nil {
			b.Fatal(err)
		}
	}
}
