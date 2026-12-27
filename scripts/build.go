//go:build ignore

// Cross-platform build & 2-binary release packager for NanoOS.
// Usage:
//
//	go run scripts/build.go              # builds build/nano-linux-amd64
//	go run scripts/build.go --all        # builds linux/amd64 + linux/arm64 Go binaries
//	go run scripts/build.go --release    # builds 2-binary release tarballs (amd64 + arm64) in build/dist/
//	go run scripts/build.go --modular    # builds full + Go hub + 5 sub-panel variants
package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	all := flag.Bool("all", false, "build linux/amd64 and linux/arm64")
	modular := flag.Bool("modular", false, "build full + Go hub + pruned sub-panels")
	release := flag.Bool("release", false, "build 2-binary NanoOS release tarballs (linux/amd64 + linux/arm64) in build/dist/")
	goos := flag.String("os", "linux", "target GOOS")
	goarch := flag.String("arch", "amd64", "target GOARCH")
	runTests := flag.Bool("test", false, "run go vet and go test before building")
	flag.Parse()

	if *runTests {
		runCmd("go", "vet", "./...")
		subTags := []string{"panel_tasks", "panel_media", "panel_vault", "panel_ops", "panel_studio", "panel_tools"}
		for _, t := range subTags {
			runCmd("go", "vet", "-tags", t, "./cmd/panel", "./internal/web")
		}
		runCmd("go", "test", "-count=1", "./...")
		for _, t := range subTags {
			runCmd("go", "test", "-count=1", "-tags", t, "./internal/web")
		}
	}

	if err := os.MkdirAll("build", 0o755); err != nil {
		fatal(err)
	}

	if *release {
		buildRelease()
		return
	}

	if *modular {
		mods := []struct{ out, tag, pkg string }{
			{"nano-full", "", "./cmd/nano"},
			{"nano-hub", "", "./cmd/hub"},
			{"nano-mod-tasks", "panel_tasks", "./cmd/panel"},
			{"nano-mod-media", "panel_media", "./cmd/panel"},
			{"nano-mod-vault", "panel_vault", "./cmd/panel"},
			{"nano-mod-ops", "panel_ops", "./cmd/panel"},
			{"nano-mod-studio", "panel_studio", "./cmd/panel"},
		}
		for _, m := range mods {
			buildOne(filepath.Join("build", m.out), *goos, *goarch, m.tag, m.pkg)
		}
		return
	}

	targets := [][2]string{{*goos, *goarch}}
	if *all {
		targets = [][2]string{{"linux", "amd64"}, {"linux", "arm64"}}
	}
	for _, t := range targets {
		outName := fmt.Sprintf("nano-%s-%s", t[0], t[1])
		if t[0] == "windows" {
			outName += ".exe"
		}
		buildOne(filepath.Join("build", outName), t[0], t[1], "", "./cmd/nano")
	}
}

