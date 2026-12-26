//go:build ignore

// Universal 1-command SSH deployer for Debian, Ubuntu, and Alpine (amd64 / arm64).
// Cross-compiles the 2-binary NanoOS bundle locally, streams it to real disk (NEVER /tmp!),
// and invokes deploy/install.sh on the remote server.
//
// Usage:
//   go run scripts/deploy.go --ssh root@your-server
//   go run scripts/deploy.go --ssh nano-dal --port 80 --arch amd64
package main

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func main() {
	sshHost := flag.String("ssh", envOr("NANO_SSH_HOST", "nano-dal"), "SSH target (user@host or ~/.ssh/config alias)")
	sshPort := flag.String("ssh-port", "", "optional SSH port (-p)")
	dir := flag.String("dir", "/opt/nano", "remote install directory on real disk")
	port := flag.String("port", "80", "panel listen port on target")
	arch := flag.String("arch", "auto", "target arch: auto, amd64, or arm64")
	skipBuild := flag.Bool("skip-build", false, "skip local build (reuse existing build/dist/)")
	skipTest := flag.Bool("skip-test", true, "skip local go test before deploy")
	flag.Parse()

	targetArch := *arch
	if targetArch == "auto" {
		fmt.Printf("==> detecting remote architecture on %s ...\n", *sshHost)
		out := strings.TrimSpace(sshOut(*sshHost, *sshPort, "uname -m"))
		switch out {
		case "x86_64", "amd64":
			targetArch = "amd64"
		case "aarch64", "arm64":
			targetArch = "arm64"
		default:
			fatal("unsupported remote arch %q (pass --arch amd64|arm64)", out)
		}
		fmt.Printf("  -> detected arch: %s\n", targetArch)
	}

	if !*skipBuild {
		args := []string{"run", "scripts/build.go", "--release"}
		if !*skipTest {
			args = append(args, "--test")
		}
		runLocal("go", args...)
	}

	tgzPath := filepath.Join("build", "dist", fmt.Sprintf("nano-linux-%s.tar.gz", targetArch))
	instPath := filepath.Join("build", "dist", "install.sh")
	if _, err := os.Stat(tgzPath); err != nil {
		fatal("missing release tarball %s (run without --skip-build)", tgzPath)
	}

	pushDir := strings.TrimRight(*dir, "/") + "/.push"
	fmt.Printf("==> streaming 2-binary bundle -> %s:%s (bypassing /tmp)...\n", *sshHost, pushDir)
	sshPipe(*sshHost, *sshPort, fmt.Sprintf("mkdir -p %s && chmod 700 %s && cat > %s/nano-linux-%s.tar.gz",
		shellQ(pushDir), shellQ(pushDir), shellQ(pushDir), targetArch), tgzPath)
	sshPipe(*sshHost, *sshPort, fmt.Sprintf("cat > %s/install.sh && chmod 755 %s/install.sh",
		shellQ(pushDir), shellQ(pushDir)), instPath)

	fmt.Printf("==> running install.sh on %s (Debian/Ubuntu/Alpine auto-detect)...\n", *sshHost)
	remoteCmd := fmt.Sprintf("sh %s/install.sh --from-dir %s --dir %s --port %s; rc=$?; rm -rf %s; exit $rc",
		shellQ(pushDir), shellQ(pushDir), shellQ(*dir), shellQ(*port), shellQ(pushDir))
	sshExec(*sshHost, *sshPort, remoteCmd)
}

func sshArgs(host, port, remoteCmd string) []string {
	args := []string{"-o", "ConnectTimeout=15"}
	if port != "" {
		args = append(args, "-p", port)
	}
	args = append(args, host, remoteCmd)
	return args
}

func sshOut(host, port, remoteCmd string) string {
	c := exec.Command("ssh", sshArgs(host, port, remoteCmd)...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		fatal("ssh %s failed: %v\n%s", host, err, errb.String())
	}
	return out.String()
}

func sshExec(host, port, remoteCmd string) {
	c := exec.Command("ssh", sshArgs(host, port, remoteCmd)...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		fatal("remote install failed: %v", err)
	}
}

func sshPipe(host, port, remoteCmd, localFile string) {
	f, err := os.Open(localFile)
	if err != nil {
		fatal("open %s: %v", localFile, err)
	}
	defer f.Close()
	c := exec.Command("ssh", sshArgs(host, port, remoteCmd)...)
	c.Stdin = f
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		fatal("stream %s failed: %v", localFile, err)
	}
}

func runLocal(name string, args ...string) {
	c := exec.Command(name, args...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		fatal("%s %v: %v", name, args, err)
	}
}

func shellQ(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(format string, a ...any) {
	_, _ = io.WriteString(os.Stderr, fmt.Sprintf("[deploy] "+format+"\n", a...))
	os.Exit(1)
}
