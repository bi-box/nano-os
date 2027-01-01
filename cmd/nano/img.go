package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"nano/internal/img"
)

func printImgHelp() {
	if cliIsEN() {
		fmt.Print(`nano img — Ultra-lightweight batch image compressor & thumbnailer (pure Go stdlib, 64 MiB safe)

Usage:
  img info <files...> [--json]
      Read headers only (format / dimensions / pixels / EXIF orientation / file size)

  img resize <in> <out> [--width N] [--height N] [--max N] [--exact] [--upscale]
             [--quality 85] [--format jpeg|png] [--strip-exif] [--png-fast]
             [--max-pixels N] [--mem-limit-mb 36] [--json]
      Proportionally scale to fit bounding box (--max N = N×N box; --exact forces exact size)

  img compress <in> <out> [--quality 85] [--strip-exif] [--format jpeg|png] [--json]
      Re-encode at original dimensions (--strip-exif removes metadata & auto-orients pixels)

  img thumb <in> <out> --size N [--quality 85] [--format jpeg|png] [--strip-exif] [--json]
      Generate thumbnail with max edge N (equivalent to resize --max N)

  img batch <in-dir> --out-dir <dir> [--max N] [--width N] [--height N]
            [--quality 85] [--format jpeg|png] [--strip-exif] [--recursive] [--json]
      Sequentially process .jpg/.jpeg/.png/.gif in a directory (1 image in memory at a time)
`)
		return
	}
	fmt.Print(`nano img — 超轻批量图片压缩 / 缩略图（纯 Go 标准库，64 MiB 机器安全）

用法:
  img info <文件...> [--json]
      只读文件头，打印格式 / 尺寸 / 像素数 / EXIF 方向 / 文件大小（不解码像素）

  img resize <输入> <输出> [--width N] [--height N] [--max N] [--exact] [--upscale]
             [--quality 85] [--format jpeg|png] [--strip-exif] [--png-fast]
             [--max-pixels N] [--mem-limit-mb 36] [--json]
      按比例缩放到边界框内（默认不放大小图）；--max N 等价于 N×N 方框；
      --exact 配合 --width/--height 强制精确尺寸；输出格式按扩展名推断（.jpg/.jpeg/.png）

  img compress <输入> <输出> [--quality 85] [--strip-exif] [--format jpeg|png] [--json]
      同尺寸重新编码（JPEG 默认保留原 APP1 Exif 段与方向标记；--strip-exif 剥离元数据并自动摆正像素）

  img thumb <输入> <输出> --size N [--quality 85] [--format jpeg|png] [--strip-exif] [--json]
      生成最长边不超过 N 的缩略图（等价于 resize --max N）

  img batch <输入目录> --out-dir <目录> [--max N] [--width N] [--height N]
            [--quality 85] [--format jpeg|png] [--strip-exif] [--recursive] [--json]
      批量顺序处理目录下 .jpg/.jpeg/.png/.gif（每次仅一张图在内存中），保持相对路径

内存安全（64 MiB 容器铁律）:
  - JPEG 直接在 Y/Cb/Cr 平面重采样，不分配 RGBA 全图（约 1.5 B/源像素）
  - 默认像素上限：JPEG 13 MP / PNG 等 5 MP；硬上限 JPEG 16 MP / PNG 8 MP（--max-pixels 可调）
  - 每次处理都应作为独立子进程运行（面板/脚本直接调用 nano img 即可），退出即由 OS 回收内存
  - 内置 RSS 看门狗：超过 --mem-limit-mb+8 MiB 立即自退（退出码 3），绝不连累面板与 SSH
`)
}

type imgFlags struct {
	width, height, max, size int
	exact, upscale           bool
	quality                  int
	stripExif, pngFast       bool
	maxPixels                int64
	memLimitMB               int
	format                   string
	jsonOut                  bool
}

func (f *imgFlags) bind(fs *flag.FlagSet) {
	fs.IntVar(&f.width, "width", 0, tr("边界框宽度（像素）", "bounding box width (px)"))
	fs.IntVar(&f.height, "height", 0, tr("边界框高度（像素）", "bounding box height (px)"))
	fs.IntVar(&f.max, "max", 0, tr("正方形边界框边长（同时限制宽高）", "square max edge (px)"))
	fs.BoolVar(&f.exact, "exact", false, tr("配合 --width/--height 强制精确尺寸（可变形）", "force exact dimensions with --width/--height"))
	fs.BoolVar(&f.upscale, "upscale", false, tr("允许放大小图", "allow upscaling smaller images"))
	fs.IntVar(&f.quality, "quality", 85, tr("JPEG 质量 1..100", "JPEG quality 1..100"))
	fs.BoolVar(&f.stripExif, "strip-exif", false, tr("不保留 EXIF（强制把像素摆正）", "strip EXIF and auto-orient pixels"))
	fs.BoolVar(&f.pngFast, "png-fast", false, tr("PNG 使用 BestSpeed 压缩（更快、文件略大）", "use fast PNG compression"))
	fs.Int64Var(&f.maxPixels, "max-pixels", 0, tr("输入像素上限覆盖（0=按格式默认；硬上限 JPEG 16MP/PNG 8MP）", "max input pixels override"))
	fs.IntVar(&f.memLimitMB, "mem-limit-mb", img.MemLimitMB, tr("进程内存预算 MiB（RSS 超过该值+8MiB 立即自退）", "memory budget MiB"))
	fs.StringVar(&f.format, "format", "", tr("输出格式覆盖 jpeg|png（默认按输出扩展名）", "output format jpeg|png"))
	fs.BoolVar(&f.jsonOut, "json", false, tr("输出 JSON", "output JSON"))
}

