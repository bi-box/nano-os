package dl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nano/internal/core"
	"nano/internal/mp4"
)

const (
	dlWorkersEnv        = "NANO_DL_WORKERS"
	defaultDLWorkers    = 4
	minChunkedBytes     = 4 << 20
	chunkedChunkBytes   = 1 << 20
	chunkStateSaveEvery = time.Second
)

// dlWorkers returns the configured parallel Range worker count (NANO_DL_WORKERS, default 4,
// clamped to 1..8). Setting it to 1 disables the chunked downloader entirely.
func dlWorkers() int {
	raw := strings.TrimSpace(os.Getenv(dlWorkersEnv))
	if raw == "" {
		return defaultDLWorkers
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return 1
	}
	if n > 8 {
		n = 8
	}
	return n
}

// loadChunkResumeState loads and validates saved chunk progress for a partial download.
// It reports ok only when the saved state matches this object's geometry and the on-disk
// partial file still covers every chunk the bitmap claims as done (otherwise trusting the
// bitmap would leave zero-filled holes in the final file).
func loadChunkResumeState(spath, cpath string, total int64) (*mp4.ChunkResumeState, bool) {
	raw, err := os.ReadFile(spath)
	if err != nil {
		return nil, false
	}
	st, err := mp4.UnmarshalChunkResumeState(raw)
	if err != nil || st.Total != total || st.ChunkSize != chunkedChunkBytes {
		return nil, false
	}
	if st.DoneChunks() == 0 {
		return nil, false
	}
	fi, err := os.Stat(cpath)
	if err != nil || fi.Size() <= 0 || fi.Size() > total || fi.Size() < st.HighWater() {
		return nil, false
	}
	return st, true
}

