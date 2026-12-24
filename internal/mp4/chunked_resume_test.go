package mp4

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestChunkResumeStateRoundTrip(t *testing.T) {
	const chunk = int64(1 << 20)
	total := int64(5<<20 + 123) // 6 chunks, last one short
	st := NewChunkResumeState(total, chunk)
	if st.ChunkCount() != 6 {
		t.Fatalf("ChunkCount=%d want 6", st.ChunkCount())
	}
	for _, idx := range []int{0, 2, 5} {
		st.Mark(idx)
	}
	st.Mark(2) // duplicate mark must be a no-op
	st.Mark(-1)
	st.Mark(6)
	if st.DoneChunks() != 3 {
		t.Fatalf("DoneChunks=%d want 3", st.DoneChunks())
	}
	if got, want := st.DoneBytes(), int64(2<<20+123); got != want {
		t.Fatalf("DoneBytes=%d want %d", got, want)
	}
	if st.HighWater() != total {
		t.Fatalf("HighWater=%d want %d", st.HighWater(), total)
	}
	if st.Complete() {
		t.Fatal("state must not be complete")
	}
	if st.HasProbe() {
		t.Fatal("fresh state must not have a probe")
	}
	var sum [sha256.Size]byte
	for i := range sum {
		sum[i] = byte(i*7 + 1)
	}
	st.SetProbe(1<<20, sum[:])
	st.SetProbe(2<<20, make([]byte, sha256.Size)) // first writer wins
	off, n, gotSum, ok := st.Probe()
	if !ok || off != 1<<20 || n != chunkProbeBytes || gotSum != sum {
		t.Fatalf("probe=(%d,%d,%v,%v) want off=%d len=%d", off, n, ok, gotSum == sum, 1<<20, chunkProbeBytes)
	}

	blob, err := st.MarshalBinary()
	if err != nil {
		t.Fatalf("MarshalBinary: %v", err)
	}
	if len(blob) != chunkResumeHeaderLen+1 {
		t.Fatalf("encoded length=%d want %d", len(blob), chunkResumeHeaderLen+1)
	}
	back, err := UnmarshalChunkResumeState(blob)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if back.Total != total || back.ChunkSize != chunk || back.DoneChunks() != 3 || back.DoneBytes() != st.DoneBytes() || back.HighWater() != total {
		t.Fatalf("round-trip mismatch: %+v", back)
	}
	for _, idx := range []int{0, 2, 5} {
		if !back.IsDone(idx) {
			t.Fatalf("chunk %d lost in round-trip", idx)
		}
	}
	for _, idx := range []int{1, 3, 4} {
		if back.IsDone(idx) {
			t.Fatalf("chunk %d spuriously marked done", idx)
		}
	}
	if boff, bn, bsum, bok := back.Probe(); !bok || boff != off || bn != n || bsum != sum {
		t.Fatalf("probe lost in round-trip")
	}
	for i := 0; i < 6; i++ {
		back.Mark(i)
	}
	if !back.Complete() {
		t.Fatal("state should be complete after marking all chunks")
	}
}

func TestUnmarshalChunkResumeStateRejectsCorrupt(t *testing.T) {
	st := NewChunkResumeState(6<<20, 1<<20)
	st.Mark(0)
	st.Mark(3)
	var sum [sha256.Size]byte
	st.SetProbe(0, sum[:])
	blob, err := st.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	mut := func(fn func(b []byte) []byte) []byte {
		cp := append([]byte(nil), blob...)
		return fn(cp)
	}
	cases := map[string][]byte{
		"empty":       nil,
		"truncated":   blob[:chunkResumeHeaderLen-1],
		"bad magic":   mut(func(b []byte) []byte { b[0] = 'X'; return b }),
		"bad version": mut(func(b []byte) []byte { b[4] = 9; return b }),
		"zero total": mut(func(b []byte) []byte {
			binary.BigEndian.PutUint64(b[5:13], 0)
			return b
		}),
		"huge chunk": mut(func(b []byte) []byte {
			binary.BigEndian.PutUint64(b[13:21], 1<<30)
			return b
		}),
		"short bitmap": blob[:len(blob)-1],
		"probe too long": mut(func(b []byte) []byte {
			binary.BigEndian.PutUint64(b[29:37], chunkProbeBytes+1)
			return b
		}),
		"probe out of bounds": mut(func(b []byte) []byte {
			binary.BigEndian.PutUint64(b[21:29], uint64(6<<20-10))
			binary.BigEndian.PutUint64(b[29:37], 64)
			return b
		}),
		"stray high bits": mut(func(b []byte) []byte { b[len(b)-1] |= 0x80; return b }),
	}
	for name, in := range cases {
		if _, err := UnmarshalChunkResumeState(in); err == nil {
			t.Errorf("%s: expected error, got nil", name)
		}
	}
}

