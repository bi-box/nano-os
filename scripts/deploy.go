//go:build ignore

// Deploy NanoEngine to the target chicken over SSH (never touches target tmpfs /tmp!).
// Usage:
//
//	go run scripts/deploy.go                        # deploys to ssh alias nano-dal
//	go run scripts/deploy.go --ssh myhost --dir /opt/nano
package main

import (
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

func main() {
	sshHost := flag.String("ssh", envOr("NANO_SSH_HOST", "nano-dal"), "SSH host or ~/.ssh/config alias")
	dir := flag.String("dir", "/opt/nano", "install directory on target overlay disk")
	skipTest := flag.Bool("skip-test", false, "skip local go test")
	flag.Parse()

	if !*skipTest {
		run("", "go", "test", "./...")
	}

	out := "build/nano-linux-amd64"
	if err := os.MkdirAll("build", 0o755); err != nil {
		fatal(err)
	}
	fmt.Println("==> cross-compiling static linux/amd64 binary...")
	c := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "-o", out, "./cmd/nano")
	c.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64")
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		fatal(err)
	}

	fmt.Printf("==> preparing target directory %s (on overlay disk, not /tmp)...\n", *dir)
	sshRun(*sshHost, fmt.Sprintf("mkdir -p %s/data && chmod 700 %s %s/data", shellQ(*dir), shellQ(*dir), shellQ(*dir)), "")

	remoteUpload := *dir + "/.nano.upload"
	fmt.Println("==> uploading binary via scp to", remoteUpload)
	run("", "scp", "-o", "BatchMode=yes", out, sshTarget(*sshHost, remoteUpload))
	// Normalize CRLF -> LF before upload: a CRLF shebang (#!/sbin/openrc-run\r) breaks rc-service on Alpine!
	openrcBytes, err := os.ReadFile("deploy/nano.openrc")
	if err != nil {
		fatal(err)
	}
	openrcLF := strings.ReplaceAll(strings.ReplaceAll(string(openrcBytes), "\r\n", "\n"), "\r", "\n")
	openrcTmp := filepath.Join("build", "nano.openrc")
	if err := os.WriteFile(openrcTmp, []byte(openrcLF), 0o644); err != nil {
		fatal(err)
	}
	run("", "scp", "-o", "BatchMode=yes", openrcTmp, sshTarget(*sshHost, "/etc/init.d/nano"))

	// Create /etc/nano.env on first install only (never overwrite existing password/settings).
	var envBuf strings.Builder
	envBuf.WriteString(fmt.Sprintf("NANO_LISTEN=\":80\"\nNANO_DATA_DIR=%s\nNANO_ADMIN_PASSWORD=%s\n", strings.TrimRight(*dir, "/")+"/data", randomPassword(20)))
	remoteCheck := fmt.Sprintf("if [ ! -f /etc/nano.env ]; then umask 077; cat > /etc/nano.env; chmod 600 /etc/nano.env; echo CREATED_ENV; else echo PRESERVED_ENV; fi")
	sshRun(*sshHost, remoteCheck, envBuf.String())

	script := `set -e
DIR=` + shellQ(*dir) + `
chmod 0755 "$DIR/.nano.upload"
chmod 0755 /etc/init.d/nano
chmod 600 /etc/nano.env
chown -R root:root "$DIR/data" 2>/dev/null || true
mv -f "$DIR/.nano.upload" "$DIR/nano"
# Ensure service enabled in OpenRC default runlevel
rc-update add nano default >/dev/null 2>&1 || true
# Restart cleanly with bounded timeout so deploy never hangs
rc-service nano stop >/dev/null 2>&1 || true
sleep 0.8
rc-service nano start
sleep 1.5
rc-service nano status
# Wait for readiness: PBKDF2 password verification on 1 vCPU may take 1-3s at startup.
i=0
while [ $i -lt 30 ]; do
  if curl -fsS -m 3 http://127.0.0.1:80/api/health; then
    echo ""
    echo HEALTH_OK
    break
  fi
  i=$((i+1))
  sleep 0.6
done
if [ $i -ge 30 ]; then
  echo HEALTH_TIMEOUT
  exit 1
fi
`
	fmt.Println("==> activating service & running health check...")
	outStr := sshRun(*sshHost, "sh -s", script)
	fmt.Println(outStr)
	if !strings.Contains(outStr, "HEALTH_OK") {
		fmt.Fprintln(os.Stderr, "health check did not report HEALTH_OK; dumping recent logs:")
		fmt.Println(sshRun(*sshHost, "tail -n 40 /var/log/nano.log 2>/dev/null || true", ""))
		os.Exit(1)
	}
	time.Sleep(200 * time.Millisecond)
	fmt.Println("==> Deploy completed.")
	fmt.Println("SSH entry : ssh root@2602:fdb7:0:aa3::2c -p 42821  (or: ssh", *sshHost+")")
	fmt.Println("Panel URL : http://[2602:fdb7:0:aa3::2c]:8745  (or :14163)")
}

func sshTarget(host, remote string) string {
	if strings.Contains(host, "@") {
		return host + ":" + remote
	}
	return host + ":" + remote
}

func sshRun(host, remoteCmd, stdin string) string {
	cmd := exec.Command("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=20", host, remoteCmd)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	b, err := cmd.CombinedOutput()
	if err != nil {
		fatal(fmt.Errorf("ssh %s failed: %w\n%s", remoteCmd, err, string(b)))
	}
	return string(b)
}

func run(dir, name string, args ...string) {
	c := exec.Command(name, args...)
	c.Dir = dir
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		fatal(fmt.Errorf("%s %v: %w", name, args, err))
	}
}

func shellQ(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func randomPassword(n int) string {
	const alpha = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alpha[int(b[i])%len(alpha)]
	}
	return string(b)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "deploy failed:", err)
	os.Exit(1)
}

var _ = io.Discard
