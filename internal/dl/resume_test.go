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

	"nano/internal/mp4"
)

// resumeTestServer serves data with closed-range support and lets tests inject faults:
// after allowRanges successful range responses every further range request gets 503, and
// after blockRanges successful range responses every further range request blocks until the
// client cancels (simulating a stalled/hung upstream). It records exact ranges and bytes so
// resume tests can prove completed chunks are never fetched twice.
type resumeTestServer struct {
	data []byte

	mu           sync.Mutex
	allowRanges  int  // -1 unlimited; otherwise at most this many range requests are served
	blockRanges  int  // >0: after this many served ranges, later range requests block
	misalign     bool // report Content-Range starting at 0 (wrong offset) on 206
	rejectRange  bool // answer 416 to every Range request
	ignoreRange  bool // answer 200 to every request regardless of Range
	rangeGets    int
	plainGets    int
	servedRanges int
	servedBytes  int64
	rangeHdrs    []string
}

func newResumeServer(data []byte) *resumeTestServer {
	return &resumeTestServer{data: data, allowRanges: -1}
}

func (s *resumeTestServer) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(s.data)))
			w.Header().Set("Accept-Ranges", "bytes")
			w.WriteHeader(http.StatusOK)
			return
		}
		rng := r.Header.Get("Range")
		if rng == "" || s.ignoreRange {
			s.mu.Lock()
			s.plainGets++
			data := s.data
			s.mu.Unlock()
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(data)
			return
		}
		s.mu.Lock()
		s.rangeGets++
		s.rangeHdrs = append(s.rangeHdrs, rng)
		block := s.blockRanges > 0 && s.servedRanges >= s.blockRanges
		allow := s.allowRanges
		served := s.servedRanges
		s.mu.Unlock()
		if block {
			select {
			case <-r.Context().Done():
			case <-time.After(30 * time.Second):
			}
			return
		}
		if allow >= 0 && served >= allow {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		if s.rejectRange {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(s.data)))
			http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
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
		s.mu.Lock()
		s.servedRanges++
		s.servedBytes += int64(len(chunk))
		misalign := s.misalign
		s.mu.Unlock()
		if misalign {
			// Lie about the start offset while still sending bytes from the requested offset.
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(chunk)-1, len(s.data)))
		} else {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(s.data)))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(chunk)
	})
}

func hasTempLeftover(dir string) string {
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		n := e.Name()
		if strings.HasSuffix(n, ".c") || strings.HasSuffix(n, ".state") || strings.HasSuffix(n, ".tmp") || strings.HasSuffix(n, ".part") {
			return n
		}
	}
	return ""
}

