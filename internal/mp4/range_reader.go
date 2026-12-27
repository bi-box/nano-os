package mp4

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RangeReader presents a sequential io.Reader over an HTTP resource while issuing bounded
// CLOSED byte-range requests (bytes=start-end) under the hood.
//
// Why this exists:
//   - Some CDNs (e.g. Bilibili overseas Akamai/EdgeOne DASH mirrors) reject plain GET and
//     open-ended ranges (bytes=0-) with 403/anti-bot pages, but serve closed ranges normally.
//   - Streaming closed ranges sequentially gives identical sequential semantics to a single
//     stream, keeps memory constant (only the active response body is open), and lets us learn
//     the total size from the first Content-Range header.
//   - If the server ignores Range (200) or rejects it (403/405/416/501), it transparently falls
//     back to a plain GET stream.
type RangeReader struct {
	ctx       context.Context
	client    *http.Client
	url       string
	header    http.Header
	chunkSize int64

	pos        int64
	total      int64 // -1 if unknown
	cur        io.ReadCloser
	curRemain  int64 // bytes remaining in current chunk, -1 when single/whole-body stream
	single     bool
	done       bool
	retryPos   int64
	posRetries int
}

// 1 MiB closed-range windows: B站 overseas CDN requires closed ranges, and Google's
// ANDROID 20.x googlevideo signed URLs answer 403 to any Range > 1 MiB (or open-ended/GET).
// Measured on the Dallas target: 0-1048575 -> 206 @28 MB/s, 0-2097151 -> 403.
const defaultRangeChunk = 1 << 20

func OpenRangeReader(ctx context.Context, client *http.Client, rawURL string, header http.Header, chunkSize int64) (*RangeReader, int64, error) {
	return OpenRangeReaderFrom(ctx, client, rawURL, header, chunkSize, 0)
}

// OpenRangeReaderFrom starts a bounded closed-range stream at startOffset (used for
// YouTube Range passthrough without ever sending an open-ended Range upstream).
func OpenRangeReaderFrom(ctx context.Context, client *http.Client, rawURL string, header http.Header, chunkSize, startOffset int64) (*RangeReader, int64, error) {
	if client == nil {
		client = http.DefaultClient
	}
	if chunkSize <= 0 {
		chunkSize = defaultRangeChunk
	}
	if startOffset < 0 {
		startOffset = 0
	}
	r := &RangeReader{
		ctx:       ctx,
		client:    client,
		url:       rawURL,
		chunkSize: chunkSize,
		pos:       startOffset,
		total:     -1,
	}
	if header != nil {
		r.header = header.Clone()
	} else {
		r.header = http.Header{}
	}
	if r.header.Get("Accept") == "" {
		r.header.Set("Accept", "*/*")
	}

	resp, err := r.doRange(startOffset, startOffset+chunkSize-1)
	if err != nil {
		return nil, -1, err
	}
	if resp.StatusCode == http.StatusPartialContent {
		start, end, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if ok && start == startOffset {
			r.total = total
			r.cur = resp.Body
			r.curRemain = end - start + 1
			return r, r.total, nil
		}
		resp.Body.Close()
		// Unparseable 206: fall back to plain GET below.
	} else if resp.StatusCode == http.StatusOK {
		r.cur = resp.Body
		r.single = true
		r.curRemain = -1
		if resp.ContentLength >= 0 {
			r.total = resp.ContentLength
		}
		return r, r.total, nil
	} else {
		status := resp.StatusCode
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		resp.Body.Close()
		if status != http.StatusForbidden && status != http.StatusMethodNotAllowed &&
			status != http.StatusRequestedRangeNotSatisfiable && status != http.StatusNotImplemented {
			return nil, -1, fmt.Errorf("mp4: upstream %s returned HTTP %d (body=%q)", rawURL, status, strings.TrimSpace(string(snippet)))
		}
		// Fall through to plain GET fallback.
	}

	// Fallback: plain GET (for servers that reject Range entirely).
	resp2, err := r.doPlain()
	if err != nil {
		return nil, -1, err
	}
	if resp2.StatusCode != http.StatusOK && resp2.StatusCode != http.StatusPartialContent {
		snippet, _ := io.ReadAll(io.LimitReader(resp2.Body, 200))
		resp2.Body.Close()
		return nil, -1, fmt.Errorf("mp4: upstream %s returned HTTP %d (body=%q)", rawURL, resp2.StatusCode, strings.TrimSpace(string(snippet)))
	}
	r.cur = resp2.Body
	r.single = true
	r.curRemain = -1
	if resp2.ContentLength >= 0 {
		r.total = resp2.ContentLength
	}
	return r, r.total, nil
}

func (r *RangeReader) doRange(start, end int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header = r.header.Clone()
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	return r.client.Do(req)
}

func (r *RangeReader) doPlain() (*http.Response, error) {
	req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header = r.header.Clone()
	req.Header.Del("Range")
	return r.client.Do(req)
}

