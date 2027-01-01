//go:build linux

package core

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var hubReturn struct {
	mu         sync.Mutex
	target     string
	args       []string
	idleSec    int64
	beforeExec func()
	triggered  bool
	listener   net.Listener
}

// ListenOrInherit reuses an inherited listening socket passed via NANO_LISTEN_FD
// across execve (zero port-closed window, zero 502 Bad Gateway behind reverse proxies),
// or falls back to net.Listen on normal startup.
func ListenOrInherit(network, addr string) (net.Listener, error) {
	if raw := strings.TrimSpace(os.Getenv("NANO_LISTEN_FD")); raw != "" {
		_ = os.Unsetenv("NANO_LISTEN_FD")
		if fd, err := strconv.Atoi(raw); err == nil && fd >= 3 {
			// Immediately restore FD_CLOEXEC so child processes never inherit the server socket.
			_, _, _ = syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_SETFD, syscall.FD_CLOEXEC)
			if acc, err := syscall.GetsockoptInt(fd, syscall.SOL_SOCKET, 30 /* SO_ACCEPTCONN */); err == nil && acc == 1 {
				f := os.NewFile(uintptr(fd), "nano-listen-inherit")
				if f != nil {
					ln, lerr := net.FileListener(f)
					_ = f.Close()
					if lerr == nil && ln != nil {
						hubReturn.mu.Lock()
						hubReturn.listener = ln
						hubReturn.mu.Unlock()
						fmt.Fprintf(os.Stderr, "[nano-idle] inherited listening socket fd=%d\n", fd)
						return ln, nil
					}
				}
			}
		}
	}
	ln, err := net.Listen(network, addr)
	if err != nil {
		return nil, err
	}
	hubReturn.mu.Lock()
	hubReturn.listener = ln
	hubReturn.mu.Unlock()
	return ln, nil
}

// HasHubReturn reports whether this process was launched by a hub with --idle-exec.
func HasHubReturn() bool {
	hubReturn.mu.Lock()
	defer hubReturn.mu.Unlock()
	return hubReturn.target != ""
}

// HubExecTarget returns the configured hub binary path and idle timeout seconds.
func HubExecTarget() (string, int64) {
	hubReturn.mu.Lock()
	defer hubReturn.mu.Unlock()
	return hubReturn.target, hubReturn.idleSec
}

func buildExecEnvWithListener() ([]string, *os.File) {
	rawEnv := os.Environ()
	env := make([]string, 0, len(rawEnv)+1)
	for _, kv := range rawEnv {
		if !strings.HasPrefix(kv, "NANO_LISTEN_FD=") {
			env = append(env, kv)
		}
	}
	hubReturn.mu.Lock()
	ln := hubReturn.listener
	hubReturn.mu.Unlock()
	type fileListener interface {
		File() (*os.File, error)
	}
	if fl, ok := ln.(fileListener); ok {
		if f, err := fl.File(); err == nil && f != nil {
			// Clear FD_CLOEXEC on the dup'd listener fd so it survives syscall.Exec.
			_, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_SETFD, 0)
			if errno == 0 && f.Fd() >= 3 {
				env = append(env, "NANO_LISTEN_FD="+strconv.FormatUint(uint64(f.Fd()), 10))
				return env, f
			}
			_ = f.Close()
		}
	}
	return env, nil
}

// TriggerExec replaces the current process image with bin/args after delay,
// invoking the registered beforeExec cleanup callback first.
func TriggerExec(bin string, args []string, delay time.Duration) bool {
	if bin == "" {
		return false
	}
	hubReturn.mu.Lock()
	if hubReturn.triggered {
		hubReturn.mu.Unlock()
		return false
	}
	hubReturn.triggered = true
	before := hubReturn.beforeExec
	hubReturn.mu.Unlock()

	go func() {
		if delay > 0 {
			time.Sleep(delay)
		}
		fmt.Fprintf(os.Stderr, "[nano-idle] switching process image -> %s\n", bin)
		if before != nil {
			before()
		}
		// Only evict full binary page cache when returning to C hub; keep nano-full warm when switching Go modes.
		if filepath.Base(bin) != "nano-full" {
			DropPageCacheDeep(filepath.Dir(bin))
		} else {
			_ = ReclaimCgroupPageCache(false)
		}
		debug.FreeOSMemory()
		env, inheritFile := buildExecEnvWithListener()
		if err := syscall.Exec(bin, args, env); err != nil {
			if inheritFile != nil {
				_ = inheritFile.Close()
			}
			fmt.Fprintf(os.Stderr, "[nano-idle] exec %s failed: %v\n", bin, err)
			hubReturn.mu.Lock()
			hubReturn.triggered = false
			hubReturn.mu.Unlock()
		}
	}()
	return true
}

// TriggerHubReturn schedules an immediate in-place syscall.Exec back to the hub
// after delay (allowing the HTTP response to flush first).
func TriggerHubReturn(delay time.Duration) bool {
	hubReturn.mu.Lock()
	target, args := hubReturn.target, hubReturn.args
	hubReturn.mu.Unlock()
	if target == "" {
		return false
	}
	return TriggerExec(target, args, delay)
}

// StartIdleExec replaces the current process image with target after idleSec
// without HTTP activity. The PID is preserved (OpenRC supervise-daemon keeps
// tracking it), while the old role's Go heap, code mappings and goroutines are
// completely released by the kernel. beforeExec tears down child processes
// (such as the SSH tunnel) so they are not orphaned across the exec.
func StartIdleExec(idleSec int64, target string, args []string, beforeExec func()) {
	if target == "" || idleSec <= 0 {
		return
	}
	hubReturn.mu.Lock()
	hubReturn.target = target
	hubReturn.args = args
	hubReturn.idleSec = idleSec
	hubReturn.beforeExec = beforeExec
	hubReturn.mu.Unlock()

	TouchActivity()
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for range t.C {
			last := LastActivity()
			if last > 0 && time.Since(time.Unix(0, last)) >= time.Duration(idleSec)*time.Second {
				TriggerHubReturn(0)
				return
			}
		}
	}()
}
