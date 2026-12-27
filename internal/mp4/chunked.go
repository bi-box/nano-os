package mp4

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrRangeUnsupported signals that the upstream ignored or rejected closed byte ranges
// (e.g. answered 200 to a Range request, or a 1-byte range probe did not return 206).
// Callers should fall back to a plain sequential stream.
var ErrRangeUnsupported = errors.New("mp4: upstream does not honor closed byte ranges")

// ErrChunkedThrottled signals that the upstream rate-limited parallel range requests
// (HTTP 429). Workers abort immediately without retrying so the caller can fall back to a
// single sequential connection instead of aggravating the limiter.
var ErrChunkedThrottled = errors.New("mp4: upstream rate-limited parallel range requests (HTTP 429)")

const (
	chunkMaxAttempts   = 4
	chunkCopyBufBytes  = 32 * 1024
	chunkMaxWorkers    = 8
	chunkRetryBaseWait = 100 * time.Millisecond
)

// ChunkedOptions configures DownloadChunked.
type ChunkedOptions struct {
	Client    *http.Client
	URL       string
	Header    http.Header
	Total     int64 // known object size in bytes; must be > 0
	ChunkSize int64 // closed-range window size; defaults to 1 MiB
	Workers   int   // parallel range workers, clamped to 1..8
	// Resume, when non-nil, resumes an interrupted download: chunks already marked done are
	// never re-requested, the returned byte count includes them, and Progress reports
	// cumulative bytes. If the state carries a content fingerprint, DownloadChunked first
	// re-fetches that small closed range and returns ErrResumeMismatch when the remote object
	// changed, so stale progress is never stitched onto a new file. The caller owns the
	// state and is responsible for persisting it.
	Resume *ChunkResumeState
	// Progress is called after each completed chunk with the cumulative bytes downloaded
	// (including resumed chunks) and the expected byte count (Total). It may be invoked from
	// multiple worker goroutines concurrently.
	Progress func(done, expected int64)
}

// DownloadChunked fetches the object in closed byte-range windows (bytes=start-end) with
// N parallel workers and writes every chunk straight to w at its final offset.
//
// Memory stays flat regardless of file size: each worker only holds one 32 KiB copy buffer
// plus the HTTP transport's read buffers; chunk bodies are streamed to disk with WriteAt
// instead of being buffered. A failed chunk is retried in place (WriteAt is idempotent).
// Closed ranges are mandatory: B站 overseas CDN and Google googlevideo both reject
// open-ended ranges, and both cap a single Range window at 1 MiB (see range_reader.go).
func DownloadChunked(ctx context.Context, w io.WriterAt, o ChunkedOptions) (int64, error) {
	if w == nil {
		return 0, errors.New("mp4: nil WriterAt")
	}
	if o.Total <= 0 {
		return 0, errors.New("mp4: chunked download requires a known total size")
	}
	if o.Client == nil {
		o.Client = http.DefaultClient
	}
	if o.ChunkSize <= 0 {
		o.ChunkSize = defaultRangeChunk
	}
	if o.Workers <= 0 {
		o.Workers = 1
	}
	if o.Workers > chunkMaxWorkers {
		o.Workers = chunkMaxWorkers
	}

	totalChunks := (o.Total + o.ChunkSize - 1) / o.ChunkSize
	workers := o.Workers
	if int64(workers) > totalChunks {
		workers = int(totalChunks)
	}

	cctx, cancel := context.WithCancel(ctx)
	defer cancel()

	header := http.Header{}
	if o.Header != nil {
		header = o.Header.Clone()
	}
	if header.Get("Accept") == "" {
		header.Set("Accept", "*/*")
	}

	resume := o.Resume
	if resume != nil {
		if resume.Total != o.Total || resume.ChunkSize != o.ChunkSize {
			return 0, fmt.Errorf("mp4: resume state geometry (%d/%d) does not match request (%d/%d)",
				resume.Total, resume.ChunkSize, o.Total, o.ChunkSize)
		}
		if off, n, sum, ok := resume.Probe(); ok {
			if err := verifyResumeProbe(cctx, o.Client, o.URL, header, o.Total, off, n, sum); err != nil {
				if ctx.Err() != nil {
					return 0, ctx.Err()
				}
				return 0, err
			}
		}
	}

	var next atomic.Int64
	var written atomic.Int64
	var progressMu sync.Mutex
	if resume != nil {
		written.Store(resume.DoneBytes())
	}
	var firstErr error
	var errOnce sync.Once
	setErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			buf := make([]byte, chunkCopyBufBytes)
			for {
				if err := ctx.Err(); err != nil {
					setErr(err)
					return
				}
				if cctx.Err() != nil {
					return
				}
				idx := next.Add(1) - 1
				if idx >= totalChunks {
					return
				}
				if resume != nil && resume.IsDone(int(idx)) {
					continue
				}
				start := idx * o.ChunkSize
				end := start + o.ChunkSize - 1
				if end >= o.Total {
					end = o.Total - 1
				}
				// Fingerprint the first probe-sized window of one chunk (first writer wins) so a
				// later resume can verify the remote object without re-downloading the file.
				hashPrefix := 0
				if resume != nil && !resume.HasProbe() {
					hashPrefix = int(end - start + 1)
					if hashPrefix > chunkProbeBytes {
						hashPrefix = chunkProbeBytes
					}
				}
				n, sum, err := fetchRangeChunk(cctx, o.Client, o.URL, header, start, end, o.Total, w, buf, hashPrefix)
				if err != nil {
					if ctx.Err() != nil {
						setErr(ctx.Err())
						return
					}
					if cctx.Err() != nil {
						return // a sibling already recorded the first error
					}
					setErr(err)
					return
				}
				if resume != nil {
					if len(sum) > 0 {
						resume.SetProbe(start, sum)
					}
					resume.Mark(int(idx))
				}
				if o.Progress != nil {
					progressMu.Lock()
					done := written.Add(n)
					o.Progress(done, o.Total)
					progressMu.Unlock()
				} else {
					written.Add(n)
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return written.Load(), firstErr
	}
	return written.Load(), nil
}

// fetchRangeChunk downloads exactly [start,end] into w at offset start, retrying transient
// failures (transport errors, 429, 5xx, truncated bodies) with bounded backoff. When
// hashPrefix > 0 it also returns the SHA-256 of the first hashPrefix bytes of the chunk.
func fetchRangeChunk(ctx context.Context, client *http.Client, rawURL string, header http.Header, start, end, total int64, w io.WriterAt, buf []byte, hashPrefix int) (int64, []byte, error) {
	want := end - start + 1
	var lastErr error
	for attempt := 0; attempt < chunkMaxAttempts; attempt++ {
		if attempt > 0 {
			delay := chunkRetryBaseWait << (attempt - 1)
			if delay > time.Second {
				delay = time.Second
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return 0, nil, ctx.Err()
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return 0, nil, err
		}
		req.Header = header.Clone()
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return 0, nil, ctx.Err()
			}
			lastErr = err
			continue
		}
		switch resp.StatusCode {
		case http.StatusPartialContent:
			s, e, tot, ok := parseContentRange(resp.Header.Get("Content-Range"))
			if !ok || s != start || e < s || e > end {
				resp.Body.Close()
				return 0, nil, fmt.Errorf("mp4: unexpected Content-Range %q for range %d-%d", resp.Header.Get("Content-Range"), start, end)
			}
			if tot > 0 && total > 0 && tot != total {
				resp.Body.Close()
				return 0, nil, fmt.Errorf("%w (%d != %d)", ErrObjectChanged, tot, total)
			}
			var h hash.Hash
			if hashPrefix > 0 {
				h = sha256.New()
			}
			n, rerr := copyRangeToAt(w, start, resp.Body, buf, want, h, int64(hashPrefix))
			resp.Body.Close()
			if rerr != nil {
				if ctx.Err() != nil {
					return 0, nil, ctx.Err()
				}
				lastErr = rerr
				continue // truncated/slow body: retry this chunk from scratch (WriteAt is idempotent)
			}
			if h == nil {
				return n, nil, nil
			}
			return n, h.Sum(nil), nil
		case http.StatusOK:
			// Upstream ignored Range: abort immediately so the caller can use a plain stream.
			_, _ = io.CopyN(io.Discard, resp.Body, 128)
			resp.Body.Close()
			return 0, nil, ErrRangeUnsupported
		default:
			status := resp.StatusCode
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 120))
			resp.Body.Close()
			if status == http.StatusTooManyRequests {
				// Some CDNs (e.g. OVH proof mirrors) rate-limit per-IP concurrent range
				// requests. Retrying with N workers makes it worse: abort at once so the
				// caller can switch to a single sequential stream.
				return 0, nil, ErrChunkedThrottled
			}
			lastErr = fmt.Errorf("mp4: range %d-%d returned HTTP %d (body=%q)", start, end, status, strings.TrimSpace(string(snippet)))
			if status >= 500 {
				continue
			}
			return 0, nil, lastErr
		}
	}
	return 0, nil, fmt.Errorf("mp4: range %d-%d failed after %d attempts: %w", start, end, chunkMaxAttempts, lastErr)
}

