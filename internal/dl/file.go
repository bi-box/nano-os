package dl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"nano/internal/core"
	"nano/internal/mp4"
)

// saveStallTimeout is how long a non-mux download body read may go without receiving
// any bytes before we close the upstream connection and reconnect via Range.
var saveStallTimeout = 25 * time.Second

// SaveToFile downloads a parsed option to destDir via a .part temporary file on disk.
// - Never touches tmpfs (/tmp); destination is an explicit disk directory.
// - Enforces a minimum free-disk watermark continuously during transfer.
// - Resumes single-stream downloads with HTTP Range when a .part file already exists.
func (s *Service) SaveToFile(ctx context.Context, input, optID, destDir, filename string, minFreeMB int, logf func(string, ...any)) (string, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if destDir == "" {
		destDir = "."
	}
	if minFreeMB <= 0 {
		minFreeMB = 128
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	free, err := core.DiskFree(destDir)
	if err != nil {
		return "", fmt.Errorf("cannot stat filesystem free space: %w", err)
	}
	if free < uint64(minFreeMB)<<20 {
		return "", fmt.Errorf("free disk space %s below safety watermark %d MiB; refusing download", core.FormatBytes(free), minFreeMB)
	}

	info, err := s.Parse(ctx, input)
	if err != nil {
		return "", err
	}
	var opt Option
	found := false
	if optID == "" {
		// Prefer universally playable H.264 mux/prog over AV1/VP9 so stock desktop/mobile
		// players always render video instead of playing audio-only.
		for _, o := range info.Options {
			if (o.Kind == "mux" || o.Kind == "prog") && (strings.Contains(o.Codec, "H.264") || strings.Contains(strings.ToLower(o.Codec), "avc1")) {
				opt = o
				found = true
				break
			}
		}
		if !found {
			for _, o := range info.Options {
				if o.Kind == "mux" || o.Kind == "prog" {
					opt = o
					found = true
					break
				}
			}
		}
		// Direct HTTP links only expose a single "http" option (no mux/prog), so pick it
		// instead of failing with "option \"\" not available".
		if !found {
			for _, o := range info.Options {
				if o.Kind == "http" {
					opt = o
					found = true
					break
				}
			}
		}
		if !found && len(info.Options) == 1 {
			opt = info.Options[0]
			found = true
		}
	} else {
		for _, o := range info.Options {
			if o.ID == optID {
				opt = o
				found = true
				break
			}
		}
	}
	if !found {
		return "", fmt.Errorf("option %q not available (run --info to list options)", optID)
	}

	plan := info.plans[opt.ID]
	if filename == "" {
		filename = plan.filename
	} else if filepath.Ext(filename) == "" {
		filename = filename + "." + opt.Ext
	}
	filename = core.SanitizeFilename(filename, 160)
	dest := filepath.Join(destDir, filename)
	part := dest + ".part"

	logf("目标: %s\n格式: %s (%s) 预计大小: %s\n", dest, opt.Label, opt.Kind, humanSize(opt.SizeBytes))

	const maxAttempts = 5
	start := time.Now()
	buf := make([]byte, 32*1024)
	var lastErr error
	refreshes := 0
	site, vid := ClassifyURL(ExtractURL(input))

	// Parallel closed-range download for eligible single-file options (non-YouTube, non-mux,
	// known size >= 4 MiB, no .part to resume). Falls through to the sequential loop below
	// whenever the upstream ignores Range or the option is ineligible.
	if workers := dlWorkers(); workers > 1 {
		if dest2, handled, cerr := s.saveChunked(ctx, info, opt, plan, part, dest, destDir, minFreeMB, workers, start, logf); handled {
			return dest2, cerr
		}
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, err)
		}

		// Determine resume offset from whatever is already on disk (only safe for non-mux streams).
		var resumeFrom int64
		if opt.Kind != "mux" {
			if st, err := os.Stat(part); err == nil && st.Size() > 0 {
				resumeFrom = st.Size()
			}
		}
		rangeHdr := ""
		if resumeFrom > 0 {
			rangeHdr = fmt.Sprintf("bytes=%d-", resumeFrom)
		}

		sp, err := s.OpenStream(ctx, input, opt.ID, rangeHdr)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, ctx.Err())
			}
			// 416 on a Range resume means the local .part no longer matches the remote object
			// (already complete, shrunk, or replaced). Drop the stale partial and retry from 0
			// instead of looping on 416 until attempts run out.
			if resumeFrom > 0 && strings.Contains(err.Error(), "416") {
				logf("上游返回 416（本地分片 %.2f MiB 已失效或已完整），丢弃旧分片从 0 重试\n", float64(resumeFrom)/(1<<20))
				if trerr := os.Truncate(part, 0); trerr == nil {
					continue
				}
			}
			if strings.Contains(err.Error(), "403") && site == "youtube" && refreshes < 2 {
				refreshes++
				s.cacheInvalidate(site, vid, input)
				logf("媒体签名返回 403，已清除缓存并重新获取新直链\n")
			}
			if attempt == maxAttempts {
				break
			}
			logf("打开上游失败（第 %d/%d 次）: %v；%ds 后重试\n", attempt, maxAttempts, err, attempt)
			if !sleepCtx(ctx, time.Duration(attempt)*time.Second) {
				return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, ctx.Err())
			}
			continue
		}

		flags := os.O_CREATE | os.O_WRONLY
		if sp.IsMux {
			// Live-merged streams have no single upstream body and cannot be Range-resumed:
			// always write from scratch and rely on the outer attempt loop to restart the mux.
			f, err := os.OpenFile(part, flags|os.O_TRUNC, 0o644)
			if err != nil {
				sp.Close()
				return "", err
			}
			mw := &muxSaveWriter{
				w: f, dir: destDir, minFree: uint64(minFreeMB) << 20,
				freeFn: core.DiskFree, nowFn: time.Now, logf: logf, start: start,
			}
			_, merr := sp.Stream(ctx, mw)
			sp.Close()
			if merr == nil {
				if err := f.Sync(); err != nil {
					f.Close()
					return "", err
				}
				if err := f.Close(); err != nil {
					return "", err
				}
				if err := os.Rename(part, dest); err != nil {
					return "", fmt.Errorf("rename .part to final: %w", err)
				}
				removeChunkLeftovers(part)
				secs := time.Since(start).Seconds()
				if secs < 0.01 {
					secs = 0.01
				}
				logf("完成: %s (%s, 平均 %.2f MB/s, 用时 %.1fs)\n", dest, humanSize(mw.written), float64(mw.written)/secs/(1<<20), secs)
				return dest, nil
			}
			f.Close()
			lastErr = merr
			if ctx.Err() != nil {
				return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, ctx.Err())
			}
			if errors.Is(merr, errDiskWatermark) {
				return "", merr
			}
			if strings.Contains(merr.Error(), "403") && site == "youtube" {
				if mw.written > 0 && refreshes >= 1 {
					return "", fmt.Errorf("Google GVS 风控在 %.2f MiB 处阻断匿名拉取（HTTP 403，刷新直链后仍被拒）；请在面板「设置 → YouTube PO Token」填写有效 PO Token 或切换干净代理 IP 后重试: %w", float64(mw.written)/(1<<20), merr)
				}
				if refreshes < 2 {
					refreshes++
					s.cacheInvalidate(site, vid, input)
					logf("媒体签名返回 403，已清除缓存并重新获取新直链\n")
				}
			}
			if attempt == maxAttempts {
				break
			}
			logf("合并流下载中断（第 %d/%d 次）: %v；%ds 后从头重试\n", attempt, maxAttempts, merr, attempt)
			if !sleepCtx(ctx, time.Duration(attempt)*time.Second) {
				return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, ctx.Err())
			}
			continue
		}
		if sp.StatusCode == 206 && resumeFrom > 0 {
			if resumeOffsetMatches(sp.ContentRange, resumeFrom) {
				flags |= os.O_APPEND
				logf("断点续传：从 %.2f MiB 继续（上游返回 206，Content-Range 偏移校验通过）\n", float64(resumeFrom)/(1<<20))
			} else {
				// The body of this 206 starts at an unproven offset: never append it. Drop
				// the stale .part and re-request the object from byte 0 (no Range header).
				cr := sp.ContentRange
				sp.Close()
				logf("上游 206 的 Content-Range %q 与本地 .part 偏移 %.2f MiB 不符，丢弃旧分片从 0 重新下载\n", cr, float64(resumeFrom)/(1<<20))
				if trerr := os.Truncate(part, 0); trerr != nil {
					return "", fmt.Errorf("resume Content-Range mismatch (%q) and cannot truncate partial: %w", cr, trerr)
				}
				lastErr = fmt.Errorf("resume Content-Range mismatch: %q for offset %d", cr, resumeFrom)
				continue
			}
		} else {
			if resumeFrom > 0 {
				logf("上游未返回 206，重新从 0 开始写入\n")
			}
			flags |= os.O_TRUNC
			resumeFrom = 0
		}

		f, err := os.OpenFile(part, flags, 0o644)
		if err != nil {
			sp.Close()
			return "", err
		}

		lastLog := time.Now()
		lastLogBytes := resumeFrom
		lastDiskCheck := lastLog
		var written int64
		var interrupted error

		// Stall watchdog: some upstreams trickle at ~2 KB/s or stop sending without closing TCP.
		// If no bytes arrive for saveStallTimeout, close the body to unblock Read and let the
		// outer loop reconnect with a Range resume from .part size.
		stallTimeout := saveStallTimeout
		var stalled atomic.Bool
		stallTimer := time.AfterFunc(stallTimeout, func() {
			stalled.Store(true)
			sp.Close()
		})
		resetEvery := stallTimeout / 4
		if resetEvery > 2*time.Second {
			resetEvery = 2 * time.Second
		}
		if resetEvery < time.Millisecond {
			resetEvery = time.Millisecond
		}
		lastTimerReset := time.Now()

		for {
			if err := ctx.Err(); err != nil {
				stallTimer.Stop()
				f.Close()
				sp.Close()
				return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, err)
			}
			nr, rerr := sp.body.Read(buf)
			if nr > 0 {
				if nowT := time.Now(); nowT.Sub(lastTimerReset) >= resetEvery {
					stallTimer.Reset(stallTimeout)
					lastTimerReset = nowT
				}
				nw, werr := f.Write(buf[:nr])
				written += int64(nw)
				if werr != nil {
					f.Close()
					sp.Close()
					return "", fmt.Errorf("write failed: %w", werr)
				}
			}

			now := time.Now()
			if now.Sub(lastDiskCheck) >= 2*time.Second {
				lastDiskCheck = now
				freeB, derr := core.DiskFree(destDir)
				if derr == nil && freeB < uint64(minFreeMB)<<20 {
					f.Close()
					sp.Close()
					return "", fmt.Errorf("disk free %s dropped below watermark %d MiB; aborting to protect system (partial kept at %s)", core.FormatBytes(freeB), minFreeMB, part)
				}
			}
			if now.Sub(lastLog) >= 2*time.Second {
				dt := now.Sub(lastLog).Seconds()
				done := resumeFrom + written
				speed := float64(done-lastLogBytes) / dt / (1 << 20)
				lastLog = now
				lastLogBytes = done
				pct := ""
				if sp.ContentLength > 0 {
					total := resumeFrom + sp.ContentLength
					pct = fmt.Sprintf(" (%.1f%% of %.2f MiB)", float64(done)/float64(total)*100, float64(total)/(1<<20))
				}
				logf("已下载 %.2f MiB%s | 当前速度 %.2f MB/s | 用时 %.0fs\n", float64(done)/(1<<20), pct, speed, time.Since(start).Seconds())
			}

			if rerr != nil {
				if errors.Is(rerr, io.EOF) && !stalled.Load() {
					if sp.ContentLength > 0 && written < sp.ContentLength {
						interrupted = fmt.Errorf("truncated stream: got %d of %d bytes: %w", written, sp.ContentLength, io.ErrUnexpectedEOF)
					}
					break
				}
				interrupted = rerr
				break
			}
		}
		stallTimer.Stop()
		if stalled.Load() {
			logf("上游 %s 无数据到达（疑似被限速滴流），主动断开并断点续传\n", stallTimeout)
			if interrupted == nil {
				interrupted = fmt.Errorf("upstream stalled (no data for %s)", stallTimeout)
			}
		}

		if interrupted == nil {
			if err := f.Sync(); err != nil {
				f.Close()
				sp.Close()
				return "", err
			}
			if err := f.Close(); err != nil {
				sp.Close()
				return "", err
			}
			sp.Close()
			if err := os.Rename(part, dest); err != nil {
				return "", fmt.Errorf("rename .part to final: %w", err)
			}
			removeChunkLeftovers(part)
			secs := time.Since(start).Seconds()
			if secs < 0.01 {
				secs = 0.01
			}
			finalSize := resumeFrom + written
			logf("完成: %s (%s, 平均 %.2f MB/s, 用时 %.1fs)\n", dest, humanSize(finalSize), float64(finalSize)/secs/(1<<20), secs)
			return dest, nil
		}

		f.Close()
		sp.Close()
		lastErr = interrupted
		if ctx.Err() != nil {
			return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, ctx.Err())
		}
		if strings.Contains(interrupted.Error(), "403") && site == "youtube" {
			if refreshes >= 1 {
				return "", fmt.Errorf("Google GVS 风控在 %.2f MiB 处阻断匿名拉取（HTTP 403，刷新直链后仍被拒）；请在面板「设置 → YouTube PO Token」填写有效 PO Token 或切换干净代理 IP 后重试: %w", float64(resumeFrom+written)/(1<<20), interrupted)
			}
			refreshes++
			s.cacheInvalidate(site, vid, input)
			logf("媒体签名返回 403，已清除缓存并重新获取新直链\n")
		}
		if attempt == maxAttempts {
			break
		}
		logf("下载中断（第 %d/%d 次）: %v；%ds 后自动断点续传\n", attempt, maxAttempts, interrupted, attempt)
		if !sleepCtx(ctx, time.Duration(attempt)*time.Second) {
			return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, ctx.Err())
		}
	}

	return "", fmt.Errorf("download stream interrupted after %d attempts (partial kept at %s for resume): %w", maxAttempts, part, lastErr)
}

