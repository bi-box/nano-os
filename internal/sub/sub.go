package sub

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"nano/internal/core"
)

const (
	defaultMaxZipBytes   = 32 << 20 // 32 MiB compressed
	defaultMaxTotalBytes = 64 << 20 // 64 MiB uncompressed total
	defaultMaxFileBytes  = 4 << 20  // 4 MiB per file
	defaultMaxFiles      = 2000
)

type Options struct {
	URL           string
	Branch        string // for github.com repos; empty tries main then master
	Include       string // regex on stripped relative path; empty default matches scripts+configs
	DestDir       string // exact target directory on overlay disk (never /tmp)
	MaxZipBytes   int64
	MaxTotalBytes int64
	MinFreeDiskMB int
}

type Result struct {
	Files     int
	Bytes     int64
	TargetDir string
}

func (o *Options) withDefaults() {
	if o.MaxZipBytes <= 0 {
		o.MaxZipBytes = defaultMaxZipBytes
	}
	if o.MaxTotalBytes <= 0 {
		o.MaxTotalBytes = defaultMaxTotalBytes
	}
	if o.MinFreeDiskMB <= 0 {
		o.MinFreeDiskMB = 128
	}
	if strings.TrimSpace(o.Include) == "" {
		o.Include = `\.(sh|py|js|json|txt)$`
	}
}

// Sync downloads a repository zip, zip URL, or raw script URL and atomically installs it into DestDir.
// Existing DestDir contents are preserved until the new copy is fully validated and extracted.
func Sync(ctx context.Context, opts Options, logf func(string, ...any)) (Result, error) {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	opts.withDefaults()
	if strings.TrimSpace(opts.DestDir) == "" {
		return Result{}, errors.New("sub: DestDir is required")
	}
	re, err := regexp.Compile(opts.Include)
	if err != nil {
		return Result{}, fmt.Errorf("sub: invalid include regex: %w", err)
	}

	parentDir := filepath.Dir(opts.DestDir)
	if err := os.MkdirAll(parentDir, 0o755); err != nil {
		return Result{}, err
	}
	free, err := core.DiskFree(parentDir)
	if err != nil {
		return Result{}, err
	}
	if free < uint64(opts.MinFreeDiskMB)<<20 {
		return Result{}, fmt.Errorf("sub: free disk %s below %d MiB watermark", core.FormatBytes(free), opts.MinFreeDiskMB)
	}

	// Candidate download URLs in priority order.
	urls := downloadCandidates(opts.URL, opts.Branch)
	logf("拉取地址候选: %s\n", strings.Join(urls, " -> "))

	// Temp file MUST live on disk in parentDir, never in tmpfs /tmp.
	tmpFile, err := os.CreateTemp(parentDir, ".subdl-*.zip")
	if err != nil {
		return Result{}, err
	}
	tmpPath := tmpFile.Name()
	defer os.Remove(tmpPath)

	var gotURL string
	var written int64
	for _, u := range urls {
		n, err := fetchToFile(ctx, u, tmpPath, tmpFile, opts.MaxZipBytes, opts.MinFreeDiskMB, parentDir)
		written = n
		if err == nil {
			gotURL = u
			break
		}
		logf("尝试失败 (%v)\n", err)
	}
	tmpFile.Close()
	if gotURL == "" {
		return Result{}, fmt.Errorf("sub: all download candidates failed")
	}
	logf("下载完成: %s (%s)\n", gotURL, core.FormatBytes(uint64(written)))

	stageDir := opts.DestDir + ".new"
	_ = os.RemoveAll(stageDir)
	defer os.RemoveAll(stageDir)

	// Try zip first; fall back to raw single script if not a zip archive.
	zr, zerr := zip.OpenReader(tmpPath)
	if zerr == nil {
		defer zr.Close()
		n, bytesWritten, err := extractZip(zr.File, stageDir, re, opts.MaxTotalBytes, logf)
		if err != nil {
			return Result{}, err
		}
		return installStage(stageDir, opts.DestDir, n, bytesWritten)
	}

	// Not a zip: treat as raw script/config text if reasonably small.
	if written > defaultMaxFileBytes {
		return Result{}, fmt.Errorf("sub: downloaded content is not a zip and exceeds %d bytes", defaultMaxFileBytes)
	}
	name := fileNameFromURL(gotURL)
	if name == "" || strings.Contains(name, ".zip") {
		name = "main.sh"
	}
	name = filepath.Base(name)
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return Result{}, err
	}
	src, err := os.Open(tmpPath)
	if err != nil {
		return Result{}, err
	}
	dst, err := os.OpenFile(filepath.Join(stageDir, name), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		src.Close()
		return Result{}, err
	}
	nw, copyErr := io.Copy(dst, io.LimitReader(src, defaultMaxFileBytes))
	src.Close()
	dst.Close()
	if copyErr != nil {
		return Result{}, copyErr
	}
	logf("非压缩包内容，已按单脚本保存为 %s (%d bytes)\n", name, nw)
	return installStage(stageDir, opts.DestDir, 1, nw)
}