// copyRangeToAt streams exactly want bytes from r to w at offset off using buf. When h is
// non-nil the first hashLimit bytes are also fed into it (single pass, no extra copy).
func copyRangeToAt(w io.WriterAt, off int64, r io.Reader, buf []byte, want int64, h hash.Hash, hashLimit int64) (int64, error) {
	var got int64
	var hashed int64
	for got < want {
		n, rerr := r.Read(buf)
		if n > 0 {
			if _, werr := w.WriteAt(buf[:n], off+got); werr != nil {
				return got, werr
			}
			if h != nil && hashed < hashLimit {
				take := int64(n)
				if hashed+take > hashLimit {
					take = hashLimit - hashed
				}
				h.Write(buf[:take])
				hashed += take
			}
			got += int64(n)
		}
		if rerr != nil {
			if rerr == io.EOF {
				if got < want {
					return got, fmt.Errorf("mp4: short range body: got %d of %d bytes: %w", got, want, io.ErrUnexpectedEOF)
				}
				return got, nil
			}
			return got, rerr
		}
	}
	return got, nil
}

// ProbeRangeTotal issues a single 1-byte closed range request (bytes=0-0) to learn the
// object size from Content-Range. It returns ErrRangeUnsupported when the upstream answers
// 200 or a 206 without a numeric total.
func ProbeRangeTotal(ctx context.Context, client *http.Client, rawURL string, header http.Header) (int64, error) {
	if client == nil {
		client = http.DefaultClient
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return -1, err
	}
	if header != nil {
		req.Header = header.Clone()
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "*/*")
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := client.Do(req)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	_, _ = io.CopyN(io.Discard, resp.Body, 64)
	if resp.StatusCode == http.StatusPartialContent {
		_, _, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if ok && total > 0 {
			return total, nil
		}
		return -1, ErrRangeUnsupported
	}
	if resp.StatusCode == http.StatusOK {
		return -1, ErrRangeUnsupported
	}
	return -1, fmt.Errorf("mp4: range probe returned HTTP %d", resp.StatusCode)
}