func (f *imgFlags) options() img.Options {
	return img.Options{
		MaxWidth:  f.width,
		MaxHeight: f.height,
		MaxEdge:   f.max,
		Exact:     f.exact,
		Upscale:   f.upscale,
		Quality:   f.quality,
		StripExif: f.stripExif,
		MaxPixels: f.maxPixels,
		PNGFast:   f.pngFast,
		Format:    f.format,
	}
}

// imgPermuteArgs moves flags (and their values) before positional arguments so
// both `img resize --max 1920 in out` and `img resize in out --max 1920` work,
// matching the convention of common image CLIs.
func imgPermuteArgs(fs *flag.FlagSet, args []string) []string {
	isBool := map[string]bool{}
	takesVal := map[string]bool{}
	fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			isBool[f.Name] = true
		} else {
			takesVal[f.Name] = true
		}
	})
	flags := make([]string, 0, len(args))
	pos := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if len(a) > 1 && a[0] == '-' {
			name := strings.TrimLeft(a, "-")
			hasEq := false
			if k := strings.IndexByte(name, '='); k >= 0 {
				name = name[:k]
				hasEq = true
			}
			flags = append(flags, a)
			if takesVal[name] && !hasEq && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			_ = isBool[name]
		} else {
			pos = append(pos, a)
		}
	}
	return append(flags, pos...)
}

func cmdImg(args []string) {
	if len(args) == 0 {
		printImgHelp()
		os.Exit(2)
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "info", "probe":
		imgCmdInfo(rest)
	case "resize":
		imgCmdResize(rest, false)
	case "thumb", "thumbnail":
		imgCmdResize(rest, true)
	case "compress", "recompress":
		imgCmdCompress(rest)
	case "batch":
		imgCmdBatch(rest)
	case "help", "--help", "-h":
		printImgHelp()
	default:
		fmt.Fprintf(os.Stderr, tr("nano img: 未知子命令 %q\n\n", "nano img: unknown subcommand %q\n\n"), sub)
		printImgHelp()
		os.Exit(2)
	}
}

func imgHumanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.2f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func imgMP(pixels int64) string {
	return fmt.Sprintf("%.1f MP", float64(pixels)/1e6)
}

func imgInfoLine(i img.Info) string {
	s := fmt.Sprintf("%s: %s %dx%d (%s)", i.Path, strings.ToUpper(i.Format), i.Width, i.Height, imgMP(i.Pixels))
	if i.Orientation != 1 {
		s += fmt.Sprintf(tr(", EXIF 方向=%d → 显示 %dx%d", ", EXIF orient=%d -> display %dx%d"), i.Orientation, i.UprightWidth, i.UprightHeight)
	}
	s += fmt.Sprintf(", %d B (%s)", i.Size, imgHumanBytes(i.Size))
	return s
}

func imgResultLine(r img.Result, dstPath string) string {
	pct := 0.0
	if r.SrcBytes > 0 {
		pct = (1 - float64(r.DstBytes)/float64(r.SrcBytes)) * 100
	}
	tags := ""
	if r.Rotated {
		tags += tr(" [已按 EXIF 摆正]", " [auto-oriented]")
	}
	if r.KeptExif {
		tags += tr(" [保留 EXIF]", " [EXIF kept]")
	}
	return fmt.Sprintf(tr("%s → %s | %dx%d (%s) → %dx%d (%s) | %d B (%s) → %d B (%s, %+.1f%%) | %d ms | 峰值 RSS %.1f MB%s", "%s -> %s | %dx%d (%s) -> %dx%d (%s) | %d B (%s) -> %d B (%s, %+.1f%%) | %d ms | peak RSS %.1f MB%s"),
		r.Src.Path, dstPath,
		r.Src.UprightWidth, r.Src.UprightHeight, imgMP(r.Src.Pixels),
		r.Dst.Width, r.Dst.Height, imgMP(r.Dst.Pixels),
		r.SrcBytes, imgHumanBytes(r.SrcBytes), r.DstBytes, imgHumanBytes(r.DstBytes), -pct,
		r.ElapsedMS, float64(r.PeakRSSKB)/1024, tags)
}