func TestDownloadChunkedResumesDoneChunks(t *testing.T) {
	const chunk = int64(1 << 20)
	data := makePayload(4 << 20)
	ts := &rangeTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	st := NewChunkResumeState(int64(len(data)), chunk)
	st.Mark(0)
	st.Mark(1)
	sum := sha256.Sum256(data[:chunkProbeBytes])
	st.SetProbe(0, sum[:])

	w := newMemWriterAt(len(data))
	copy(w.buf[:2<<20], data[:2<<20]) // chunks 0,1 already on disk

	var calls int
	var lastDone, lastExpected int64
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client:    srv.Client(),
		URL:       srv.URL,
		Total:     int64(len(data)),
		ChunkSize: chunk,
		Workers:   2,
		Resume:    st,
		Progress: func(done, expected int64) {
			calls++
			lastDone, lastExpected = done, expected
		},
	})
	if err != nil {
		t.Fatalf("DownloadChunked: %v", err)
	}
	if n != int64(len(data)) || lastDone != int64(len(data)) || lastExpected != int64(len(data)) {
		t.Fatalf("n=%d lastDone=%d expected=%d", n, lastDone, lastExpected)
	}
	if calls != 2 {
		t.Fatalf("progress calls=%d want 2 (only chunks 2,3 fetched)", calls)
	}
	if !bytes.Equal(w.buf, data) {
		t.Fatal("payload mismatch after resume")
	}
	if !st.Complete() {
		t.Fatal("state should be complete")
	}
	ts.mu.Lock()
	hdrs := append([]string(nil), ts.rangeHdrs...)
	ts.mu.Unlock()
	if len(hdrs) != 3 {
		t.Fatalf("range requests=%v want probe + chunks 2,3 (3 requests)", hdrs)
	}
	if hdrs[0] != "bytes=0-65535" {
		t.Fatalf("first request=%q want probe bytes=0-65535", hdrs[0])
	}
	for _, h := range hdrs[1:] {
		if strings.HasPrefix(h, "bytes=0-") || strings.HasPrefix(h, "bytes=1048576-") {
			t.Fatalf("completed chunk re-fetched: %q", h)
		}
	}
}

func TestDownloadChunkedResumeProbeMismatch(t *testing.T) {
	const chunk = int64(1 << 20)
	data := makePayload(4 << 20)
	ts := &rangeTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	st := NewChunkResumeState(int64(len(data)), chunk)
	st.Mark(0)
	wrong := data[:chunkProbeBytes]
	wrong = append([]byte(nil), wrong...)
	wrong[0] ^= 0xFF
	sum := sha256.Sum256(wrong)
	st.SetProbe(0, sum[:])

	w := newMemWriterAt(len(data))
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client:    srv.Client(),
		URL:       srv.URL,
		Total:     int64(len(data)),
		ChunkSize: chunk,
		Workers:   4,
		Resume:    st,
	})
	if !errors.Is(err, ErrResumeMismatch) {
		t.Fatalf("err=%v want ErrResumeMismatch", err)
	}
	if n != 0 {
		t.Fatalf("n=%d want 0 on mismatch", n)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.rangeHdrs) != 1 || ts.rangeHdrs[0] != "bytes=0-65535" {
		t.Fatalf("expected only the probe request, got %v", ts.rangeHdrs)
	}
}

