package core

import (
	"fmt"
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"
)

const (
	Name     = "NanoEngine"
	Version  = "0.1.0"
	Codename = "Dallas Seed"
)

// TuneRuntime pins the process to tiny memory footprints on 1-vCPU / 64MB boxes.
func TuneRuntime(softMemBytes int64) {
	runtime.GOMAXPROCS(1)
	debug.SetGCPercent(30)
	if softMemBytes <= 0 {
		softMemBytes = 24 << 20
	}
	debug.SetMemoryLimit(softMemBytes)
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

// AtomicallyInt64 is a tiny helper wrapper used for cross-goroutine counters.
type AtomicInt64 struct{ v atomic.Int64 }

func (a *AtomicInt64) Add(d int64) int64              { return a.v.Add(d) }
func (a *AtomicInt64) Load() int64                    { return a.v.Load() }
func (a *AtomicInt64) Store(n int64)                  { a.v.Store(n) }
func (a *AtomicInt64) CompareAndSwap(o, n int64) bool { return a.v.CompareAndSwap(o, n) }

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
