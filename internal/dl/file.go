package dl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"nano/internal/core"
)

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
		for _, o := range info.Options {
			if o.Kind == "mux" || o.Kind == "prog" {
				opt = o
				found = true
				break
			}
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
		return "", err
	}
	defer sp.Close()

	flags := os.O_CREATE | os.O_WRONLY
	if sp.StatusCode == 206 && resumeFrom > 0 {
		flags |= os.O_APPEND
		logf("断点续传：从 %.2f MiB 继续（上游返回 206）\n", float64(resumeFrom)/(1<<20))
	} else {
		if resumeFrom > 0 {
			logf("上游未返回 206，重新从 0 开始写入\n")
		}
		flags |= os.O_TRUNC
		resumeFrom = 0
	}

	f, err := os.OpenFile(part, flags, 0o644)
	if err != nil {
		return "", err
	}

	start := time.Now()
	lastLog := start
	lastLogBytes := resumeFrom
	buf := make([]byte, 32*1024)
	var totalNew int64
	lastDiskCheck := start

	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			return "", fmt.Errorf("download canceled (partial kept at %s): %w", part, err)
		}
		nr, rerr := sp.body.Read(buf)
		if nr > 0 {
			nw, werr := f.Write(buf[:nr])
			totalNew += int64(nw)
			if werr != nil {
				f.Close()
				return "", fmt.Errorf("write failed: %w", werr)
			}
		}

		now := time.Now()
		if now.Sub(lastDiskCheck) >= 2*time.Second {
			lastDiskCheck = now
			freeB, derr := core.DiskFree(destDir)
			if derr == nil && freeB < uint64(minFreeMB)<<20 {
				f.Close()
				return "", fmt.Errorf("disk free %s dropped below watermark %d MiB; aborting to protect system (partial kept at %s)", core.FormatBytes(freeB), minFreeMB, part)
			}
		}
		if now.Sub(lastLog) >= 2*time.Second {
			dt := now.Sub(lastLog).Seconds()
			done := resumeFrom + totalNew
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
			if errors.Is(rerr, io.EOF) {
				break
			}
			f.Close()
			return "", fmt.Errorf("download stream interrupted (partial kept at %s for resume): %w", part, rerr)
		}
	}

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
	secs := time.Since(start).Seconds()
	if secs < 0.01 {
		secs = 0.01
	}
	logf("完成: %s (本次写入 %s, 平均 %.2f MB/s, 用时 %.1fs)\n", dest, humanSize(resumeFrom+totalNew), float64(totalNew)/secs/(1<<20), secs)
	return dest, nil
}

func humanSize(b int64) string {
	if b <= 0 {
		return "未知"
	}
	return core.FormatBytes(uint64(b))
}