func TestSaveToFileChunkedResumeAfterInterrupt(t *testing.T) {
	data := chunkPayload(8 << 20)
	ts := newResumeServer(data)
	ts.allowRanges = 4 // serve chunks 0..3, then fail everything with 503
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	dest := filepath.Join(dir, "big.bin")
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }

	if _, err := svc.SaveToFile(context.Background(), srv.URL+"/big.bin", "http", dir, "", 1, logf); err == nil {
		t.Fatalf("first attempt should fail after 4 chunks; logs=%q", strings.Join(logs, ""))
	}
	if !strings.Contains(strings.Join(logs, ""), "已保留") {
		t.Fatalf("expected kept-progress log, got %q", strings.Join(logs, ""))
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("dest must not exist after interrupted chunked download")
	}
	if _, err := os.Stat(dest + ".part"); !os.IsNotExist(err) {
		t.Fatalf(".part must not exist: interrupted chunked download must keep .c progress, not fall back")
	}
	raw, err := os.ReadFile(dest + ".part.c.state")
	if err != nil {
		t.Fatalf("state sidecar missing: %v", err)
	}
	st, err := mp4.UnmarshalChunkResumeState(raw)
	if err != nil {
		t.Fatalf("state decode: %v", err)
	}
	if st.DoneChunks() != 4 || st.ChunkCount() != 8 {
		t.Fatalf("done=%d/%d want 4/8", st.DoneChunks(), st.ChunkCount())
	}
	if _, err := os.Stat(dest + ".part.c"); err != nil {
		t.Fatalf("partial .c missing: %v", err)
	}

	// Heal upstream: resume must fetch only the 4 missing chunks plus one 64 KiB probe.
	ts.mu.Lock()
	beforeGets, beforeBytes := ts.rangeGets, ts.servedBytes
	ts.allowRanges = -1
	ts.mu.Unlock()
	logs = nil
	got, err := svc.SaveToFile(context.Background(), srv.URL+"/big.bin", "http", dir, "", 1, logf)
	if err != nil {
		t.Fatalf("resume failed: %v logs=%q", err, strings.Join(logs, ""))
	}
	if got != dest {
		t.Fatalf("dest=%q want %q", got, dest)
	}
	body, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("resumed content mismatch: err=%v len=%d", err, len(body))
	}
	ts.mu.Lock()
	deltaGets, deltaBytes := ts.rangeGets-beforeGets, ts.servedBytes-beforeBytes
	ts.mu.Unlock()
	if deltaGets != 5 {
		t.Fatalf("resume issued %d range requests, want 5 (probe + 4 chunks)", deltaGets)
	}
	if want := int64(4<<20 + 64<<10); deltaBytes != want {
		t.Fatalf("resume served %d bytes, want %d", deltaBytes, want)
	}
	joined := strings.Join(logs, "")
	if !strings.Contains(joined, "分块断点续传") {
		t.Fatalf("expected resume log, got %q", joined)
	}
	if left := hasTempLeftover(dir); left != "" {
		t.Fatalf("leftover temp file after resume: %s", left)
	}
}

func TestSaveToFileChunkedResumeDetectsChangedObject(t *testing.T) {
	dataA := chunkPayload(8 << 20)
	dataB := make([]byte, len(dataA))
	for i, b := range dataA {
		dataB[i] = b ^ 0x5A
	}
	ts := newResumeServer(dataA)
	ts.allowRanges = 4
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }

	if _, err := svc.SaveToFile(context.Background(), srv.URL+"/changed.bin", "http", dir, "", 1, logf); err == nil {
		t.Fatal("first attempt should fail after 4 chunks")
	}
	// Same URL and same size, different bytes: resume must refuse to stitch old chunks.
	ts.mu.Lock()
	ts.data = dataB
	ts.allowRanges = -1
	beforeGets, beforeBytes := ts.rangeGets, ts.servedBytes
	ts.mu.Unlock()
	logs = nil
	got, err := svc.SaveToFile(context.Background(), srv.URL+"/changed.bin", "http", dir, "", 1, logf)
	if err != nil {
		t.Fatalf("second attempt failed: %v logs=%q", err, strings.Join(logs, ""))
	}
	body, err := os.ReadFile(got)
	if err != nil || !bytes.Equal(body, dataB) {
		t.Fatalf("content mismatch after changed-object restart: err=%v equalA=%v", err, bytes.Equal(body, dataA))
	}
	ts.mu.Lock()
	deltaGets, deltaBytes := ts.rangeGets-beforeGets, ts.servedBytes-beforeBytes
	ts.mu.Unlock()
	if deltaGets != 9 {
		t.Fatalf("range requests=%d want 9 (1 rejected probe + 8 fresh chunks)", deltaGets)
	}
	if want := int64(8<<20 + 64<<10); deltaBytes != want {
		t.Fatalf("served bytes=%d want %d", deltaBytes, want)
	}
	if joined := strings.Join(logs, ""); !strings.Contains(joined, "指纹不一致") {
		t.Fatalf("expected fingerprint-mismatch log, got %q", joined)
	}
	if left := hasTempLeftover(dir); left != "" {
		t.Fatalf("leftover temp file: %s", left)
	}
}