// saveChunked downloads a single-file option with parallel closed-range workers into a
// separate temp file and atomically renames it into place. It returns handled=false when
// the option is ineligible (mux, YouTube, unknown/too-small size, existing .part to resume
// with no chunked progress, or an upstream that ignores Range), leaving SaveToFile's
// sequential path untouched.
//
// Completed chunks are recorded in a small bitmap sidecar (<part>.c.state, ~70 bytes + 1 bit
// per MiB) together with a 64 KiB content fingerprint. When a download is interrupted the
// partial file and state are kept; the next attempt re-validates the fingerprint with one
// small closed-range request and fetches only the missing chunks.
func (s *Service) saveChunked(ctx context.Context, info *MediaInfo, opt Option, plan optionPlan, part, dest, destDir string, minFreeMB, workers int, start time.Time, logf func(string, ...any)) (string, bool, error) {
	if len(plan.directURLs) == 0 || opt.Kind == "mux" || info.Site == "youtube" {
		return "", false, nil
	}
	client, err := s.client(info.Site == "bilibili")
	if err != nil {
		return "", false, nil
	}
	total := plan.sizeHint
	if total <= 0 {
		pctx, cancel := context.WithTimeout(ctx, 12*time.Second)
		for _, u := range plan.directURLs {
			t, perr := mp4.ProbeRangeTotal(pctx, client, u, plan.headers)
			if perr == nil && t > 0 {
				total = t
				break
			}
			if perr != nil && errors.Is(perr, mp4.ErrRangeUnsupported) {
				cancel()
				return "", false, nil
			}
		}
		cancel()
	}
	if total < minChunkedBytes {
		return "", false, nil
	}

	cpath := part + ".c"
	spath := cpath + ".state"

	// 1) Resume saved chunk progress when it matches this object and the partial file.
	state, resuming := loadChunkResumeState(spath, cpath, total)
	// 2) A contiguous .part from the sequential path takes over only when there is no
	//    chunked progress to resume (sequential resume stays untouched).
	if !resuming {
		if st, serr := os.Stat(part); serr == nil && st.Size() > 0 {
			return "", false, nil
		}
		_ = os.Remove(spath)
		_ = os.Remove(spath + ".tmp")
		state = mp4.NewChunkResumeState(total, chunkedChunkBytes)
	}

	flags := os.O_CREATE | os.O_RDWR
	if !resuming {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(cpath, flags, 0o644)
	if err != nil {
		return "", false, nil
	}
	removeState := func() {
		_ = os.Remove(spath)
		_ = os.Remove(spath + ".tmp")
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(cpath)
		removeState()
	}

	if resuming {
		logf("分块断点续传：跳过 %d/%d 块（%.2f / %.2f MiB），校验远端指纹后继续\n",
			state.DoneChunks(), state.ChunkCount(), float64(state.DoneBytes())/(1<<20), float64(total)/(1<<20))
	}

	var saveMu sync.Mutex
	lastSave := time.Now()
	saveState := func(force bool) {
		saveMu.Lock()
		defer saveMu.Unlock()
		if !force && time.Since(lastSave) < chunkStateSaveEvery {
			return
		}
		lastSave = time.Now()
		blob, merr := state.MarshalBinary()
		if merr != nil {
			return
		}
		tmp := spath + ".tmp"
		if werr := os.WriteFile(tmp, blob, 0o644); werr == nil {
			_ = os.Rename(tmp, spath)
		}
	}

	resumedBytes := state.DoneBytes()
	var done atomic.Int64
	done.Store(resumedBytes)
	var lowDisk atomic.Bool
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopLog := make(chan struct{})
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		lastB := resumedBytes
		lastT := time.Now()
		for {
			select {
			case <-stopLog:
				return
			case now := <-tick.C:
				if free, derr := core.DiskFree(destDir); derr == nil && free < uint64(minFreeMB)<<20 {
					lowDisk.Store(true)
					cancel()
					return
				}
				d := done.Load()
				if d < lastB {
					lastB = d
				}
				dt := now.Sub(lastT).Seconds()
				if dt <= 0 {
					dt = 0.001
				}
				speed := float64(d-lastB) / dt / (1 << 20)
				lastB, lastT = d, now
				logf("并发分块 %d 线程: 已下载 %.2f / %.2f MiB | 当前速度 %.2f MB/s | 用时 %.0fs\n",
					workers, float64(d)/(1<<20), float64(total)/(1<<20), speed, now.Sub(start).Seconds())
			}
		}
	}()

	var written int64
	var dlErr error
	for attempt := 1; ; attempt++ {
		for _, u := range plan.directURLs {
			written, dlErr = mp4.DownloadChunked(runCtx, f, mp4.ChunkedOptions{
				Client:    client,
				URL:       u,
				Header:    plan.headers,
				Total:     total,
				ChunkSize: chunkedChunkBytes,
				Workers:   workers,
				Resume:    state,
				Progress: func(d, _ int64) {
					done.Store(d)
					saveState(false)
				},
			})
			if dlErr == nil || errors.Is(dlErr, mp4.ErrRangeUnsupported) || errors.Is(dlErr, mp4.ErrChunkedThrottled) ||
				errors.Is(dlErr, mp4.ErrResumeMismatch) || errors.Is(dlErr, mp4.ErrObjectChanged) {
				break
			}
		}
		// Saved progress belongs to a different object (content fingerprint mismatch):
		// discard it once and restart from a clean state.
		if attempt == 1 && errors.Is(dlErr, mp4.ErrResumeMismatch) {
			logf("远端内容与已保存的分块进度指纹不一致（文件已变化），放弃旧进度重新下载\n")
			removeState()
			if terr := f.Truncate(0); terr != nil {
				break
			}
			state = mp4.NewChunkResumeState(total, chunkedChunkBytes)
			done.Store(0)
			written, dlErr = 0, nil
			continue
		}
		break
	}
	close(stopLog)
	<-logDone

	if lowDisk.Load() {
		cleanup()
		return "", true, fmt.Errorf("disk free dropped below watermark %d MiB during chunked download; aborting to protect system", minFreeMB)
	}
	if dlErr == nil && written == total {
		removeState()
		if err := f.Sync(); err != nil {
			cleanup()
			return "", false, nil
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(cpath)
			return "", false, nil
		}
		if err := os.Rename(cpath, dest); err != nil {
			_ = os.Remove(cpath)
			return "", false, nil
		}
		_ = os.Remove(part) // stale sequential leftover, if any
		secs := time.Since(start).Seconds()
		if secs < 0.01 {
			secs = 0.01
		}
		logf("完成（并发分块 %d 线程）: %s (%s, 平均 %.2f MB/s, 用时 %.1fs)\n", workers, dest, humanSize(total), float64(total)/secs/(1<<20), secs)
		return dest, true, nil
	}
	if ctx.Err() != nil {
		if state.DoneChunks() > 0 && !state.Complete() {
			saveState(true)
			_ = f.Close()
			kept := state.DoneBytes()
			logf("分块下载已取消，已保留 %d/%d 块（%.2f / %.2f MiB）进度，下次重试自动续传\n",
				state.DoneChunks(), state.ChunkCount(), float64(kept)/(1<<20), float64(total)/(1<<20))
			return "", true, fmt.Errorf("download canceled (chunked progress kept at %s, %s of %s): %w", cpath, humanSize(kept), humanSize(total), ctx.Err())
		}
		cleanup()
		return "", true, fmt.Errorf("download canceled: %w", ctx.Err())
	}
	if dlErr != nil {
		if errors.Is(dlErr, mp4.ErrRangeUnsupported) || errors.Is(dlErr, mp4.ErrChunkedThrottled) || errors.Is(dlErr, mp4.ErrObjectChanged) {
			cleanup()
			if errors.Is(dlErr, mp4.ErrRangeUnsupported) {
				logf("上游不支持闭区间 Range，回退顺序下载\n")
			} else if errors.Is(dlErr, mp4.ErrChunkedThrottled) {
				logf("上游对并发 Range 限速（HTTP 429），回退单连接顺序下载\n")
			} else {
				logf("远端对象在下载过程中发生变化（%v），回退顺序下载\n", dlErr)
			}
			return "", false, nil
		}
		// Transient failure (network / retries exhausted / expired signature): keep the
		// completed chunks so the next attempt resumes instead of starting over.
		if state.DoneChunks() > 0 && !state.Complete() {
			saveState(true)
			_ = f.Close()
			kept := state.DoneBytes()
			logf("分块下载中断（%v），已保留 %d/%d 块（%.2f / %.2f MiB），重试将自动续传\n",
				dlErr, state.DoneChunks(), state.ChunkCount(), float64(kept)/(1<<20), float64(total)/(1<<20))
			return "", true, fmt.Errorf("chunked download interrupted (progress kept at %s, %s of %s): %w", cpath, humanSize(kept), humanSize(total), dlErr)
		}
		cleanup()
		logf("并发分块下载不可用（%v），回退顺序下载\n", dlErr)
		return "", false, nil
	}
	cleanup()
	logf("并发分块写入不完整（%d/%d），回退顺序下载\n", written, total)
	return "", false, nil
}