func buildRelease() {
	distDir := filepath.Join("build", "dist")
	if err := os.MkdirAll(distDir, 0o755); err != nil {
		fatal(err)
	}
	// 1. Build UI assets + dual-arch C Core binaries.
	runCmd("go", "run", "scripts/build_c.go", "--arch", "all")

	// 2. Copy install.sh with guaranteed Unix LF line endings.
	instRaw, err := os.ReadFile(filepath.Join("deploy", "install.sh"))
	if err != nil {
		fatal(err)
	}
	instLF := bytes.ReplaceAll(instRaw, []byte("\r\n"), []byte("\n"))
	instDst := filepath.Join(distDir, "install.sh")
	if err := os.WriteFile(instDst, instLF, 0o755); err != nil {
		fatal(err)
	}

	var distSums strings.Builder
	fmt.Fprintf(&distSums, "%s  install.sh\n", sha256Bytes(instLF))

	for _, arch := range []string{"amd64", "arm64"} {
		goOut := filepath.Join("build", "nano-full-linux-"+arch)
		buildOne(goOut, "linux", arch, "", "./cmd/nano")
		if arch == "amd64" {
			if raw, err := os.ReadFile(goOut); err == nil {
				_ = os.WriteFile(filepath.Join("build", "nano-full"), raw, 0o755)
			}
		}

		cPath := filepath.Join("build", "nano-hub-c-linux-"+arch)
		cBytes, err := os.ReadFile(cPath)
		if err != nil {
			fatal(err)
		}
		goBytes, err := os.ReadFile(goOut)
		if err != nil {
			fatal(err)
		}

		innerSums := fmt.Sprintf("%s  nano\n%s  nano-full\n", sha256Bytes(cBytes), sha256Bytes(goBytes))
		tgzName := fmt.Sprintf("nano-linux-%s.tar.gz", arch)
		tgzPath := filepath.Join(distDir, tgzName)
		if err := writeReleaseTarGz(tgzPath, []tarItem{
			{name: "nano", data: cBytes, mode: 0o755},
			{name: "nano-full", data: goBytes, mode: 0o755},
			{name: "install.sh", data: instLF, mode: 0o755},
			{name: "SHA256SUMS", data: []byte(innerSums), mode: 0o644},
		}); err != nil {
			fatal(err)
		}
		fi, _ := os.Stat(tgzPath)
		sum := sha256File(tgzPath)
		fmt.Fprintf(&distSums, "%s  %s\n", sum, tgzName)
		fmt.Printf("release -> %-34s %5.2f MiB  sha256=%s\n", tgzPath, float64(fi.Size())/1048576, sum[:16])
	}

	// 3. Build Windows standalone bundles (amd64 + arm64) + install.ps1.
	ps1Raw, err := os.ReadFile(filepath.Join("deploy", "install.ps1"))
	if err != nil {
		fatal(err)
	}
	ps1Win := ensureUTF8BOMCRLF(ps1Raw)
	ps1Dst := filepath.Join(distDir, "install.ps1")
	if err := os.WriteFile(ps1Dst, ps1Win, 0o644); err != nil {
		fatal(err)
	}
	fmt.Fprintf(&distSums, "%s  install.ps1\n", sha256Bytes(ps1Win))

	batRaw, err := os.ReadFile(filepath.Join("deploy", "start-windows.bat"))
	if err != nil {
		fatal(err)
	}
	batWin := ensureCRLF(batRaw)

	for _, arch := range []string{"amd64", "arm64"} {
		winOut := filepath.Join("build", "nano-windows-"+arch+".exe")
		buildOne(winOut, "windows", arch, "", "./cmd/nano")
		winBytes, err := os.ReadFile(winOut)
		if err != nil {
			fatal(err)
		}
		innerSums := fmt.Sprintf("%s  nano.exe\n", sha256Bytes(winBytes))
		zipName := fmt.Sprintf("nano-windows-%s.zip", arch)
		zipPath := filepath.Join(distDir, zipName)
		if err := writeReleaseZip(zipPath, []tarItem{
			{name: "nano.exe", data: winBytes},
			{name: "install.ps1", data: ps1Win},
			{name: "start-nano.bat", data: batWin},
			{name: "SHA256SUMS", data: []byte(innerSums)},
		}); err != nil {
			fatal(err)
		}
		fi, _ := os.Stat(zipPath)
		sum := sha256File(zipPath)
		fmt.Fprintf(&distSums, "%s  %s\n", sum, zipName)
		fmt.Printf("release -> %-34s %5.2f MiB  sha256=%s\n", zipPath, float64(fi.Size())/1048576, sum[:16])
	}

	// 4. Build Android Termux/CLI bundles (arm64 + armv7) + install-android.sh.
	andRaw, err := os.ReadFile(filepath.Join("deploy", "install-android.sh"))
	if err != nil {
		fatal(err)
	}
	andLF := bytes.ReplaceAll(andRaw, []byte("\r\n"), []byte("\n"))
	andDst := filepath.Join(distDir, "install-android.sh")
	if err := os.WriteFile(andDst, andLF, 0o755); err != nil {
		fatal(err)
	}
	fmt.Fprintf(&distSums, "%s  install-android.sh\n", sha256Bytes(andLF))

	for _, arch := range []string{"arm64", "arm"} {
		var binBytes []byte
		if arch == "arm64" {
			// Reuse already-built linux/arm64 static binary (includes Android DNS fallback + seccomp guards).
			binBytes, err = os.ReadFile(filepath.Join("build", "nano-full-linux-arm64"))
			if err != nil {
				fatal(err)
			}
		} else {
			armOut := filepath.Join("build", "nano-android-arm")
			buildOne(armOut, "linux", "arm", "", "./cmd/nano")
			binBytes, err = os.ReadFile(armOut)
			if err != nil {
				fatal(err)
			}
		}
		innerSums := fmt.Sprintf("%s  nano\n", sha256Bytes(binBytes))
		tgzName := fmt.Sprintf("nano-android-%s.tar.gz", arch)
		tgzPath := filepath.Join(distDir, tgzName)
		if err := writeReleaseTarGz(tgzPath, []tarItem{
			{name: "nano", data: binBytes, mode: 0o755},
			{name: "install-android.sh", data: andLF, mode: 0o755},
			{name: "SHA256SUMS", data: []byte(innerSums), mode: 0o644},
		}); err != nil {
			fatal(err)
		}
		fi, _ := os.Stat(tgzPath)
		sum := sha256File(tgzPath)
		fmt.Fprintf(&distSums, "%s  %s\n", sum, tgzName)
		fmt.Printf("release -> %-34s %5.2f MiB  sha256=%s\n", tgzPath, float64(fi.Size())/1048576, sum[:16])
	}

	if err := os.WriteFile(filepath.Join(distDir, "SHA256SUMS"), []byte(distSums.String()), 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("release -> %s ready!\n", distDir)
}

func ensureCRLF(b []byte) []byte {
	lf := bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
	return bytes.ReplaceAll(lf, []byte("\n"), []byte("\r\n"))
}

func ensureUTF8BOMCRLF(b []byte) []byte {
	b = bytes.TrimPrefix(b, []byte{0xEF, 0xBB, 0xBF})
	return append([]byte{0xEF, 0xBB, 0xBF}, ensureCRLF(b)...)
}

func writeReleaseZip(dst string, items []tarItem) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for _, it := range items {
		hdr := &zip.FileHeader{
			Name:   it.name,
			Method: zip.Deflate,
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			return err
		}
		if _, err := w.Write(it.data); err != nil {
			return err
		}
	}
	return zw.Close()
}