func downloadCandidates(raw, branch string) []string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return []string{raw}
	}
	host := strings.ToLower(u.Hostname())
	if host == "github.com" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) >= 2 {
			owner := parts[0]
			repo := strings.TrimSuffix(parts[1], ".git")
			// Extract branch from /tree/<branch> if Branch arg not set
			b := branch
			if b == "" && len(parts) >= 4 && parts[2] == "tree" {
				b = parts[3]
			}
			if b != "" {
				return []string{fmt.Sprintf("https://codeload.github.com/%s/%s/zip/refs/heads/%s", owner, repo, url.PathEscape(b))}
			}
			return []string{
				fmt.Sprintf("https://codeload.github.com/%s/%s/zip/refs/heads/main", owner, repo),
				fmt.Sprintf("https://codeload.github.com/%s/%s/zip/refs/heads/master", owner, repo),
			}
		}
	}
	return []string{raw}
}

func fetchToFile(ctx context.Context, u, tmpPath string, f *os.File, maxBytes int64, minFreeMB int, dir string) (int64, error) {
	// Truncate fresh for each candidate attempt.
	if err := f.Truncate(0); err != nil {
		return 0, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, err
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("User-Agent", "NanoEngine-SubSync/1.0")
	client := &http.Client{Timeout: 0} // controlled by ctx; allows large repo zips on slow links
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.CopyN(io.Discard, resp.Body, 1024)
		return 0, fmt.Errorf("HTTP %d for %s", resp.StatusCode, u)
	}
	lr := &countReader{r: io.LimitReader(resp.Body, maxBytes+1), dir: dir, minFreeMB: minFreeMB}
	n, err := io.Copy(f, lr)
	if err != nil {
		return n, err
	}
	if n > maxBytes {
		return n, fmt.Errorf("archive exceeds max compressed size %d MiB", maxBytes>>20)
	}
	if err := f.Sync(); err != nil {
		return n, err
	}
	return n, nil
}

type countReader struct {
	r         io.Reader
	n         int64
	lastChk   time.Time
	dir       string
	minFreeMB int
}

