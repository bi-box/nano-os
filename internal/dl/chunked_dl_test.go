package dl

import (
	"bytes"
	"context"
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
)

type chunkTestServer struct {
	data        []byte
	delay       time.Duration
	ignoreRange bool
	throttleRng bool // answer 429 to Range requests, serve plain GET normally

	mu         sync.Mutex
	gets       int
	rangeGets  int
	concurrent int
	maxConc    int
}

func (s *chunkTestServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.data)))
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return
		}
		s.mu.Lock()
		s.gets++
		rng := r.Header.Get("Range")
		if rng != "" {
			s.rangeGets++
		}
		s.concurrent++
		if s.concurrent > s.maxConc {
			s.maxConc = s.concurrent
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
		if rng == "" || s.ignoreRange {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(s.data)
			return
		}
		if s.throttleRng {
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		spec := strings.TrimPrefix(rng, "bytes=")
		if spec == rng {
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}
		parts := strings.SplitN(spec, "-", 2)
		start, err := strconv.ParseInt(parts[0], 10, 64)
		if err != nil || start < 0 || start >= int64(len(s.data)) {
			http.Error(w, "bad range", http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end := int64(len(s.data)) - 1
		if parts[1] != "" {
			if e, perr := strconv.ParseInt(parts[1], 10, 64); perr == nil && e < end {
				end = e
			}
		}
		chunk := s.data[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(s.data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(chunk)
	})
}

func chunkPayload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*17 + i/509 + 3)
	}
	return b
}

func TestSaveToFileChunkedParallelGenericHTTP(t *testing.T) {
	data := chunkPayload(6 << 20)
	ts := &chunkTestServer{data: data, delay: 25 * time.Millisecond}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }

	start := time.Now()
	dest, err := svc.SaveToFile(context.Background(), srv.URL+"/big.bin", "", dir, "", 1, logf)
	if err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	elapsed := time.Since(start)
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read dest: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("downloaded content mismatch: got %d bytes want %d", len(got), len(data))
	}
	ts.mu.Lock()
	maxConc := ts.maxConc
	rangeGets := ts.rangeGets
	ts.mu.Unlock()
	if maxConc < 2 {
		t.Fatalf("expected parallel range requests, max concurrency=%d", maxConc)
	}
	if rangeGets != 6 {
		t.Fatalf("expected 6 closed-range requests (6 MiB / 1 MiB), got %d", rangeGets)
	}
	// 6 chunks x 25ms with 4 workers: ~50ms of network time; sequential would be >=150ms.
	// The hard proof of parallelism is maxConc above; the wall-clock bound is only a smoke
	// check and allows for fsync latency on slow 1-vCPU overlay filesystems.
	if elapsed > 3*time.Second {
		t.Fatalf("parallel download unexpectedly slow: %s", elapsed)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".part") || strings.HasSuffix(e.Name(), ".c") {
			t.Fatalf("leftover temp file: %s", e.Name())
		}
	}
	joined := strings.Join(logs, "")
	if !strings.Contains(joined, "并发分块 4 线程") {
		t.Fatalf("expected parallel log line, logs=%q", joined)
	}
}

func TestSaveToFileChunkedFallbackWhenRangeIgnored(t *testing.T) {
	data := chunkPayload(5 << 20)
	ts := &chunkTestServer{data: data, ignoreRange: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }
	dest, err := svc.SaveToFile(context.Background(), srv.URL+"/norange.bin", "http", dir, "", 1, logf)
	if err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("fallback download mismatch: err=%v len=%d", err, len(got))
	}
	if !strings.Contains(strings.Join(logs, ""), "回退顺序下载") {
		t.Fatalf("expected fallback log, logs=%q", strings.Join(logs, ""))
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".c") {
			t.Fatalf("leftover chunk temp file: %s", e.Name())
		}
	}
}

func TestSaveToFileChunkedFallbackOn429(t *testing.T) {
	data := chunkPayload(5 << 20)
	ts := &chunkTestServer{data: data, throttleRng: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }
	dest, err := svc.SaveToFile(context.Background(), srv.URL+"/throttled.bin", "http", t.TempDir(), "", 1, logf)
	if err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("fallback download mismatch: err=%v len=%d", err, len(got))
	}
	joined := strings.Join(logs, "")
	if !strings.Contains(joined, "回退单连接顺序下载") {
		t.Fatalf("expected 429 fallback log, logs=%q", joined)
	}
}

func TestSaveToFileChunkedDisabledByEnv(t *testing.T) {
	t.Setenv("NANO_DL_WORKERS", "1")
	data := chunkPayload(5 << 20)
	ts := &chunkTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dest, err := svc.SaveToFile(context.Background(), srv.URL+"/seq.bin", "http", t.TempDir(), "", 1, nil)
	if err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("sequential download mismatch: err=%v len=%d", err, len(got))
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.rangeGets != 0 {
		t.Fatalf("NANO_DL_WORKERS=1 must not issue Range requests, got %d", ts.rangeGets)
	}
	if ts.maxConc != 1 {
		t.Fatalf("expected single connection, got max concurrency %d", ts.maxConc)
	}
}

func TestSaveToFileChunkedSkippedWhenResumingPart(t *testing.T) {
	data := chunkPayload(5 << 20)
	ts := &chunkTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	dest := filepath.Join(dir, "big.bin")
	prefix := 1 << 20
	if err := os.WriteFile(dest+".part", data[:prefix], 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := svc.SaveToFile(context.Background(), srv.URL+"/big.bin", "http", dir, "", 1, nil)
	if err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	if got != dest {
		t.Fatalf("dest=%q want %q", got, dest)
	}
	body, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("resumed content mismatch: err=%v len=%d", err, len(body))
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.rangeGets != 1 {
		t.Fatalf("expected exactly one resume Range request, got %d", ts.rangeGets)
	}
}

func TestSaveToFileChunkedSkipsSmallFiles(t *testing.T) {
	data := chunkPayload(1 << 20) // below 4 MiB threshold
	ts := &chunkTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dest, err := svc.SaveToFile(context.Background(), srv.URL+"/small.bin", "http", t.TempDir(), "", 1, nil)
	if err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("small file mismatch: err=%v", err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.rangeGets != 0 {
		t.Fatalf("small files must use the sequential path, got %d Range requests", ts.rangeGets)
	}
}

func TestDLWorkersEnvParsing(t *testing.T) {
	cases := map[string]int{
		"":    4,
		"1":   1,
		"2":   2,
		"8":   8,
		"99":  8,
		"0":   1,
		"-3":  1,
		"abc": 1,
	}
	for raw, want := range cases {
		t.Setenv("NANO_DL_WORKERS", raw)
		if got := dlWorkers(); got != want {
			t.Errorf("NANO_DL_WORKERS=%q => %d want %d", raw, got, want)
		}
	}
}
