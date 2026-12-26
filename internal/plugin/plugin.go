// Package plugin provides NanoEngine's external CLI+JSON-manifest plugin ecosystem.
// Instead of bundling a 20+ MiB WASM runtime, any executable or shell script in
// <data>/plugins/<id>/ with a plugin.json manifest becomes a first-class Web UI
// tool running inside NanoEngine's RLIMIT + RSS watchdog + memguard sandbox.
package plugin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"nano/internal/runner"
)

type Field struct {
	Key         string `json:"key"`
	Label       string `json:"label"`
	Type        string `json:"type,omitempty"` // text, number, textarea
	Default     string `json:"default,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
}

type Manifest struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Desc       string  `json:"desc"`
	Command    string  `json:"command"`
	TimeoutSec int     `json:"timeout_sec,omitempty"`
	MemLimitMB int     `json:"mem_limit_mb,omitempty"`
	Fields     []Field `json:"fields,omitempty"`
}

type RunOutput struct {
	Status     string `json:"status"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	PeakRSSKB  uint64 `json:"peak_rss_kb"`
	Output     string `json:"output"`
}

var (
	idRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	keyRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{0,31}$`)
)

func ValidID(id string) bool { return idRe.MatchString(id) }

func Dir(dataDir string) string { return filepath.Join(dataDir, "plugins") }

func List(dataDir string) []Manifest {
	entries, err := os.ReadDir(Dir(dataDir))
	if err != nil {
		return []Manifest{}
	}
	out := []Manifest{}
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(Dir(dataDir), e.Name(), "plugin.json"))
		if err != nil {
			continue
		}
		var m Manifest
		if json.Unmarshal(b, &m) != nil || m.Command == "" {
			continue
		}
		m.ID = e.Name()
		if m.Name == "" {
			m.Name = m.ID
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func Save(dataDir string, m Manifest) (*Manifest, error) {
	m.ID = strings.TrimSpace(m.ID)
	if !ValidID(m.ID) {
		return nil, errors.New("插件 ID 仅允许小写字母、数字、-、_（最长 32 字符）")
	}
	m.Name = strings.TrimSpace(m.Name)
	if m.Name == "" {
		m.Name = m.ID
	}
	m.Command = strings.TrimSpace(m.Command)
	if m.Command == "" {
		return nil, errors.New("插件执行命令不能为空")
	}
	if m.TimeoutSec <= 0 {
		m.TimeoutSec = 30
	}
	if m.TimeoutSec > 300 {
		m.TimeoutSec = 300
	}
	if m.MemLimitMB <= 0 {
		m.MemLimitMB = 24
	}
	if m.MemLimitMB > 48 {
		m.MemLimitMB = 48
	}
	for _, f := range m.Fields {
		if !keyRe.MatchString(f.Key) {
			return nil, fmt.Errorf("参数名 %q 不合法（仅允许字母开头+字母数字下划线）", f.Key)
		}
	}
	pdir := filepath.Join(Dir(dataDir), m.ID)
	if err := os.MkdirAll(pdir, 0o700); err != nil {
		return nil, err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	p := filepath.Join(pdir, "plugin.json")
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return nil, err
	}
	if err := os.Rename(tmp, p); err != nil {
		return nil, err
	}
	return &m, nil
}

func Delete(dataDir, id string) error {
	if !ValidID(id) {
		return errors.New("非法插件 ID")
	}
	return os.RemoveAll(filepath.Join(Dir(dataDir), id))
}

// Run executes a plugin inside NanoEngine's full resource sandbox and captures bounded output.
func Run(ctx context.Context, dataDir, id string, args map[string]string) (*RunOutput, error) {
	if !ValidID(id) {
		return nil, errors.New("非法插件 ID")
	}
	pdir := filepath.Join(Dir(dataDir), id)
	b, err := os.ReadFile(filepath.Join(pdir, "plugin.json"))
	if err != nil {
		return nil, errors.New("插件不存在")
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil || m.Command == "" {
		return nil, errors.New("插件清单无效")
	}
	if m.TimeoutSec <= 0 {
		m.TimeoutSec = 30
	}
	if m.MemLimitMB <= 0 {
		m.MemLimitMB = 24
	}

	tmpDir := filepath.Join(dataDir, "tmp")
	_ = os.MkdirAll(tmpDir, 0o700)
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + tmpDir,
		"TMP=" + tmpDir,
		"TEMP=" + tmpDir,
		"NANO_DATA_DIR=" + dataDir,
		"NANO_PLUGIN_ID=" + id,
	}
	for _, f := range m.Fields {
		if !keyRe.MatchString(f.Key) {
			continue
		}
		val := args[f.Key]
		if val == "" {
			val = f.Default
		}
		env = append(env, "NANO_ARG_"+strings.ToUpper(f.Key)+"="+val)
	}

	var outBuf cappedWriter
	outBuf.max = 256 << 10
	start := time.Now()
	h, err := runner.Start(runner.Options{
		Command:     m.Command,
		Workdir:     pdir,
		Env:         env,
		LogWriter:   &outBuf,
		Timeout:     time.Duration(m.TimeoutSec) * time.Second,
		MemLimitMB:  m.MemLimitMB,
		DiskLimitMB: 64,
		MaxLogBytes: 256 << 10,
	})
	if err != nil {
		return nil, err
	}
	stopDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			h.Stop()
		case <-stopDone:
		}
	}()
	res := h.Wait()
	close(stopDone)
	return &RunOutput{
		Status:     res.Status,
		ExitCode:   res.ExitCode,
		DurationMS: time.Since(start).Milliseconds(),
		PeakRSSKB:  res.PeakRSSKB,
		Output:     outBuf.String(),
	}, nil
}

type cappedWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rem := w.max - w.buf.Len()
	if rem > 0 {
		if len(p) > rem {
			w.buf.Write(p[:rem])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

func (w *cappedWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// InstallExamples seeds a couple of practical zero-dependency starter plugins if missing.
func InstallExamples(dataDir string) int {
	examples := []Manifest{
		{
			ID:         "sys-inspect",
			Name:       "系统深度体检",
			Desc:       "一键输出内核、内存分布、磁盘与活跃端口快照",
			Command:    "uname -a; echo '--- MEM ---'; head -n 12 /proc/meminfo 2>/dev/null || true; echo '--- DISK ---'; df -h 2>/dev/null || true",
			TimeoutSec: 15, MemLimitMB: 16,
		},
		{
			ID:         "http-headers",
			Name:       "HTTP 响应头透视",
			Desc:       "查看任意网址的 HTTP 状态、重定向链与响应头",
			Command:    `curl -sSI --max-time 10 "$NANO_ARG_URL"`,
			TimeoutSec: 15, MemLimitMB: 16,
			Fields: []Field{{Key: "URL", Label: "目标网址", Placeholder: "https://example.com", Default: "https://example.com"}},
		},
	}
	added := 0
	for _, ex := range examples {
		if _, err := os.Stat(filepath.Join(Dir(dataDir), ex.ID, "plugin.json")); err == nil {
			continue
		}
		if _, err := Save(dataDir, ex); err == nil {
			added++
		}
	}
	return added
}