func (c *countReader) Read(p []byte) (int, error) {
	if c.n >= 0 {
		// check free space at most every 2s
		if time.Since(c.lastChk) > 2*time.Second {
			c.lastChk = time.Now()
			if free, err := core.DiskFree(c.dir); err == nil && free < uint64(c.minFreeMB)<<20 {
				return 0, errors.New("disk free dropped below safety watermark during download")
			}
		}
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func extractZip(files []*zip.File, stageDir string, re *regexp.Regexp, maxTotal int64, logf func(string, ...any)) (int, int64, error) {
	if len(files) > defaultMaxFiles*3 {
		return 0, 0, fmt.Errorf("zip contains too many entries (%d)", len(files))
	}
	// Determine common top-level directory prefix (GitHub archives wrap files in repo-branch/).
	prefix := ""
	prefixSet := false
	for _, f := range files {
		clean, err := safeZipName(f.Name)
		if err != nil {
			return 0, 0, err
		}
		if clean == "" || f.FileInfo().IsDir() {
			continue
		}
		seg := clean
		if i := strings.IndexByte(clean, '/'); i >= 0 {
			seg = clean[:i]
		} else {
			seg = "" // at least one file sits at archive root -> don't strip
		}
		if !prefixSet {
			prefix = seg
			prefixSet = true
		} else if prefix != seg {
			prefix = ""
		}
	}

	type planned struct {
		f    *zip.File
		rel  string
		mode os.FileMode
	}
	var plan []planned
	var declaredTotal uint64
	for _, f := range files {
		if f.FileInfo().IsDir() {
			continue
		}
		// Never extract symlinks or special files.
		if f.Mode()&os.ModeSymlink != 0 || !f.Mode().IsRegular() {
			continue
		}
		clean, err := safeZipName(f.Name)
		if err != nil {
			return 0, 0, err
		}
		if prefix != "" {
			clean = strings.TrimPrefix(clean, prefix+"/")
		}
		if clean == "" || strings.HasPrefix(path.Base(clean), ".") {
			continue
		}
		if !re.MatchString(clean) {
			continue
		}
		if len(plan) >= defaultMaxFiles {
			return 0, 0, fmt.Errorf("more than %d matching files", defaultMaxFiles)
		}
		if f.UncompressedSize64 > defaultMaxFileBytes {
			return 0, 0, fmt.Errorf("file %s exceeds max single file size (%d MiB)", clean, defaultMaxFileBytes>>20)
		}
		declaredTotal += f.UncompressedSize64
		if declaredTotal > uint64(maxTotal) {
			return 0, 0, fmt.Errorf("archive uncompressed size exceeds %d MiB cap", maxTotal>>20)
		}
		plan = append(plan, planned{f: f, rel: clean, mode: 0o644})
	}
	if len(plan) == 0 {
		return 0, 0, fmt.Errorf("no files matched include filter %s (files checked: %d)", re.String(), len(files))
	}

	var writtenTotal int64
	for _, p := range plan {
		full := filepath.Join(stageDir, filepath.FromSlash(p.rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return 0, 0, err
		}
		rc, err := p.f.Open()
		if err != nil {
			return 0, 0, err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(strings.ToLower(p.rel), ".sh") {
			mode = 0o755
		}
		out, err := os.OpenFile(full, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return 0, 0, err
		}
		// Hard cap read bytes regardless of header size claim (defeats forged uncompressed size zip bombs).
		n, err := io.Copy(out, io.LimitReader(rc, defaultMaxFileBytes+1))
		rc.Close()
		cerr := out.Close()
		if err != nil {
			return 0, 0, err
		}
		if cerr != nil {
			return 0, 0, cerr
		}
		if n > defaultMaxFileBytes {
			return 0, 0, fmt.Errorf("extracted file %s exceeded size cap (zip bomb guard)", p.rel)
		}
		writtenTotal += n
		if writtenTotal > maxTotal {
			return 0, 0, errors.New("total extracted bytes exceeded cap during extraction")
		}
	}
	logf("已解压并校验 %d 个文件，共 %s\n", len(plan), core.FormatBytes(uint64(writtenTotal)))
	return len(plan), writtenTotal, nil
}

func safeZipName(name string) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if strings.HasPrefix(name, "/") {
		return "", fmt.Errorf("zip entry uses absolute path: %s", name)
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.ContainsRune(clean, 0) {
		return "", fmt.Errorf("zip entry attempts path traversal: %s", name)
	}
	return clean, nil
}

func installStage(stageDir, destDir string, n int, bytesWritten int64) (Result, error) {
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return Result{}, err
	}
	backup := destDir + ".old"
	_ = os.RemoveAll(backup)
	hasOld := false
	if _, err := os.Stat(destDir); err == nil {
		if err := os.Rename(destDir, backup); err != nil {
			return Result{}, fmt.Errorf("backup old dir: %w", err)
		}
		hasOld = true
	}
	if err := os.Rename(stageDir, destDir); err != nil {
		if hasOld {
			_ = os.Rename(backup, destDir)
		}
		return Result{}, err
	}
	if hasOld {
		_ = os.RemoveAll(backup)
	}
	return Result{Files: n, Bytes: bytesWritten, TargetDir: destDir}, nil
}

func fileNameFromURL(u string) string {
	pu, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return path.Base(pu.Path)
}
