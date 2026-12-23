package runner

import (
	"bytes"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type atomicCounter struct{ a atomic.Int64 }

func TestEchoSuccess(t *testing.T) {
	var buf bytes.Buffer
	h, err := Start(Options{Command: "echo nano_ok", LogWriter: &buf, Timeout: 10 * time.Second, MemLimitMB: -1})
	if err != nil {
		t.Fatal(err)
	}
	res := h.Wait()
	if res.Status != "success" || res.ExitCode != 0 {
		t.Fatalf("unexpected result: %+v stderr=%s", res, buf.String())
	}
	if !strings.Contains(buf.String(), "nano_ok") {
		t.Fatalf("missing output: %s", buf.String())
	}
}

func TestLogCap(t *testing.T) {
	// Deterministic cross-platform test of the limitWriter used on the pipe pump.
	var buf bytes.Buffer
	var counter atomicCounter
	lw := &limitWriter{w: &buf, max: 2048, counter: &counter.a}
	chunk := make([]byte, 512)
	for i := 0; i < 40; i++ {
		if _, err := lw.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if buf.Len() > 2150 {
		t.Fatalf("log cap not enforced: wrote %d bytes", buf.Len())
	}
	if !strings.Contains(buf.String(), "output truncated") {
		t.Fatalf("expected truncation marker in log")
	}
}

func TestTimeoutKillsProcess(t *testing.T) {
	cmd := "sleep 30"
	if runtime.GOOS == "windows" {
		cmd = "ping -n 30 127.0.0.1 >NUL"
	}
	var buf bytes.Buffer
	h, err := Start(Options{Command: cmd, LogWriter: &buf, Timeout: 1200 * time.Millisecond, MemLimitMB: -1})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan Result, 1)
	go func() { done <- h.Wait() }()
	select {
	case res := <-done:
		if res.Status != "timeout" {
			t.Fatalf("expected timeout, got %+v", res)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("timeout watchdog failed to stop hung process")
	}
}
