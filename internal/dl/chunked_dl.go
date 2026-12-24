package dl

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"nano/internal/core"
	"nano/internal/mp4"
)

const (
	dlWorkersEnv      = "NANO_DL_WORKERS"
	defaultDLWorkers  = 4
	minChunkedBytes   = 4 << 20
	chunkedChunkBytes = 1 << 20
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

// saveChunked downloads a single-file option with parallel closed-range workers into a
// separate temp file and atomically renames it into place. It returns handled=false when
// the option is ineligible (mux, YouTube, unknown/too-small size, existing .part to resume,
// or an upstream that ignores Range), leaving SaveToFile's sequential path untouched.
func (s *Service) saveChunked(ctx context.Context, info *MediaInfo, opt Option, plan optionPlan, part, dest, destDir string, minFreeMB, workers int, start time.Time, logf func(string, ...any)) (string, bool, error) {
	if len(plan.directURLs) == 0 || opt.Kind == "mux" || info.Site == "youtube" {
		return "", false, nil
	}
	// A sequential attempt may have left a contiguous .part; let the resume path finish it.
	if st, err := os.Stat(part); err == nil && st.Size() > 0 {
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
	f, err := os.OpenFile(cpath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return "", false, nil
	}
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(cpath)
	}

	var done atomic.Int64
	var lowDisk atomic.Bool
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopLog := make(chan struct{})
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		tick := time.NewTicker(2 * time.Second)
		defer tick.Stop()
		lastB := int64(0)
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
	for _, u := range plan.directURLs {
		written, dlErr = mp4.DownloadChunked(runCtx, f, mp4.ChunkedOptions{
			Client:    client,
			URL:       u,
			Header:    plan.headers,
			Total:     total,
			ChunkSize: chunkedChunkBytes,
			Workers:   workers,
			Progress:  func(d, _ int64) { done.Store(d) },
		})
		if dlErr == nil || errors.Is(dlErr, mp4.ErrRangeUnsupported) || errors.Is(dlErr, mp4.ErrChunkedThrottled) {
			break
		}
	}
	close(stopLog)
	<-logDone

	if lowDisk.Load() {
		cleanup()
		return "", true, fmt.Errorf("disk free dropped below watermark %d MiB during chunked download; aborting to protect system", minFreeMB)
	}
	if ctx.Err() != nil {
		cleanup()
		return "", true, fmt.Errorf("download canceled: %w", ctx.Err())
	}
	if dlErr != nil {
		cleanup()
		if errors.Is(dlErr, mp4.ErrRangeUnsupported) {
			logf("上游不支持闭区间 Range，回退顺序下载\n")
		} else if errors.Is(dlErr, mp4.ErrChunkedThrottled) {
			logf("上游对并发 Range 限速（HTTP 429），回退单连接顺序下载\n")
		} else {
			logf("并发分块下载不可用（%v），回退顺序下载\n", dlErr)
		}
		return "", false, nil
	}
	if written != total {
		cleanup()
		logf("并发分块写入不完整（%d/%d），回退顺序下载\n", written, total)
		return "", false, nil
	}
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
	secs := time.Since(start).Seconds()
	if secs < 0.01 {
		secs = 0.01
	}
	logf("完成（并发分块 %d 线程）: %s (%s, 平均 %.2f MB/s, 用时 %.1fs)\n", workers, dest, humanSize(total), float64(total)/secs/(1<<20), secs)
	return dest, true, nil
}