// nextChunk fetches the next closed range window, retrying transient upstream failures
// (network errors, 429, 5xx) with short backoff. Live merged streams have no SaveToFile
// auto-resume, so a single transient CDN hiccup must not kill the whole stream.
func (r *RangeReader) nextChunk() error {
	if r.total >= 0 && r.pos >= r.total {
		r.done = true
		return io.EOF
	}
	end := r.pos + r.chunkSize - 1
	if r.total > 0 && end >= r.total {
		end = r.total - 1
	}
	const maxAttempts = 4
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := time.Duration(80<<(attempt-1)) * time.Millisecond // 80,160,320ms
			timer := time.NewTimer(delay)
			select {
			case <-r.ctx.Done():
				timer.Stop()
				return r.ctx.Err()
			case <-timer.C:
			}
		}
		resp, err := r.doRange(r.pos, end)
		if err != nil {
			lastErr = err
			continue // transient transport error
		}
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			resp.Body.Close()
			r.done = true
			return io.EOF
		}
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
			resp.Body.Close()
			lastErr = fmt.Errorf("mp4: range %d-%d returned HTTP %d (body=%q)", r.pos, end, resp.StatusCode, strings.TrimSpace(string(snippet)))
			continue
		}
		if resp.StatusCode != http.StatusPartialContent {
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
			resp.Body.Close()
			return fmt.Errorf("mp4: range %d-%d returned HTTP %d (body=%q)", r.pos, end, resp.StatusCode, strings.TrimSpace(string(snippet)))
		}
		start, e, total, ok := parseContentRange(resp.Header.Get("Content-Range"))
		if !ok || start != r.pos || e < start {
			resp.Body.Close()
			return fmt.Errorf("mp4: unexpected Content-Range %q for requested offset %d", resp.Header.Get("Content-Range"), r.pos)
		}
		if total > 0 {
			r.total = total
		}
		r.cur = resp.Body
		r.curRemain = e - start + 1
		return nil
	}
	if errors.Is(lastErr, context.Canceled) || errors.Is(lastErr, context.DeadlineExceeded) {
		return lastErr
	}
	return fmt.Errorf("mp4: range %d-%d failed after %d attempts: %w", r.pos, end, maxAttempts, lastErr)
}

func (r *RangeReader) recoverChunk(cause error) error {
	if r.cur != nil {
		_ = r.cur.Close()
		r.cur = nil
	}
	if r.ctx.Err() != nil {
		return r.ctx.Err()
	}
	const maxPosRetries = 3
	if r.retryPos == r.pos {
		r.posRetries++
	} else {
		r.retryPos = r.pos
		r.posRetries = 1
	}
	if r.posRetries > maxPosRetries {
		return cause
	}
	delay := time.Duration(80<<(r.posRetries-1)) * time.Millisecond
	timer := time.NewTimer(delay)
	select {
	case <-r.ctx.Done():
		timer.Stop()
		return r.ctx.Err()
	case <-timer.C:
	}
	return r.nextChunk()
}

func (r *RangeReader) Read(p []byte) (int, error) {
	for {
		if r.done {
			return 0, io.EOF
		}
		if r.cur == nil {
			if r.single {
				return 0, io.EOF
			}
			if err := r.nextChunk(); err != nil {
				return 0, err
			}
			continue
		}
		if r.curRemain == 0 {
			_ = r.cur.Close()
			r.cur = nil
			if err := r.nextChunk(); err != nil {
				return 0, err
			}
			continue
		}
		if r.curRemain > 0 && int64(len(p)) > r.curRemain {
			p = p[:r.curRemain]
		}
		n, err := r.cur.Read(p)
		r.pos += int64(n)
		if r.curRemain > 0 {
			r.curRemain -= int64(n)
		}
		if n > 0 {
			if err == io.EOF {
				if r.curRemain == 0 {
					// Exact chunk boundary; next Read call opens the next chunk.
					return n, nil
				}
				if r.single {
					r.done = true
					return n, nil
				}
				// Mid-chunk drop after returning partial bytes: close broken body so the
				// next Read resumes seamlessly at the exact new r.pos via closed Range.
				_ = r.cur.Close()
				r.cur = nil
				return n, nil
			}
			if err != nil && !r.single && r.ctx.Err() == nil {
				_ = r.cur.Close()
				r.cur = nil
				return n, nil
			}
			return n, err
		}
		if err == io.EOF {
			if r.single {
				r.done = true
				return 0, io.EOF
			}
			if r.curRemain == 0 {
				_ = r.cur.Close()
				r.cur = nil
				if err := r.nextChunk(); err != nil {
					return 0, err
				}
				continue
			}
			if rerr := r.recoverChunk(io.ErrUnexpectedEOF); rerr != nil {
				return 0, rerr
			}
			continue
		}
		if err != nil {
			if !r.single && r.ctx.Err() == nil {
				if rerr := r.recoverChunk(err); rerr != nil {
					return 0, rerr
				}
				continue
			}
			return 0, err
		}
	}
}

func (r *RangeReader) Close() error {
	r.done = true
	if r.cur != nil {
		err := r.cur.Close()
		r.cur = nil
		return err
	}
	return nil
}

// ParseContentRange parses an HTTP Content-Range header ("bytes start-end/total"; total is
// -1 when "*" or unparsable). It is exported so downloaders can validate resume offsets.
func ParseContentRange(h string) (start, end, total int64, ok bool) {
	return parseContentRange(h)
}

// parseContentRange parses "bytes start-end/total" (total may be "*").
func parseContentRange(h string) (start, end, total int64, ok bool) {
	h = strings.TrimSpace(h)
	if !strings.HasPrefix(h, "bytes ") {
		return 0, 0, 0, false
	}
	rest := strings.TrimPrefix(h, "bytes ")
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return 0, 0, 0, false
	}
	rangePart, totalPart := rest[:slash], rest[slash+1:]
	dash := strings.IndexByte(rangePart, '-')
	if dash < 0 {
		return 0, 0, 0, false
	}
	s, e1 := strconv.ParseInt(rangePart[:dash], 10, 64)
	e, e2 := strconv.ParseInt(rangePart[dash+1:], 10, 64)
	if e1 != nil || e2 != nil || e < s {
		return 0, 0, 0, false
	}
	t := int64(-1)
	if totalPart != "*" {
		if tv, err := strconv.ParseInt(totalPart, 10, 64); err == nil {
			t = tv
		}
	}
	return s, e, t, true
}