func TestSaveToFileChunkedCancelKeepsProgress(t *testing.T) {
	data := chunkPayload(8 << 20)
	ts := newResumeServer(data)
	ts.blockRanges = 4 // 4 chunks served, then workers hang on the remaining chunks
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	dest := filepath.Join(dir, "cancel.bin")
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			ts.mu.Lock()
			served, gets := ts.servedRanges, ts.rangeGets
			ts.mu.Unlock()
			if served >= 4 && gets >= 8 { // 4 served + 4 blocked requests
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	_, err := svc.SaveToFile(ctx, srv.URL+"/cancel.bin", "http", dir, "", 1, logf)
	if err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("err=%v want cancellation with kept progress", err)
	}
	if joined := strings.Join(logs, ""); !strings.Contains(joined, "已保留") {
		t.Fatalf("expected kept-progress log, got %q", joined)
	}
	raw, rerr := os.ReadFile(dest + ".part.c.state")
	if rerr != nil {
		t.Fatalf("state sidecar missing after cancel: %v", rerr)
	}
	st, derr := mp4.UnmarshalChunkResumeState(raw)
	if derr != nil || st.DoneChunks() != 4 {
		t.Fatalf("state after cancel: err=%v done=%d want 4", derr, st.DoneChunks())
	}

	// Resume with a healthy upstream.
	ts.mu.Lock()
	ts.blockRanges = 0
	ts.allowRanges = -1
	beforeGets := ts.rangeGets
	ts.mu.Unlock()
	got, err := svc.SaveToFile(context.Background(), srv.URL+"/cancel.bin", "http", dir, "", 1, logf)
	if err != nil {
		t.Fatalf("resume after cancel failed: %v", err)
	}
	body, err := os.ReadFile(got)
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("content mismatch after cancel+resume: err=%v len=%d", err, len(body))
	}
	ts.mu.Lock()
	deltaGets := ts.rangeGets - beforeGets
	ts.mu.Unlock()
	if deltaGets != 5 {
		t.Fatalf("resume after cancel issued %d range requests, want 5", deltaGets)
	}
}

func TestSaveToFileChunkedCorruptStateRestartsFresh(t *testing.T) {
	data := chunkPayload(5 << 20)
	ts := newResumeServer(data)
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	dest := filepath.Join(dir, "corrupt.bin")
	// A stale .c shorter than the state's high-water mark must be rejected, not trusted.
	state := mp4.NewChunkResumeState(int64(len(data)), 1<<20)
	state.Mark(3)
	blob, err := state.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest+".part.c.state", blob, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dest+".part.c", make([]byte, 512<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := svc.SaveToFile(context.Background(), srv.URL+"/corrupt.bin", "http", dir, "", 1, nil)
	if err != nil {
		t.Fatalf("SaveToFile: %v", err)
	}
	body, err := os.ReadFile(got)
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("content mismatch: err=%v len=%d", err, len(body))
	}
	ts.mu.Lock()
	gets := ts.rangeGets
	ts.mu.Unlock()
	if gets != 5 {
		t.Fatalf("range requests=%d want 5 (all chunks fetched fresh; stale bitmap rejected)", gets)
	}
	if left := hasTempLeftover(dir); left != "" {
		t.Fatalf("leftover temp file: %s", left)
	}
}

func TestResumeOffsetMatches(t *testing.T) {
	cases := []struct {
		cr     string
		offset int64
		want   bool
	}{
		{"bytes 100-199/1000", 100, true},
		{"bytes 100-999/1000", 100, true},
		{"bytes 100-199/*", 100, true},
		{"bytes 0-199/1000", 100, false},
		{"bytes 99-199/1000", 100, false},
		{"", 100, false},
		{"bytes 100-99/1000", 100, false},
		{"bytes 100-1000/1000", 100, false},
		{"bytes 1000-1001/1000", 1000, false},
		{"bytes 100-199", 100, false},
		{"100-199/1000", 100, false},
	}
	for _, c := range cases {
		if got := resumeOffsetMatches(c.cr, c.offset); got != c.want {
			t.Errorf("resumeOffsetMatches(%q, %d) = %v want %v", c.cr, c.offset, got, c.want)
		}
	}
}