func TestDownloadChunkedResumeCapturesProbe(t *testing.T) {
	const chunk = int64(1 << 20)
	data := makePayload(4 << 20)
	ts := &rangeTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	st := NewChunkResumeState(int64(len(data)), chunk)
	st.Mark(0) // legacy progress without a fingerprint

	w := newMemWriterAt(len(data))
	copy(w.buf[:chunk], data[:chunk])
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client:    srv.Client(),
		URL:       srv.URL,
		Total:     int64(len(data)),
		ChunkSize: chunk,
		Workers:   1,
		Resume:    st,
	})
	if err != nil || n != int64(len(data)) || !bytes.Equal(w.buf, data) {
		t.Fatalf("n=%d err=%v equal=%v", n, err, bytes.Equal(w.buf, data))
	}
	off, plen, gotSum, ok := st.Probe()
	if !ok || off != chunk || plen != chunkProbeBytes {
		t.Fatalf("probe=(%d,%d,%v) want off=%d len=%d", off, plen, ok, chunk, chunkProbeBytes)
	}
	if want := sha256.Sum256(data[chunk : chunk+chunkProbeBytes]); gotSum != want {
		t.Fatal("captured probe hash does not match payload")
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.rangeHdrs) != 3 {
		t.Fatalf("requests=%v want chunks 1,2,3 only", ts.rangeHdrs)
	}
}

func TestDownloadChunkedResumeAllDoneOnlyProbes(t *testing.T) {
	const chunk = int64(1 << 20)
	data := makePayload(2 << 20)
	ts := &rangeTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	st := NewChunkResumeState(int64(len(data)), chunk)
	st.Mark(0)
	st.Mark(1)
	sum := sha256.Sum256(data[:chunkProbeBytes])
	st.SetProbe(0, sum[:])

	w := newMemWriterAt(len(data))
	copy(w.buf, data)
	n, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client:    srv.Client(),
		URL:       srv.URL,
		Total:     int64(len(data)),
		ChunkSize: chunk,
		Workers:   4,
		Resume:    st,
	})
	if err != nil || n != int64(len(data)) {
		t.Fatalf("n=%d err=%v", n, err)
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if len(ts.rangeHdrs) != 1 || ts.rangeHdrs[0] != "bytes=0-65535" {
		t.Fatalf("all-done resume should only verify the probe, got %v", ts.rangeHdrs)
	}
}

func TestDownloadChunkedResumeGeometryMismatch(t *testing.T) {
	st := NewChunkResumeState(4<<20, 1<<20)
	w := newMemWriterAt(5 << 20)
	_, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		URL:       "http://127.0.0.1:1/never",
		Total:     5 << 20,
		ChunkSize: 1 << 20,
		Workers:   2,
		Resume:    st,
	})
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err=%v want geometry mismatch error", err)
	}
}

func TestDownloadChunkedResumeObjectChanged(t *testing.T) {
	const chunk = int64(256 << 10)
	data := makePayload(2 << 20)
	ts := &rangeTestServer{data: data, badTotal: true}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()

	st := NewChunkResumeState(int64(len(data)), chunk)
	w := newMemWriterAt(len(data))
	_, err := DownloadChunked(context.Background(), w, ChunkedOptions{
		Client:    srv.Client(),
		URL:       srv.URL,
		Total:     int64(len(data)),
		ChunkSize: chunk,
		Workers:   2,
		Resume:    st,
	})
	if !errors.Is(err, ErrObjectChanged) {
		t.Fatalf("err=%v want ErrObjectChanged", err)
	}
}

// BenchmarkDownloadChunkedResume measures finishing an 8 MiB download whose first half was
// already completed in an earlier attempt (4 workers, loopback).
func BenchmarkDownloadChunkedResume(b *testing.B) {
	const chunk = int64(1 << 20)
	data := makePayload(8 << 20)
	ts := &rangeTestServer{data: data}
	srv := httptest.NewServer(ts.handler())
	defer srv.Close()
	client := srv.Client()
	w := newMemWriterAt(len(data))
	probeSum := sha256.Sum256(data[:chunkProbeBytes])
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st := NewChunkResumeState(int64(len(data)), chunk)
		for idx := 0; idx < 4; idx++ {
			st.Mark(idx)
		}
		st.SetProbe(0, probeSum[:])
		if _, err := DownloadChunked(context.Background(), w, ChunkedOptions{
			Client: client, URL: srv.URL, Total: int64(len(data)), ChunkSize: chunk, Workers: 4, Resume: st,
		}); err != nil {
			b.Fatal(err)
		}
	}
}
