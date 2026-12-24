package mp4

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	chunkResumeMagic   = "NCR1"
	chunkResumeVersion = 1
	// chunkProbeBytes is how much of a completed chunk is fingerprinted (SHA-256) so a later
	// resume can prove the remote object is unchanged with a single small closed-range request.
	chunkProbeBytes = 64 * 1024
	// chunkResumeHeaderLen = magic(4) + version(1) + total(8) + chunkSize(8) + probeOff(8) +
	// probeLen(8) + sha256(32).
	chunkResumeHeaderLen = 4 + 1 + 8 + 8 + 8 + 8 + sha256.Size
)

var (
	// ErrResumeMismatch signals that the remote object's content fingerprint differs from the
	// saved resume state (the file changed or a different object is now served at the URL).
	// Callers must discard saved progress and start over instead of stitching two files.
	ErrResumeMismatch = errors.New("mp4: remote object does not match saved resume state")

	// ErrObjectChanged signals that the upstream object size changed mid-download.
	ErrObjectChanged = errors.New("mp4: upstream object size changed during download")
)

// ChunkResumeState records which chunks of a chunked download were already written to disk
// plus a cheap content fingerprint, so an interrupted download can resume from the completed
// chunks instead of re-fetching them.
//
// The bitmap is only a few hundred bytes even for multi-gigabyte files, and all mutations are
// guarded by a mutex so workers can mark chunks concurrently.
type ChunkResumeState struct {
	Total     int64 // total object size in bytes
	ChunkSize int64 // closed-range window size used for every chunk
	ProbeOff  int64 // offset of the fingerprinted window (start of a completed chunk)
	ProbeLen  int64 // fingerprinted window length (0 = no fingerprint yet)
	ProbeHash [sha256.Size]byte

	mu   sync.Mutex
	bits []byte
	done int64
}

// NewChunkResumeState allocates an empty resume state for total/ChunkSize.
func NewChunkResumeState(total, chunkSize int64) *ChunkResumeState {
	if total < 0 {
		total = 0
	}
	if chunkSize <= 0 {
		chunkSize = defaultRangeChunk
	}
	n := (total + chunkSize - 1) / chunkSize
	return &ChunkResumeState{
		Total:     total,
		ChunkSize: chunkSize,
		bits:      make([]byte, (n+7)/8),
	}
}

func (s *ChunkResumeState) chunkCount() int {
	if s.Total <= 0 || s.ChunkSize <= 0 {
		return 0
	}
	return int((s.Total + s.ChunkSize - 1) / s.ChunkSize)
}

// ChunkCount returns the number of chunks in the object.
func (s *ChunkResumeState) ChunkCount() int { return s.chunkCount() }

func (s *ChunkResumeState) bitSetLocked(idx int) bool {
	return s.bits[idx>>3]&(1<<uint(idx&7)) != 0
}