var errDiskWatermark = errors.New("disk free dropped below safety watermark")

// removeChunkLeftovers deletes stale chunked-download temp/state files once the sequential
// path has produced the final file.
func removeChunkLeftovers(part string) {
	_ = os.Remove(part + ".c")
	_ = os.Remove(part + ".c.state")
	_ = os.Remove(part + ".c.state.tmp")
}

// resumeOffsetMatches reports whether a 206 Content-Range header proves the response body
// starts exactly at the local .part size and still describes the same object. A 206 without
// a parseable Content-Range cannot prove alignment, so it is treated as a mismatch (the
// caller restarts from byte 0 rather than appending at the wrong offset).
func resumeOffsetMatches(contentRange string, offset int64) bool {
	if contentRange == "" {
		return false
	}
	start, end, total, ok := mp4.ParseContentRange(contentRange)
	if !ok || start != offset || end < start {
		return false
	}
	if total > 0 && (offset >= total || end >= total) {
		return false
	}
	return true
}

// muxSaveWriter adapts the streaming muxer to a disk file: it periodically checks the
// free-disk watermark and logs progress without buffering the whole stream in memory.
type muxSaveWriter struct {
	w         io.Writer
	dir       string
	minFree   uint64
	freeFn    func(string) (uint64, error)
	nowFn     func() time.Time
	logf      func(string, ...any)
	start     time.Time
	written   int64
	lastCheck time.Time
	lastLog   time.Time
	lastLogB  int64
}

