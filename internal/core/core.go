package core

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

const (
	Name     = "NanoEngine"
	Version  = "0.4.18"
	Codename = "NanoOS"
)

// TuneRuntime tunes GC and concurrency for tiny containers while avoiding GC thrash on larger hosts.
func TuneRuntime(softMemBytes int64) {
	if softMemBytes <= 0 {
		softMemBytes = 2 << 20
	}
	if softMemBytes >= 16<<20 {
		procs := runtime.NumCPU()
		if procs > 2 {
			procs = 2
		}
		if procs < 1 {
			procs = 1
		}
		runtime.GOMAXPROCS(procs)
		debug.SetGCPercent(50)
	} else {
		runtime.GOMAXPROCS(1)
		debug.SetGCPercent(15)
	}
	debug.SetMemoryLimit(softMemBytes)
	// Fast post-boot convergence: return startup JSON/init scratch heaps to the OS
	// within 2s instead of waiting 2 minutes, then sweep gently every 60s.
	go func() {
		time.Sleep(600 * time.Millisecond)
		debug.FreeOSMemory()
		time.Sleep(1400 * time.Millisecond)
		debug.FreeOSMemory()
		t := time.NewTicker(60 * time.Second)
		defer t.Stop()
		for range t.C {
			debug.FreeOSMemory()
		}
	}()
}

// NewID returns a short, collision-resistant identifier safe for filenames.
func NewID(prefix string) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	var b [8]byte
	for i := range b {
		b[i] = alphabet[rand.IntN(len(alphabet))]
	}
	return fmt.Sprintf("%s_%s", prefix, string(b[:]))
}

var startTime = time.Now()

func UptimeSec() int64 {
	return int64(time.Since(startTime).Seconds())
}

func NowMS() int64 { return time.Now().UnixMilli() }

func FormatBytes(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for n/div >= unit && exp < 5 {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func SanitizeFilename(name string, maxRunes int) string {
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range name {
		if r < 32 || r == 127 || strings.ContainsRune(`\/:*?"<>|`, r) {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	s := strings.Trim(b.String(), " .")
	if s == "" {
		s = "video"
	}
	if maxRunes > 0 {
		r := []rune(s)
		if len(r) > maxRunes {
			s = string(r[:maxRunes])
		}
	}
	return s
}