// IsDone reports whether chunk idx was already written.
func (s *ChunkResumeState) IsDone(idx int) bool {
	if idx < 0 || idx >= s.chunkCount() {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bitSetLocked(idx)
}

// Mark records chunk idx as written. Marking the same chunk twice is a no-op.
func (s *ChunkResumeState) Mark(idx int) {
	if idx < 0 || idx >= s.chunkCount() {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bitSetLocked(idx) {
		return
	}
	s.bits[idx>>3] |= 1 << uint(idx&7)
	s.done++
}

// DoneChunks returns how many chunks are marked done.
func (s *ChunkResumeState) DoneChunks() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done
}

// Complete reports whether every chunk is marked done.
func (s *ChunkResumeState) Complete() bool {
	n := int64(s.chunkCount())
	return n > 0 && s.DoneChunks() == n
}

// DoneBytes returns the number of bytes represented by completed chunks.
func (s *ChunkResumeState) DoneBytes() int64 {
	n := s.chunkCount()
	if n == 0 {
		return 0
	}
	s.mu.Lock()
	done := s.done
	lastDone := s.bitSetLocked(n - 1)
	s.mu.Unlock()
	total := done * s.ChunkSize
	if lastDone {
		lastLen := s.Total - int64(n-1)*s.ChunkSize
		total -= s.ChunkSize - lastLen
	}
	return total
}

// HighWater returns the end offset (exclusive) of the highest completed chunk, or 0 when no
// chunk is done. A resume must verify the on-disk file is at least this large, otherwise the
// bitmap claims data the file no longer holds.
func (s *ChunkResumeState) HighWater() int64 {
	n := s.chunkCount()
	if n == 0 {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := n - 1; i >= 0; i-- {
		if s.bitSetLocked(i) {
			end := int64(i+1) * s.ChunkSize
			if end > s.Total {
				end = s.Total
			}
			return end
		}
	}
	return 0
}

// HasProbe reports whether a content fingerprint was captured.
func (s *ChunkResumeState) HasProbe() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ProbeLen > 0
}

// Probe returns the saved fingerprint window and digest.
func (s *ChunkResumeState) Probe() (off, n int64, sum [sha256.Size]byte, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ProbeOff, s.ProbeLen, s.ProbeHash, s.ProbeLen > 0
}

// SetProbe stores the fingerprint of the window [off, off+len(sumBytes)) unless one was
// already captured (first writer wins).
func (s *ChunkResumeState) SetProbe(off int64, sum []byte) {
	if len(sum) != sha256.Size {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ProbeLen > 0 {
		return
	}
	s.ProbeOff = off
	s.ProbeLen = chunkProbeBytes
	if off+s.ProbeLen > s.Total {
		s.ProbeLen = s.Total - off
	}
	if s.ProbeLen <= 0 {
		s.ProbeLen = 0
		return
	}
	copy(s.ProbeHash[:], sum)
}

// MarshalBinary encodes the state into a compact, versioned byte slice:
// magic(4) | version(1) | total(8) | chunkSize(8) | probeOff(8) | probeLen(8) | sha256(32) | bitmap.
func (s *ChunkResumeState) MarshalBinary() ([]byte, error) {
	if s.Total <= 0 || s.ChunkSize <= 0 {
		return nil, errors.New("mp4: invalid resume state")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.bits) != (s.chunkCount()+7)/8 {
		return nil, errors.New("mp4: invalid resume bitmap size")
	}
	out := make([]byte, chunkResumeHeaderLen+len(s.bits))
	copy(out[0:4], chunkResumeMagic)
	out[4] = chunkResumeVersion
	binary.BigEndian.PutUint64(out[5:13], uint64(s.Total))
	binary.BigEndian.PutUint64(out[13:21], uint64(s.ChunkSize))
	binary.BigEndian.PutUint64(out[21:29], uint64(s.ProbeOff))
	binary.BigEndian.PutUint64(out[29:37], uint64(s.ProbeLen))
	copy(out[37:37+sha256.Size], s.ProbeHash[:])
	copy(out[chunkResumeHeaderLen:], s.bits)
	return out, nil
}

// UnmarshalChunkResumeState decodes a state produced by MarshalBinary and validates every
// field so a corrupt or truncated state file is rejected instead of causing a bad resume.
func UnmarshalChunkResumeState(b []byte) (*ChunkResumeState, error) {
	if len(b) < chunkResumeHeaderLen {
		return nil, errors.New("mp4: resume state too short")
	}
	if string(b[0:4]) != chunkResumeMagic {
		return nil, errors.New("mp4: bad resume state magic")
	}
	if b[4] != chunkResumeVersion {
		return nil, fmt.Errorf("mp4: unsupported resume state version %d", b[4])
	}
	total := int64(binary.BigEndian.Uint64(b[5:13]))
	chunkSize := int64(binary.BigEndian.Uint64(b[13:21]))
	probeOff := int64(binary.BigEndian.Uint64(b[21:29]))
	probeLen := int64(binary.BigEndian.Uint64(b[29:37]))
	if total <= 0 || chunkSize <= 0 || chunkSize > 64<<20 {
		return nil, errors.New("mp4: invalid resume state geometry")
	}
	n := (total + chunkSize - 1) / chunkSize
	wantBits := (n + 7) / 8
	bitmap := b[chunkResumeHeaderLen:]
	if int64(len(bitmap)) != wantBits {
		return nil, fmt.Errorf("mp4: resume bitmap size %d != %d", len(bitmap), wantBits)
	}
	if probeLen < 0 || probeLen > chunkProbeBytes {
		return nil, errors.New("mp4: invalid resume probe length")
	}
	if probeLen > 0 && (probeOff < 0 || probeOff+probeLen > total) {
		return nil, errors.New("mp4: resume probe outside object bounds")
	}
	if probeLen == 0 {
		probeOff = 0
	}
	// Reject set bits beyond the last chunk (corrupt bitmap from a different geometry).
	if rem := n & 7; rem != 0 {
		if tail := bitmap[len(bitmap)-1]; tail>>uint(rem) != 0 {
			return nil, errors.New("mp4: resume bitmap has stray high bits")
		}
	}
	st := &ChunkResumeState{
		Total:     total,
		ChunkSize: chunkSize,
		ProbeOff:  probeOff,
		ProbeLen:  probeLen,
		bits:      append([]byte(nil), bitmap...),
	}
	copy(st.ProbeHash[:], b[37:37+sha256.Size])
	for i := int64(0); i < n; i++ {
		if st.bitSetLocked(int(i)) {
			st.done++
		}
	}
	return st, nil
}

// verifyResumeProbe re-fetches the saved fingerprint window with a closed range request and
// compares it to the stored SHA-256. It returns ErrResumeMismatch when the remote content
// changed, ErrRangeUnsupported / ErrChunkedThrottled like the chunk fetcher, and retries
// transient failures (transport errors, 5xx, truncated bodies).
func verifyResumeProbe(ctx context.Context, client *http.Client, rawURL string, header http.Header, total, off, n int64, want [sha256.Size]byte) error {
	if n <= 0 {
		return nil
	}
	end := off + n - 1
	if end >= total {
		end = total - 1
	}
	wantN := end - off + 1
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
				return ctx.Err()
			case <-timer.C:
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return err
		}
		req.Header = header.Clone()
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", off, end))
		resp, err := client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			lastErr = err
			continue
		}
		switch resp.StatusCode {
		case http.StatusPartialContent:
			s, e, tot, ok := parseContentRange(resp.Header.Get("Content-Range"))
			if !ok || s != off || e < s || e > end {
				resp.Body.Close()
				return fmt.Errorf("mp4: unexpected Content-Range %q for probe %d-%d", resp.Header.Get("Content-Range"), off, end)
			}
			if tot > 0 && total > 0 && tot != total {
				resp.Body.Close()
				return fmt.Errorf("%w (%d != %d)", ErrObjectChanged, tot, total)
			}
			h := sha256.New()
			got, rerr := io.CopyN(h, resp.Body, wantN)
			_, _ = io.CopyN(io.Discard, resp.Body, 1) // detect oversized body (should be exactly wantN)
			resp.Body.Close()
			if rerr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				lastErr = fmt.Errorf("mp4: short probe body: got %d of %d bytes: %w", got, wantN, rerr)
				continue
			}
			var sum [sha256.Size]byte
			copy(sum[:], h.Sum(nil))
			if sum != want {
				return ErrResumeMismatch
			}
			return nil
		case http.StatusOK:
			_, _ = io.CopyN(io.Discard, resp.Body, 128)
			resp.Body.Close()
			return ErrRangeUnsupported
		default:
			status := resp.StatusCode
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 120))
			resp.Body.Close()
			if status == http.StatusTooManyRequests {
				return ErrChunkedThrottled
			}
			lastErr = fmt.Errorf("mp4: probe range %d-%d returned HTTP %d (body=%q)", off, end, status, strings.TrimSpace(string(snippet)))
			if status >= 500 {
				continue
			}
			return lastErr
		}
	}
	return fmt.Errorf("mp4: resume probe failed after %d attempts: %w", chunkMaxAttempts, lastErr)
}
