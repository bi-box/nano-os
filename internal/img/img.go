// Package img implements memory-bounded batch image resizing / compression for
// tiny machines (1 vCPU / 64 MiB RAM), using only the Go standard library.
//
// Design constraints (see AGENTS.md):
//   - JPEG sources are resampled directly in the Y/Cb/Cr planes: no RGBA
//     intermediate is allocated, so peak memory is ~1.5 B/source pixel plus a
//     small destination buffer.
//   - PNG/other sources are capped at a lower pixel count (4 B/px decode).
//   - EXIF orientation (1..8) is applied during resampling; pure re-encodes of
//     JPEG keep the original APP1 Exif segment so viewers still orient the
//     photo correctly (and metadata is preserved) unless StripExif is set.
//   - Output is written to a temp file in the destination directory and
//     atomically renamed, so a failed job never leaves a half-written image.
//   - The CLI wraps every job in StartMemGuard (soft GOMEMLIMIT + hard RSS
//     self-watchdog) and is intended to be run as a short-lived subprocess.
package img

import (
	"bufio"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// activeTmp tracks the in-flight atomic-write temp file so the RSS watchdog
// can remove it before self-terminating (deferred cleanup does not run on
// os.Exit).
var activeTmp struct {
	mu   sync.Mutex
	path string
}

func setActiveTmp(p string) {
	activeTmp.mu.Lock()
	activeTmp.path = p
	activeTmp.mu.Unlock()
}

func clearActiveTmp(p string) {
	activeTmp.mu.Lock()
	if activeTmp.path == p {
		activeTmp.path = ""
	}
	activeTmp.mu.Unlock()
}

func removeActiveTmp() {
	activeTmp.mu.Lock()
	p := activeTmp.path
	activeTmp.path = ""
	activeTmp.mu.Unlock()
	if p != "" {
		_ = os.Remove(p)
	}
}

// Pixel caps chosen for the 64 MiB container budget. 13 MP covers standard
// 12 MP phone photos (4032×3024 = 12.19 MP) without tripping the cap.
const (
	DefaultJPEGMaxPixels int64 = 13_000_000
	DefaultPNGMaxPixels  int64 = 5_000_000
	HardJPEGMaxPixels    int64 = 16_000_000
	HardPNGMaxPixels     int64 = 8_000_000
	MaxOutputPixelsYCbCr int64 = 13_000_000
	MaxOutputPixelsRGBA  int64 = 4_000_000
)

// ErrTooLarge is wrapped by TooLargeError when an input exceeds the pixel cap.
var ErrTooLarge = errors.New("img: 图片像素超过安全上限")

// TooLargeError reports the exact dimensions that tripped the pixel cap.
type TooLargeError struct {
	Format string
	Width  int
	Height int
	Pixels int64
	Limit  int64
}

func (e *TooLargeError) Error() string {
	return fmt.Sprintf("图片 %s %dx%d（%.1f MP）超过安全上限 %.1f MP（64 MiB 机器解码内存限制；可用 --max-pixels 调高，硬上限 JPEG 16 MP / PNG 8 MP）",
		strings.ToUpper(e.Format), e.Width, e.Height, float64(e.Pixels)/1e6, float64(e.Limit)/1e6)
}

func (e *TooLargeError) Unwrap() error { return ErrTooLarge }

// Info describes an image file without decoding its pixels.
type Info struct {
	Path          string `json:"path"`
	Format        string `json:"format"`
	Width         int    `json:"width"`
	Height        int    `json:"height"`
	Pixels        int64  `json:"pixels"`
	Orientation   int    `json:"orientation"`
	UprightWidth  int    `json:"upright_width"`
	UprightHeight int    `json:"upright_height"`
	Size          int64  `json:"size"`
	exifSegment   []byte
}

// Options controls resizing and encoding.
type Options struct {
	MaxWidth  int    // bounding-box width (0 = unset)
	MaxHeight int    // bounding-box height (0 = unset)
	MaxEdge   int    // square bounding box (overrides MaxWidth/MaxHeight when > 0)
	Exact     bool   // force exact MaxWidth×MaxHeight (may distort)
	Upscale   bool   // allow enlarging beyond source dimensions
	Quality   int    // JPEG quality 1..100 (0 = default 85)
	StripExif bool   // do not carry EXIF metadata (forces upright pixels)
	MaxPixels int64  // input pixel cap override (0 = per-format default)
	PNGFast   bool   // use png.BestSpeed instead of default compression
	Format    string // output format override: "jpeg"/"jpg"/"png" (default: from dst extension)
}

// Result is returned by Process.
type Result struct {
	Src       Info  `json:"src"`
	Dst       Info  `json:"dst"`
	SrcBytes  int64 `json:"src_bytes"`
	DstBytes  int64 `json:"dst_bytes"`
	Resized   bool  `json:"resized"`
	Rotated   bool  `json:"rotated"`
	KeptExif  bool  `json:"kept_exif"`
	ElapsedMS int64 `json:"elapsed_ms"`
	PeakRSSKB int64 `json:"peak_rss_kb"`
}

// Probe reads only the image header (DecodeConfig) plus a bounded JPEG header
// slice for EXIF orientation. No pixel buffer is allocated.
func Probe(path string) (Info, error) {
	f, err := os.Open(path)
	if err != nil {
		return Info{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return Info{}, err
	}
	br := bufio.NewReaderSize(f, 32<<10)
	cfg, format, err := image.DecodeConfig(br)
	if err != nil {
		return Info{}, fmt.Errorf("无法识别图片格式 %s: %w", path, err)
	}
	info := Info{
		Path:        path,
		Format:      format,
		Width:       cfg.Width,
		Height:      cfg.Height,
		Pixels:      int64(cfg.Width) * int64(cfg.Height),
		Orientation: 1,
		Size:        st.Size(),
	}
	if format == "jpeg" {
		head := make([]byte, exifScanLimit)
		n, _ := f.ReadAt(head, 0)
		head = head[:n]
		info.Orientation = parseExifOrientation(head)
		info.exifSegment = extractExifSegment(head)
	}
	info.UprightWidth, info.UprightHeight = uprightDims(info.Width, info.Height, info.Orientation)
	return info, nil
}

func resolvePixelCap(format string, want int64) (int64, error) {
	def, hard := DefaultJPEGMaxPixels, HardJPEGMaxPixels
	if format != "jpeg" {
		def, hard = DefaultPNGMaxPixels, HardPNGMaxPixels
	}
	if want <= 0 {
		return def, nil
	}
	if want > hard {
		return 0, fmt.Errorf("--max-pixels %d 超过 %s 硬上限 %d（64 MiB 机器安全线）", want, format, hard)
	}
	return want, nil
}

func maxOutputPixels(srcFormat string) int64 {
	if srcFormat == "jpeg" {
		return MaxOutputPixelsYCbCr
	}
	return MaxOutputPixelsRGBA
}

func normalizeFormat(s string) string {
	switch strings.ToLower(strings.TrimPrefix(s, ".")) {
	case "jpg", "jpeg":
		return "jpeg"
	case "png":
		return "png"
	default:
		return ""
	}
}

func formatFromExt(path string) string {
	return normalizeFormat(filepath.Ext(path))
}

func resolveOutputFormat(dstPath, override, srcFormat string) (string, error) {
	if override != "" {
		if f := normalizeFormat(override); f != "" {
			return f, nil
		}
		return "", fmt.Errorf("不支持的输出格式 %q（仅支持 jpeg/png）", override)
	}
	if f := formatFromExt(dstPath); f != "" {
		return f, nil
	}
	if f := normalizeFormat(srcFormat); f != "" {
		return f, nil
	}
	return "", fmt.Errorf("无法推断输出格式，请用 --format jpeg|png 指定")
}

func computeTarget(uw, uh int, opt Options) (dw, dh int, resize bool, err error) {
	const maxDim = 16384
	for _, v := range []int{opt.MaxEdge, opt.MaxWidth, opt.MaxHeight} {
		if v < 0 {
			return 0, 0, false, errors.New("尺寸参数不能为负数")
		}
		if v > maxDim {
			return 0, 0, false, fmt.Errorf("尺寸参数 %d 过大（上限 %d）", v, maxDim)
		}
	}
	if opt.MaxEdge <= 0 && opt.MaxWidth <= 0 && opt.MaxHeight <= 0 {
		return uw, uh, false, nil
	}
	if opt.Exact {
		if opt.MaxWidth <= 0 || opt.MaxHeight <= 0 {
			return 0, 0, false, errors.New("--exact 需要同时指定 --width 与 --height")
		}
		return opt.MaxWidth, opt.MaxHeight, true, nil
	}
	bw, bh := opt.MaxWidth, opt.MaxHeight
	if opt.MaxEdge > 0 {
		bw, bh = opt.MaxEdge, opt.MaxEdge
	}
	if bw <= 0 {
		bw = maxDim
	}
	if bh <= 0 {
		bh = maxDim
	}
	scale := math.Min(float64(bw)/float64(uw), float64(bh)/float64(uh))
	if !opt.Upscale && scale > 1 {
		scale = 1
	}
	dw = int(math.Round(float64(uw) * scale))
	dh = int(math.Round(float64(uh) * scale))
	if dw < 1 {
		dw = 1
	}
	if dh < 1 {
		dh = 1
	}
	if dw == uw && dh == uh {
		return uw, uh, false, nil
	}
	return dw, dh, true, nil
}

func encodeImage(w io.Writer, im image.Image, format string, opt Options, exif []byte) error {
	if format == "jpeg" {
		q := opt.Quality
		if q == 0 {
			q = 85
		}
		if len(exif) > 0 {
			iw := &exifInjectWriter{w: w, exif: exif}
			if err := jpeg.Encode(iw, im, &jpeg.Options{Quality: q}); err != nil {
				return err
			}
			return iw.Flush()
		}
		return jpeg.Encode(w, im, &jpeg.Options{Quality: q})
	}
	enc := png.Encoder{CompressionLevel: png.DefaultCompression}
	if opt.PNGFast {
		enc.CompressionLevel = png.BestSpeed
	}
	return enc.Encode(w, im)
}

// Process resizes / re-encodes a single image. The input is fully decoded
// before any output file is touched, and the output is written atomically via
// a temp file + rename in the destination directory.
func Process(srcPath, dstPath string, opt Options) (Result, error) {
	start := time.Now()
	if opt.Quality == 0 {
		opt.Quality = 85
	}
	if opt.Quality < 1 || opt.Quality > 100 {
		return Result{}, fmt.Errorf("quality 必须在 1..100 之间（当前 %d）", opt.Quality)
	}
	if dstPath == "" {
		return Result{}, errors.New("缺少输出路径")
	}
	srcInfo, err := Probe(srcPath)
	if err != nil {
		return Result{}, err
	}
	capPixels, err := resolvePixelCap(srcInfo.Format, opt.MaxPixels)
	if err != nil {
		return Result{}, err
	}
	if srcInfo.Pixels > capPixels {
		return Result{}, &TooLargeError{
			Format: srcInfo.Format, Width: srcInfo.Width, Height: srcInfo.Height,
			Pixels: srcInfo.Pixels, Limit: capPixels,
		}
	}
	outFmt, err := resolveOutputFormat(dstPath, opt.Format, srcInfo.Format)
	if err != nil {
		return Result{}, err
	}
	uw, uh := srcInfo.UprightWidth, srcInfo.UprightHeight
	dw, dh, resizeReq, err := computeTarget(uw, uh, opt)
	if err != nil {
		return Result{}, err
	}
	sameDims := !resizeReq && dw == uw && dh == uh
	// Pure re-encode paths reuse the decoded pixels without allocating a second
	// full-size buffer, so the destination pixel cap only applies when a
	// resampled destination image is actually allocated.
	noResample := sameDims && (srcInfo.Orientation == 1 ||
		(srcInfo.Format == "jpeg" && outFmt == "jpeg" && !opt.StripExif))
	if !noResample && int64(dw)*int64(dh) > maxOutputPixels(srcInfo.Format) {
		return Result{}, fmt.Errorf("输出尺寸 %dx%d（%.1f MP）超过安全上限 %.1f MP，请降低 --width/--height/--max",
			dw, dh, float64(dw)*float64(dh)/1e6, float64(maxOutputPixels(srcInfo.Format))/1e6)
	}

	// Decode the source.
	f, err := os.Open(srcPath)
	if err != nil {
		return Result{}, err
	}
	br := bufio.NewReaderSize(f, 64<<10)
	src, _, decErr := image.Decode(br)
	f.Close()
	if decErr != nil {
		return Result{}, fmt.Errorf("解码失败 %s: %w", srcPath, decErr)
	}

	keepExif := false
	rotated := false
	var outImg image.Image
	switch {
	case sameDims && srcInfo.Orientation == 1:
		outImg = src
		keepExif = srcInfo.Format == "jpeg" && outFmt == "jpeg" && !opt.StripExif && len(srcInfo.exifSegment) > 0
	case sameDims && srcInfo.Format == "jpeg" && outFmt == "jpeg" && !opt.StripExif:
		// Pure re-encode: keep stored pixel order and carry the APP1 Exif
		// segment (including its orientation tag) into the output.
		outImg = src
		keepExif = len(srcInfo.exifSegment) > 0
	default:
		outImg = resampleImage(src, srcInfo.Orientation, dw, dh)
		rotated = srcInfo.Orientation != 1
	}
	var exif []byte
	if keepExif {
		exif = srcInfo.exifSegment
	}

	// Atomic write: temp file in destination directory + rename.
	dstDir := filepath.Dir(dstPath)
	tmp, err := os.CreateTemp(dstDir, ".nanoimg-*")
	if err != nil {
		return Result{}, fmt.Errorf("创建临时输出失败: %w", err)
	}
	tmpName := tmp.Name()
	setActiveTmp(tmpName)
	cleanup := true
	defer func() {
		if cleanup {
			tmp.Close()
			os.Remove(tmpName)
		}
		clearActiveTmp(tmpName)
	}()
	bw := bufio.NewWriterSize(tmp, 64<<10)
	if err := encodeImage(bw, outImg, outFmt, opt, exif); err != nil {
		return Result{}, fmt.Errorf("编码失败: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return Result{}, fmt.Errorf("写入失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return Result{}, fmt.Errorf("同步失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return Result{}, fmt.Errorf("关闭失败: %w", err)
	}
	_ = os.Chmod(tmpName, 0o644)
	if err := os.Rename(tmpName, dstPath); err != nil {
		return Result{}, fmt.Errorf("重命名到 %s 失败: %w", dstPath, err)
	}
	cleanup = false

	dstInfo, err := Probe(dstPath)
	if err != nil {
		return Result{}, fmt.Errorf("输出校验失败: %w", err)
	}
	return Result{
		Src:       srcInfo,
		Dst:       dstInfo,
		SrcBytes:  srcInfo.Size,
		DstBytes:  dstInfo.Size,
		Resized:   resizeReq,
		Rotated:   rotated,
		KeptExif:  keepExif,
		ElapsedMS: time.Since(start).Milliseconds(),
		PeakRSSKB: PeakRSSKB(),
	}, nil
}

// BatchItem is one file's outcome in a Batch run.
type BatchItem struct {
	Src    string `json:"src"`
	Dst    string `json:"dst"`
	OK     bool   `json:"ok"`
	Result Result `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// BatchSummary aggregates a Batch run.
type BatchSummary struct {
	Total     int         `json:"total"`
	OK        int         `json:"ok"`
	Failed    int         `json:"failed"`
	SrcBytes  int64       `json:"src_bytes"`
	DstBytes  int64       `json:"dst_bytes"`
	ElapsedMS int64       `json:"elapsed_ms"`
	PeakRSSKB int64       `json:"peak_rss_kb"`
	Items     []BatchItem `json:"items"`
}

func isImageExt(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif":
		return true
	}
	return false
}

// Batch processes every image under inDir sequentially (one image in memory at
// a time), writing results under outDir preserving relative paths.
func Batch(inDir, outDir string, opt Options, recursive bool) (BatchSummary, error) {
	start := time.Now()
	var summary BatchSummary
	st, err := os.Stat(inDir)
	if err != nil {
		return summary, fmt.Errorf("输入目录无效: %w", err)
	}
	if !st.IsDir() {
		return summary, fmt.Errorf("输入 %s 不是目录", inDir)
	}
	if outDir == "" {
		return summary, errors.New("缺少输出目录 --out-dir")
	}
	type job struct{ rel, src, dst string }
	var jobs []job
	outExt := ""
	if f := normalizeFormat(opt.Format); f != "" {
		if f == "jpeg" {
			outExt = ".jpg"
		} else {
			outExt = ".png"
		}
	}
	walkFn := func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != inDir && !recursive {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !isImageExt(d.Name()) {
			return nil
		}
		rel, err := filepath.Rel(inDir, path)
		if err != nil {
			return nil
		}
		outRel := rel
		if outExt != "" {
			outRel = strings.TrimSuffix(rel, filepath.Ext(rel)) + outExt
		}
		jobs = append(jobs, job{rel: rel, src: path, dst: filepath.Join(outDir, outRel)})
		return nil
	}
	if recursive {
		if err := filepath.WalkDir(inDir, walkFn); err != nil {
			return summary, err
		}
	} else {
		entries, err := os.ReadDir(inDir)
		if err != nil {
			return summary, err
		}
		for _, d := range entries {
			if d.IsDir() {
				continue
			}
			if err := walkFn(filepath.Join(inDir, d.Name()), d, nil); err != nil {
				return summary, err
			}
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].rel < jobs[j].rel })
	summary.Total = len(jobs)
	for _, j := range jobs {
		item := BatchItem{Src: j.src, Dst: j.dst}
		if err := os.MkdirAll(filepath.Dir(j.dst), 0o755); err != nil {
			item.Error = err.Error()
			summary.Failed++
			summary.Items = append(summary.Items, item)
			continue
		}
		res, err := Process(j.src, j.dst, opt)
		if err != nil {
			item.Error = err.Error()
			summary.Failed++
		} else {
			item.OK = true
			item.Result = res
			summary.OK++
			summary.SrcBytes += res.SrcBytes
			summary.DstBytes += res.DstBytes
		}
		summary.Items = append(summary.Items, item)
	}
	summary.ElapsedMS = time.Since(start).Milliseconds()
	summary.PeakRSSKB = PeakRSSKB()
	return summary, nil
}