func imgCmdInfo(args []string) {
	fs := flag.NewFlagSet("img info", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	jsonOut := fs.Bool("json", false, tr("输出 JSON", "output JSON"))
	if err := fs.Parse(imgPermuteArgs(fs, args)); err != nil {
		os.Exit(2)
	}
	files := fs.Args()
	if len(files) == 0 {
		fatal("%s", tr("img info: 至少提供一个图片文件", "img info: at least one image file is required"))
	}
	infos := make([]img.Info, 0, len(files))
	failed := false
	for _, p := range files {
		info, err := img.Probe(p)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %s\n", p, trErr(err))
			failed = true
			continue
		}
		infos = append(infos, info)
		if !*jsonOut {
			fmt.Println(imgInfoLine(info))
		}
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(infos, "", "  ")
		fmt.Println(string(b))
	}
	if failed {
		os.Exit(1)
	}
}

func imgCmdResize(args []string, thumb bool) {
	fs := flag.NewFlagSet("img resize", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var f imgFlags
	f.bind(fs)
	size := fs.Int("size", 0, tr("缩略图最长边（仅 thumb 使用）", "thumbnail max edge (thumb only)"))
	if err := fs.Parse(imgPermuteArgs(fs, args)); err != nil {
		os.Exit(2)
	}
	pos := fs.Args()
	if len(pos) != 2 {
		fatal("%s", tr("img resize: 需要 <输入> <输出> 两个路径", "img resize: requires <input> <output> paths"))
	}
	if thumb {
		if *size > 0 {
			f.max = *size
		}
		if f.max <= 0 && f.width <= 0 && f.height <= 0 {
			fatal("%s", tr("img thumb: 必须指定 --size N", "img thumb: --size N is required"))
		}
	} else if f.max <= 0 && f.width <= 0 && f.height <= 0 {
		fatal("%s", tr("img resize: 至少指定 --max / --width / --height 之一（只重编码请用 img compress）", "img resize: specify at least one of --max / --width / --height (use img compress to re-encode only)"))
	}
	guard := img.StartMemGuard(f.memLimitMB)
	defer guard()
	res, err := img.Process(pos[0], pos[1], f.options())
	if err != nil {
		fatal("img: %s", trErr(err))
	}
	if f.jsonOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return
	}
	fmt.Println(imgResultLine(res, pos[1]))
}

func imgCmdCompress(args []string) {
	fs := flag.NewFlagSet("img compress", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var f imgFlags
	f.bind(fs)
	if err := fs.Parse(imgPermuteArgs(fs, args)); err != nil {
		os.Exit(2)
	}
	pos := fs.Args()
	if len(pos) != 2 {
		fatal("%s", tr("img compress: 需要 <输入> <输出> 两个路径", "img compress: requires <input> <output> paths"))
	}
	if f.max > 0 || f.width > 0 || f.height > 0 {
		fatal("%s", tr("img compress: 不接受缩放参数（请用 img resize）", "img compress: resize flags not accepted (use img resize)"))
	}
	guard := img.StartMemGuard(f.memLimitMB)
	defer guard()
	res, err := img.Process(pos[0], pos[1], f.options())
	if err != nil {
		fatal("img: %s", trErr(err))
	}
	if f.jsonOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		return
	}
	fmt.Println(imgResultLine(res, pos[1]))
}

func imgCmdBatch(args []string) {
	fs := flag.NewFlagSet("img batch", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var f imgFlags
	f.bind(fs)
	outDir := fs.String("out-dir", "", tr("输出目录（必填）", "output directory (required)"))
	recursive := fs.Bool("recursive", false, tr("递归子目录", "recurse subdirectories"))
	if err := fs.Parse(imgPermuteArgs(fs, args)); err != nil {
		os.Exit(2)
	}
	pos := fs.Args()
	if len(pos) != 1 {
		fatal("%s", tr("img batch: 需要 <输入目录> 一个参数", "img batch: requires one <input-dir> argument"))
	}
	if *outDir == "" {
		fatal("%s", tr("img batch: 必须指定 --out-dir", "img batch: --out-dir is required"))
	}
	guard := img.StartMemGuard(f.memLimitMB)
	defer guard()
	sum, err := img.Batch(pos[0], *outDir, f.options(), *recursive)
	if err != nil {
		fatal("img batch: %s", trErr(err))
	}
	if f.jsonOut {
		b, _ := json.MarshalIndent(sum, "", "  ")
		fmt.Println(string(b))
	} else {
		for _, it := range sum.Items {
			if it.OK {
				fmt.Println("  ✓ " + imgResultLine(it.Result, it.Dst))
			} else {
				fmt.Printf("  ✗ %s: %s\n", it.Src, trMsg(it.Error))
			}
		}
		fmt.Printf(tr("批量完成: %d 张，成功 %d，失败 %d | 总输入 %s → 总输出 %s | %d ms | 峰值 RSS %.1f MB\n", "Batch done: %d image(s), %d ok, %d failed | %s -> %s | %d ms | peak RSS %.1f MB\n"),
			sum.Total, sum.OK, sum.Failed, imgHumanBytes(sum.SrcBytes), imgHumanBytes(sum.DstBytes),
			sum.ElapsedMS, float64(sum.PeakRSSKB)/1024)
	}
	if sum.Failed > 0 {
		os.Exit(1)
	}
}
