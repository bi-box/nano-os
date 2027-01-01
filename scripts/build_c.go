//go:build ignore

// Build helper for NanoOS All-in-One C Core (static musl ELF ~108 KiB with pre-gzipped UI).
// Usage:
//   go run scripts/build_c.go              # builds linux/amd64 -> build/nano-hub-c
//   go run scripts/build_c.go --arch arm64 # builds linux/arm64 -> build/nano-hub-c-linux-arm64
//   go run scripts/build_c.go --arch all   # builds linux/amd64 + linux/arm64
package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var (
	htmlCommentRe = regexp.MustCompile(`<!--[\s\S]*?-->`)
	cssBlockRe    = regexp.MustCompile(`(?s)(<style[^>]*>)([\s\S]*?)(</style>)`)
	cssCommentRe  = regexp.MustCompile(`/\*[\s\S]*?\*/`)
	cssSpaceRe    = regexp.MustCompile(`\s+`)
	cssPunctRe    = regexp.MustCompile(`\s*([{};,>~])\s*`)
	cssColonRe    = regexp.MustCompile(`:\s+`)
)

func minifyCSSBlocks(in []byte) []byte {
	return cssBlockRe.ReplaceAllFunc(in, func(m []byte) []byte {
		sub := cssBlockRe.FindSubmatch(m)
		if len(sub) != 4 {
			return m
		}
		css := cssCommentRe.ReplaceAll(sub[2], nil)
		css = cssSpaceRe.ReplaceAll(css, []byte(" "))
		css = cssPunctRe.ReplaceAll(css, []byte("$1"))
		css = cssColonRe.ReplaceAll(css, []byte(":"))
		css = bytes.ReplaceAll(css, []byte(";}"), []byte("}"))
		css = bytes.TrimSpace(css)
		var b bytes.Buffer
		b.Write(sub[1])
		b.Write(css)
		b.Write(sub[3])
		return b.Bytes()
	})
}

func main() {
	archFlag := flag.String("arch", "amd64", "target arch: amd64, arm64, or all")
	flag.Parse()

	// 1. Minify + gzip Go panel UI asset (internal/web/ui/index.html.gz).
	if uiRaw, err := os.ReadFile("internal/web/ui/index.html"); err == nil {
		uiMin := lightMinifyHTML(minifyCSSBlocks(htmlCommentRe.ReplaceAll(uiRaw, nil)))
		gzBytes := gzipBest(uiMin)
		if err := os.WriteFile("internal/web/ui/index.html.gz", gzBytes, 0o644); err != nil {
			fatal(err)
		}
		fmt.Printf("asset %-26s raw=%6d B -> min=%6d B -> gz=%5d B\n", "internal/web/ui/index.html", len(uiRaw), len(uiMin), len(gzBytes))
	}

	// 2. Minify + gzip NanoOS all-in-one C UI -> cmd/hub/hub.html.gz & cmd/hub-c/ui_html_gz.h
	hubRaw, err := os.ReadFile("cmd/hub/hub.html")
	if err != nil {
		fatal(err)
	}
	hubMin := lightMinifyHTML(minifyCSSBlocks(htmlCommentRe.ReplaceAll(hubRaw, nil)))
	hubGz := gzipBest(hubMin)
	if err := os.WriteFile("cmd/hub/hub.html.gz", hubGz, 0o644); err != nil {
		fatal(err)
	}
	if err := writeCHeader("cmd/hub-c/ui_html_gz.h", "cmd/hub/hub.html (gzip -9)", "ui_html_gz", hubGz); err != nil {
		fatal(err)
	}
	fmt.Printf("asset %-26s raw=%6d B -> min=%6d B -> gz=%5d B -> cmd/hub-c/ui_html_gz.h\n", "cmd/hub/hub.html", len(hubRaw), len(hubMin), len(hubGz))

	// 3. Compile All-in-One static musl C Core binary for requested architecture(s).
	zig := findZig()
	if zig == "" {
		fatal(fmt.Errorf("zig not found (checked build/zig/... and PATH)"))
	}
	fmt.Printf("using compiler: %s cc\n", zig)
	if err := os.MkdirAll("build", 0o755); err != nil {
		fatal(err)
	}

	type target struct {
		arch, zigTarget, out string
		writeDefault         bool
	}
	var targets []target
	switch *archFlag {
	case "amd64":
		targets = []target{{"amd64", "x86_64-linux-musl", "build/nano-hub-c", true}}
	case "arm64":
		targets = []target{{"arm64", "aarch64-linux-musl", "build/nano-hub-c-linux-arm64", false}}
	case "all":
		targets = []target{
			{"amd64", "x86_64-linux-musl", "build/nano-hub-c-linux-amd64", true},
			{"arm64", "aarch64-linux-musl", "build/nano-hub-c-linux-arm64", false},
		}
	default:
		fatal(fmt.Errorf("unsupported --arch %q (use amd64, arm64, or all)", *archFlag))
	}

	for _, t := range targets {
		args := []string{
			"cc", "-target", t.zigTarget, "-static",
			"-Oz", "-s", "-flto", "-fno-ident",
			"-ffunction-sections", "-fdata-sections", "-Wl,--gc-sections", "-Wl,--build-id=none",
			"-fno-unwind-tables", "-fno-asynchronous-unwind-tables", "-fomit-frame-pointer",
			"-Wall", "-Wextra",
			"-Icmd/hub-c",
			"cmd/hub-c/core.c",
			"cmd/hub-c/crypto.c",
			"cmd/hub-c/role_sys.c",
			"cmd/hub-c/role_files.c",
			"cmd/hub-c/role_publish.c",
			"cmd/hub-c/mod_shell_net.c",
			"cmd/hub-c/role_hub.c",
			"-o", t.out,
		}
		cmd := exec.Command(zig, args...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fatal(fmt.Errorf("compile %s (%s): %w", t.out, t.zigTarget, err))
		}
		data, err := os.ReadFile(t.out)
		if err != nil {
			fatal(err)
		}
		sum := sha256.Sum256(data)
		hexSum := hex.EncodeToString(sum[:])
		_ = os.WriteFile(t.out+".sha256", []byte(fmt.Sprintf("%s  %s\n", hexSum, filepath.Base(t.out))), 0o644)
		if t.writeDefault && t.out != "build/nano-hub-c" {
			_ = os.WriteFile("build/nano-hub-c", data, 0o755)
			_ = os.WriteFile("build/nano-hub-c.sha256", []byte(fmt.Sprintf("%s  nano-hub-c\n", hexSum)), 0o644)
		}
		if t.arch == "amd64" {
			_ = os.WriteFile("build/hub_c.b64", []byte(base64.StdEncoding.EncodeToString(data)), 0o644)
		}
		fmt.Printf("  -> %-28s %6.2f KiB (%6d B)  sha256=%s\n", t.out, float64(len(data))/1024.0, len(data), hexSum[:16])
	}
}

