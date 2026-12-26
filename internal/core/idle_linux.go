//go:build linux

package core

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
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
		// Evict cold page cache before execve so old file cache never stacks into the next role.
		DropPageCacheDeep(filepath.Dir(bin))
		debug.FreeOSMemory()
		if err := syscall.Exec(bin, args, os.Environ()); err != nil {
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