type tarItem struct {
	name string
	data []byte
	mode int64
}

func writeReleaseTarGz(dst string, items []tarItem) error {
	f, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer f.Close()
	gzw, err := gzip.NewWriterLevel(f, gzip.BestCompression)
	if err != nil {
		return err
	}
	tw := tar.NewWriter(gzw)
	for _, it := range items {
		hdr := &tar.Header{
			Name: it.name,
			Mode: it.mode,
			Size: int64(len(it.data)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := tw.Write(it.data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gzw.Close()
}

func buildOne(out, goos, goarch, tag, pkg string) {
	args := []string{"build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid="}
	if tag != "" {
		args = append(args, "-tags", tag)
	}
	args = append(args, "-o", out, pkg)
	fmt.Printf("building %s ...\n", out)
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fatal(err)
	}
	sum := sha256File(out)
	_ = os.WriteFile(out+".sha256", []byte(fmt.Sprintf("%s  %s\n", sum, filepath.Base(out))), 0o644)
	fi, _ := os.Stat(out)
	mib := float64(fi.Size()) / (1024 * 1024)
	fmt.Printf("  -> %s  %.2f MiB (%d bytes)  sha256=%s\n", out, mib, fi.Size(), sum[:16])
}

func sha256Bytes(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func sha256File(p string) string {
	f, err := os.Open(p)
	if err != nil {
		fatal(err)
	}
	defer f.Close()
	h := sha256.New()
	_, _ = io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil))
}

func runCmd(name string, args ...string) {
	c := exec.Command(name, args...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "build error:", err)
	os.Exit(1)
}