func TestSaveToFileSequentialResumeValidatesContentRange(t *testing.T) {
	t.Setenv("NANO_DL_WORKERS", "1")
	data := chunkPayload(2 << 20)
	ts := newResumeServer(data)
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	dest := filepath.Join(dir, "seq.bin")
	prefix := 512 << 10
	if err := os.WriteFile(dest+".part", data[:prefix], 0o644); err != nil {
		t.Fatal(err)
	}
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }
	got, err := svc.SaveToFile(context.Background(), srv.URL+"/seq.bin", "http", dir, "", 1, logf)
	if err != nil {
		t.Fatalf("SaveToFile: %v logs=%q", err, strings.Join(logs, ""))
	}
	body, err := os.ReadFile(got)
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("content mismatch: err=%v len=%d", err, len(body))
	}
	if joined := strings.Join(logs, ""); !strings.Contains(joined, "偏移校验通过") {
		t.Fatalf("expected validated-resume log, got %q", joined)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.rangeGets != 1 || ts.plainGets != 0 {
		t.Fatalf("rangeGets=%d plainGets=%d want 1/0", ts.rangeGets, ts.plainGets)
	}
	if ts.servedBytes != int64(len(data)-prefix) {
		t.Fatalf("servedBytes=%d want %d", ts.servedBytes, len(data)-prefix)
	}
}

func TestSaveToFileSequentialResumeRejectsMisaligned206(t *testing.T) {
	t.Setenv("NANO_DL_WORKERS", "1")
	data := chunkPayload(2 << 20)
	ts := newResumeServer(data)
	ts.misalign = true
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	dest := filepath.Join(dir, "mis.bin")
	prefix := 512 << 10
	if err := os.WriteFile(dest+".part", data[:prefix], 0o644); err != nil {
		t.Fatal(err)
	}
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }
	got, err := svc.SaveToFile(context.Background(), srv.URL+"/mis.bin", "http", dir, "", 1, logf)
	if err != nil {
		t.Fatalf("SaveToFile: %v logs=%q", err, strings.Join(logs, ""))
	}
	body, err := os.ReadFile(got)
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("misaligned resume corrupted the file: err=%v len=%d equal=%v", err, len(body), bytes.Equal(body, data))
	}
	joined := strings.Join(logs, "")
	if !strings.Contains(joined, "不符") || !strings.Contains(joined, "从 0 重新下载") {
		t.Fatalf("expected misalignment log, got %q", joined)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.plainGets != 1 {
		t.Fatalf("expected a fresh plain GET after discarding the stale .part, plainGets=%d", ts.plainGets)
	}
}

func TestSaveToFileSequentialResume416Restarts(t *testing.T) {
	t.Setenv("NANO_DL_WORKERS", "1")
	data := chunkPayload(2 << 20)
	ts := newResumeServer(data)
	ts.rejectRange = true
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	svc := NewService(func() Config { return Config{} })
	dir := t.TempDir()
	dest := filepath.Join(dir, "r416.bin")
	prefix := 512 << 10
	if err := os.WriteFile(dest+".part", data[:prefix], 0o644); err != nil {
		t.Fatal(err)
	}
	var logs []string
	logf := func(format string, a ...any) { logs = append(logs, fmt.Sprintf(format, a...)) }
	got, err := svc.SaveToFile(context.Background(), srv.URL+"/r416.bin", "http", dir, "", 1, logf)
	if err != nil {
		t.Fatalf("SaveToFile: %v logs=%q", err, strings.Join(logs, ""))
	}
	body, err := os.ReadFile(got)
	if err != nil || !bytes.Equal(body, data) {
		t.Fatalf("content mismatch: err=%v len=%d", err, len(body))
	}
	if joined := strings.Join(logs, ""); !strings.Contains(joined, "416") {
		t.Fatalf("expected 416 restart log, got %q", joined)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.rangeGets != 1 || ts.plainGets != 1 {
		t.Fatalf("rangeGets=%d plainGets=%d want 1/1", ts.rangeGets, ts.plainGets)
	}
}
