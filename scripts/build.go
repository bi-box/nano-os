//go:build ignore

// Cross-platform build helper. Usage:
//
//	go run scripts/build.go              # builds build/nano-linux-amd64
//	go run scripts/build.go --all        # builds linux/amd64 + linux/arm64
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

func main() {
	all := flag.Bool("all", false, "build linux/amd64 and linux/arm64")
	goos := flag.String("os", "linux", "target GOOS")
	goarch := flag.String("arch", "amd64", "target GOARCH")
	runTests := flag.Bool("test", false, "run go vet and go test before building")
	flag.Parse()

	if *runTests {
		runCmd("go", "vet", "./...")
		runCmd("go", "test", "./...")
	}

	targets := [][2]string{{*goos, *goarch}}
	if *all {
		targets = [][2]string{{"linux", "amd64"}, {"linux", "arm64"}}
	}
	if err := os.MkdirAll("build", 0o755); err != nil {
		fatal(err)
	}
	for _, t := range targets {
		outName := fmt.Sprintf("nano-%s-%s", t[0], t[1])
		if t[0] == "windows" {
			outName += ".exe"
		}
		out := filepath.Join("build", outName)
		args := []string{"build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "-o", out, "./cmd/nano"}
		fmt.Printf("building %s ...\n", out)
		cmd := exec.Command("go", args...)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+t[0], "GOARCH="+t[1])
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fatal(err)
		}
		sum := sha256File(out)
		_ = os.WriteFile(out+".sha256", []byte(fmt.Sprintf("%s  %s\n", sum, outName)), 0o644)
		fi, _ := os.Stat(out)
		mib := float64(fi.Size()) / (1024 * 1024)
		fmt.Printf("  -> %s  %.2f MiB (%d bytes)  sha256=%s\n", out, mib, fi.Size(), sum)
	}
	_ = runtime.GOOS
	_ = strings.TrimSpace
	_ = io.Discard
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