func (m *muxSaveWriter) Write(p []byte) (int, error) {
	n, err := m.w.Write(p)
	m.written += int64(n)
	if err != nil {
		return n, err
	}
	now := m.nowFn()
	if m.lastCheck.IsZero() {
		m.lastCheck = now
		m.lastLog = now
	}
	if now.Sub(m.lastCheck) >= 2*time.Second {
		m.lastCheck = now
		if free, ferr := m.freeFn(m.dir); ferr == nil && free < m.minFree {
			return n, fmt.Errorf("%w: free %s < %d MiB; aborting to protect system (partial kept at %s)", errDiskWatermark, core.FormatBytes(free), m.minFree>>20, m.dir)
		}
	}
	if now.Sub(m.lastLog) >= 2*time.Second {
		dt := now.Sub(m.lastLog).Seconds()
		if dt <= 0 {
			dt = 0.001
		}
		speed := float64(m.written-m.lastLogB) / dt / (1 << 20)
		m.lastLog = now
		m.lastLogB = m.written
		m.logf("已写入 %.2f MiB | 当前速度 %.2f MB/s | 用时 %.0fs\n", float64(m.written)/(1<<20), speed, now.Sub(m.start).Seconds())
	}
	return n, nil
}

// sleepCtx waits for d or until ctx is canceled. Returns false if canceled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func humanSize(b int64) string {
	if b <= 0 {
		return "未知"
	}
	return core.FormatBytes(uint64(b))
}