func gzipBest(in []byte) []byte {
	var gz bytes.Buffer
	w, _ := gzip.NewWriterLevel(&gz, gzip.BestCompression)
	_, _ = w.Write(in)
	_ = w.Close()
	return gz.Bytes()
}

func lightMinifyHTML(in []byte) []byte {
	lines := strings.Split(strings.ReplaceAll(string(in), "\r\n", "\n"), "\n")
	var out bytes.Buffer
	out.Grow(len(in))
	inPre := false
	for _, ln := range lines {
		low := strings.ToLower(ln)
		if strings.Contains(low, "<pre") || strings.Contains(low, "<textarea") {
			inPre = true
		}
		if inPre {
			out.WriteString(ln)
			out.WriteByte('\n')
		} else {
			t := strings.TrimSpace(ln)
			if t == "" {
				continue
			}
			out.WriteString(t)
			out.WriteByte('\n')
		}
		if strings.Contains(low, "</pre>") || strings.Contains(low, "</textarea>") {
			inPre = false
		}
	}
	return out.Bytes()
}

func writeCHeader(dst, src, sym string, data []byte) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "/* generated from %s (%d bytes) */\n", src, len(data))
	fmt.Fprintf(&b, "static const unsigned char %s[] = {", sym)
	for i, c := range data {
		if i > 0 {
			b.WriteByte(',')
		}
		if i%24 == 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "%d", c)
	}
	fmt.Fprintf(&b, "\n};\nstatic const size_t %s_len = %d;\n", sym, len(data))
	return os.WriteFile(dst, b.Bytes(), 0o644)
}

func findZig() string {
	candidates := []string{
		filepath.Join("build", "zig", "zig-windows-x86_64-0.13.0", "zig.exe"),
		filepath.Join("build", "zig", "zig-linux-x86_64-0.13.0", "zig"),
	}
	if runtime.GOOS != "windows" {
		candidates = append([]string{filepath.Join("build", "zig", "zig-linux-x86_64-0.13.0", "zig")}, candidates...)
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath("zig"); err == nil {
		return p
	}
	return ""
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "build_c error:", err)
	os.Exit(1)
}
