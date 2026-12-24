package tunnel

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Manager supervises an opt-in SSH reverse tunnel child process so a user on an IPv4-only
// home network can open the panel over a public HTTPS URL.
//
// Supported modes:
//   - "srv.us": free no-signup tunnel via system ssh with any key -> https://<id>.srv.us
//   - "localhost.run": free no-signup tunnel via system ssh -> https://<id>.lhr.life
//   - "custom": user's own public VPS over SSH (e.g. target "root@1.2.3.4", remote "80:127.0.0.1:80")
//
// Zero extra resident binary when disabled; when active uses system /usr/bin/ssh (~2-3 MiB RSS).
type Config struct {
	Enabled   bool   `json:"enabled"`
	Mode      string `json:"mode"`       // localhost.run | custom
	Target    string `json:"target"`     // ssh destination: "nokey@localhost.run" or "root@vps"
	Remote    string `json:"remote"`     // -R spec, e.g. "80:127.0.0.1:80" or "8080:127.0.0.1:80"
	LocalPort int    `json:"local_port"` // local panel port (default 80)
	SSHPath   string `json:"-"`          // override ssh binary for tests; default auto-detect
}

type Status struct {
	Enabled   bool     `json:"enabled"`
	Running   bool     `json:"running"`
	Mode      string   `json:"mode"`
	Target    string   `json:"target"`
	Remote    string   `json:"remote"`
	PublicURL string   `json:"public_url,omitempty"`
	PID       int      `json:"pid,omitempty"`
	StartedAt int64    `json:"started_at,omitempty"`
	Restarts  int      `json:"restarts"`
	LastError string   `json:"last_error,omitempty"`
	Lines     []string `json:"lines,omitempty"`
	SSHFound  string   `json:"ssh_path,omitempty"`
}

type persistedState struct {
	Config Config `json:"config"`
}

type Manager struct {
	mu        sync.Mutex
	cfg       Config
	statePath string
	sshBin    string
	cmd       *exec.Cmd
	st        Status
	lines     []string
	stopCh    chan struct{}
	stopOnce  sync.Once
	gen       uint64
}

var (
	publicURLRe  = regexp.MustCompile(`https://[a-zA-Z0-9][a-zA-Z0-9.-]*\.(?:lhr\.life|localhost\.run|srv\.us)[^\s]*`)
	bareLhrRe    = regexp.MustCompile(`\b[a-zA-Z0-9][a-zA-Z0-9-]*(?:\.[a-zA-Z0-9-]+)*\.lhr\.life\b`)
	ansiRe       = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	safeTokenRe  = regexp.MustCompile(`^[A-Za-z0-9._@:\[\]-]+$`)
	safeTargetRe = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._@-]*$`)
)

func NewManager(dataDir string) *Manager {
	m := &Manager{
		statePath: filepath.Join(dataDir, "tunnel.json"),
		lines:     []string{},
	}
	if b, err := os.ReadFile(m.statePath); err == nil {
		var ps persistedState
		if json.Unmarshal(b, &ps) == nil {
			m.cfg = ps.Config
		}
	}
	m.st.Mode = m.cfg.Mode
	m.st.Target = m.cfg.Target
	m.st.Remote = m.cfg.Remote
	return m
}

func (m *Manager) sshBinary() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.resolveSSH()
}

func (m *Manager) resolveSSH() string {
	if m.sshBin != "" {
		return m.sshBin
	}
	if m.cfg.SSHPath != "" {
		return m.cfg.SSHPath
	}
	for _, p := range []string{"/usr/bin/ssh", "/usr/local/bin/ssh", "ssh"} {
		if p == "ssh" {
			if path, err := exec.LookPath("ssh"); err == nil {
				return path
			}
		} else if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return ""
}

// ValidateConfig rejects shell/ssh option injection and malformed specs.
func ValidateConfig(c Config) error {
	switch c.Mode {
	case "localhost.run", "srv.us", "":
		// ok
	case "custom":
		t := strings.TrimSpace(c.Target)
		if t == "" || !safeTargetRe.MatchString(t) || strings.Contains(t, "..") || strings.HasPrefix(t, "-") {
			return errors.New("custom SSH target 格式不安全或非法（应为 user@主机IP或域名，不能包含空格或参数前缀）")
		}
		// Host part must not begin with '-' after '@' either.
		if at := strings.LastIndexByte(t, '@'); at >= 0 && (at+1 >= len(t) || t[at+1] == '-' || t[at+1] == '@') {
			return errors.New("custom SSH host 不合法")
		}
	default:
		return errors.New("tunnel mode 必须是 srv.us、localhost.run 或 custom")
	}
	if c.LocalPort <= 0 {
		c.LocalPort = 80
	}
	if c.LocalPort < 1 || c.LocalPort > 65535 {
		return errors.New("local_port 超出范围")
	}
	rem := strings.TrimSpace(c.Remote)
	if rem == "" {
		return nil
	}
	// Only allow numeric port mappings: <remotePort>:127.0.0.1:<localPort> or <remotePort>:<localPort> (localhost.run style)
	if !regexp.MustCompile(`^\d{1,5}:(?:127\.0\.0\.1:)?\d{1,5}$`).MatchString(rem) {
		return errors.New("remote 端口映射格式非法（示例：8080:127.0.0.1:80 或 80:80）")
	}
	return nil
}

// ensureSSHKey creates an ed25519 keypair at path when missing (srv.us accepts any key).
func ensureSSHKey(sshBin, path string) error {
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	keygen := filepath.Join(filepath.Dir(sshBin), "ssh-keygen")
	if _, err := os.Stat(keygen); err != nil {
		keygen = "ssh-keygen"
	}
	cmd := exec.Command(keygen, "-t", "ed25519", "-N", "", "-f", path, "-q")
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("生成隧道密钥失败（需要 openssh-client 的 ssh-keygen）: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (m *Manager) Start(c Config) error {
	if c.Mode == "" {
		c.Mode = "srv.us"
	}
	if c.LocalPort <= 0 {
		c.LocalPort = 80
	}
	if err := ValidateConfig(c); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
	m.cfg = c
	m.cfg.Enabled = true
	m.persistLocked()
	m.stopCh = make(chan struct{})
	m.stopOnce = sync.Once{}
	m.gen++
	gen := m.gen
	m.st = Status{Enabled: true, Mode: c.Mode, Target: c.Target, Remote: c.Remote}
	m.lines = []string{}
	m.sshBin = ""
	go m.supervise(gen)
	return nil
}

func (m *Manager) RestoreOnBoot() {
	m.mu.Lock()
	enabled := m.cfg.Enabled
	cfg := m.cfg
	m.mu.Unlock()
	if enabled {
		// Restart enabled tunnel from persisted config; failures surface in Status.LastError.
		_ = m.Start(cfg)
	}
}

func (m *Manager) Stop() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
	m.cfg.Enabled = false
	m.persistLocked()
	m.st.Enabled = false
	m.st.Running = false
	m.st.PublicURL = ""
}

// ShutdownChild stops the running ssh child on daemon shutdown WITHOUT clearing the persisted
// Enabled flag, so the tunnel is automatically restored on next daemon start.
func (m *Manager) ShutdownChild() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	m.stopLocked()
	m.cmd = nil
	m.st.Running = false
	m.st.PID = 0
}

func (m *Manager) stopLocked() {
	if m.stopCh != nil {
		m.stopOnce.Do(func() { close(m.stopCh) })
	}
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
	}
}

func (m *Manager) persistLocked() {
	ps := persistedState{Config: m.cfg}
	b, _ := json.Marshal(ps)
	tmp := m.statePath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, m.statePath)
}

func (m *Manager) addLine(s string) {
	s = ansiRe.ReplaceAllString(s, "")
	s = strings.TrimRight(s, "\r\n")
	if s == "" {
		return
	}
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	m.lines = append(m.lines, s)
	if len(m.lines) > 25 {
		m.lines = m.lines[len(m.lines)-25:]
	}
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.st
	s.Lines = append([]string(nil), m.lines...)
	s.SSHFound = m.resolveSSH()
	return s
}

func (m *Manager) buildCommand(sshBin string) (*exec.Cmd, error) {
	c := m.cfg
	localPort := c.LocalPort
	if localPort <= 0 {
		localPort = 80
	}
	remoteSpec := strings.TrimSpace(c.Remote)
	target := strings.TrimSpace(c.Target)
	sessionMode := false
	switch {
	case c.Mode == "srv.us":
		target = "srv.us"
		sessionMode = true
		if remoteSpec == "" {
			remoteSpec = "80:127.0.0.1:" + fmt.Sprint(localPort)
		}
	case c.Mode == "localhost.run" || target == "":
		target = "nokey@localhost.run"
		sessionMode = true
		if remoteSpec == "" {
			remoteSpec = "80:127.0.0.1:" + fmt.Sprint(localPort)
		}
	default:
		if remoteSpec == "" {
			remoteSpec = "8080:127.0.0.1:" + fmt.Sprint(localPort)
		}
	}

	knownHosts := filepath.Join(filepath.Dir(m.statePath), "tunnel_known_hosts")
	// srv.us / localhost.run announce the assigned public hostname over the SSH session channel
	// (remote shell stdout), so we must NOT pass -N there; for custom VPS tunnels a pure
	// port-forward without a remote session (-N) is enough.
	args := []string{"-T"}
	if !sessionMode {
		args = append(args, "-N")
	}
	if c.Mode == "srv.us" {
		keyPath := filepath.Join(filepath.Dir(m.statePath), "tunnel_key")
		if err := ensureSSHKey(sshBin, keyPath); err != nil {
			return nil, err
		}
		args = append(args, "-i", keyPath, "-o", "IdentitiesOnly=yes")
	}
	args = append(args,
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile="+knownHosts,
		"-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=25",
		"-o", "ServerAliveCountMax=3",
		"-o", "ConnectTimeout=15",
		"-o", "BatchMode=yes",
	)
	if c.Mode == "localhost.run" {
		// localhost.run reads remote spec; its free tunnel binds remote port 80 to our local port.
		args = append(args, "-R", fmt.Sprintf("80:127.0.0.1:%d", localPort))
	} else {
		args = append(args, "-R", remoteSpec)
	}
	args = append(args, target)

	cmd := exec.Command(sshBin, args...)
	setTunnelProcAttr(cmd)
	cmd.Env = append(os.Environ(), "HOME=/root", "TMPDIR="+filepath.Dir(m.statePath)+"/tmp")
	return cmd, nil
}

const (
	tunnelInitialBackoff = 3 * time.Second
	tunnelMaxBackoff     = 30 * time.Second
	// A tunnel that stayed up this long is considered healthy; its reconnect backoff
	// resets so a later single drop recovers in 3s instead of the accumulated max.
	tunnelStableUptime = 60 * time.Second
)

// growBackoff doubles the reconnect delay, capped at tunnelMaxBackoff.
func growBackoff(cur time.Duration) time.Duration {
	if cur < tunnelInitialBackoff {
		cur = tunnelInitialBackoff
	}
	cur *= 2
	if cur > tunnelMaxBackoff {
		return tunnelMaxBackoff
	}
	return cur
}

// backoffAfterExit returns the delay to wait before the next reconnect attempt and
// the backoff to use for the attempt after that. A tunnel that ran stably resets to
// the initial delay; rapid crash loops keep backing off exponentially.
func backoffAfterExit(cur, uptime time.Duration) (wait, next time.Duration) {
	if cur < tunnelInitialBackoff {
		cur = tunnelInitialBackoff
	}
	if uptime >= tunnelStableUptime {
		return tunnelInitialBackoff, growBackoff(tunnelInitialBackoff)
	}
	return cur, growBackoff(cur)
}

func (m *Manager) supervise(gen uint64) {
	backoff := tunnelInitialBackoff
	for {
		m.mu.Lock()
		if gen != m.gen {
			m.mu.Unlock()
			return
		}
		sshBin := m.resolveSSH()
		m.mu.Unlock()

		if sshBin == "" {
			m.mu.Lock()
			m.st.Running = false
			m.st.LastError = "本机未找到 ssh 客户端（可在终端执行 apk add openssh-client 安装）"
			m.addLine(m.st.LastError)
			m.mu.Unlock()
			select {
			case <-time.After(15 * time.Second):
				continue
			case <-m.stopSignal(gen):
				return
			}
		}

		cmd, err := m.buildCommand(sshBin)
		if err != nil {
			m.mu.Lock()
			m.st.LastError = err.Error()
			m.mu.Unlock()
			return
		}
		// Keep stdin open for session-based tunnels: if the remote shell sees EOF it may exit
		// and tear the tunnel down immediately. A pipe with an open write end in the parent
		// prevents that; it is closed once the ssh process exits.
		var stdinW *os.File
		var stdinR *os.File
		if !strings.Contains(strings.Join(cmd.Args, " "), " -N ") {
			if pr, pw, perr := os.Pipe(); perr == nil {
				cmd.Stdin = pr
				stdinR = pr
				stdinW = pw
			}
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			return
		}
		if err := cmd.Start(); err != nil {
			if stdinR != nil {
				_ = stdinR.Close()
			}
			if stdinW != nil {
				_ = stdinW.Close()
			}
			m.mu.Lock()
			m.st.LastError = "启动 ssh 失败: " + err.Error()
			m.st.Running = false
			m.addLine(m.st.LastError)
			m.mu.Unlock()
			select {
			case <-time.After(backoff):
			case <-m.stopSignal(gen):
				return
			}
			backoff = growBackoff(backoff)
			continue
		}

		if stdinR != nil {
			// Child owns its dup of the read end; close ours so only the write end keeps it open.
			_ = stdinR.Close()
		}
		m.mu.Lock()
		if gen != m.gen {
			m.mu.Unlock()
			_ = cmd.Process.Kill()
			if stdinW != nil {
				_ = stdinW.Close()
			}
			return
		}
		m.cmd = cmd
		m.st.Running = true
		m.st.PID = cmd.Process.Pid
		m.st.StartedAt = time.Now().Unix()
		m.st.LastError = ""
		m.addLine(fmt.Sprintf("[nano] tunnel started pid=%d target=%s", cmd.Process.Pid, m.st.Target))
		m.mu.Unlock()

		// Stream stdout & stderr lines into bounded ring buffer and parse public URL.
		var wg sync.WaitGroup
		wg.Add(2)
		scan := func(r io.Reader) {
			defer wg.Done()
			sc := bufio.NewScanner(r)
			sc.Buffer(make([]byte, 2048), 32*1024)
			for sc.Scan() {
				line := sc.Text()
				m.mu.Lock()
				if gen == m.gen {
					m.addLine(line)
					if u := extractPublicURL(line); u != "" {
						m.st.PublicURL = u
					}
				}
				m.mu.Unlock()
			}
		}
		go scan(stdout)
		go scan(stderr)

		done := make(chan error, 1)
		go func() {
			err := cmd.Wait()
			if stdinW != nil {
				_ = stdinW.Close()
			}
			wg.Wait()
			done <- err
		}()

		// Wait for process exit or explicit stop (kill on stop).
		startedAt := time.Now()
		select {
		case werr := <-done:
			wait, next := backoffAfterExit(backoff, time.Since(startedAt))
			m.mu.Lock()
			if gen == m.gen {
				m.st.Running = false
				m.st.PID = 0
				m.st.Restarts++
				msg := "ssh tunnel exited"
				if werr != nil {
					msg = werr.Error()
				}
				m.st.LastError = msg
				m.addLine("[nano] tunnel exited, retrying: " + msg)
			}
			m.mu.Unlock()
			select {
			case <-time.After(wait):
			case <-m.stopSignal(gen):
				return
			}
			backoff = next
		case <-m.stopSignal(gen):
			_ = cmd.Process.Kill()
			<-done
			m.mu.Lock()
			if gen == m.gen {
				m.st.Running = false
				m.st.PID = 0
			}
			m.mu.Unlock()
			return
		}
	}
}

func (m *Manager) stopSignal(gen uint64) <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	if gen != m.gen {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return m.stopCh
}

// extractPublicURL finds the public tunnel URL in a line of ssh output.
// localhost.run prints banner/doc links (admin.localhost.run, localhost.run/docs) that must be
// ignored, and may print the assigned hostname bare (without scheme), e.g.
// "The free tier is busy, so 6f289c90aab975.app.lhr.life is being slowed".
func extractPublicURL(line string) string {
	for _, m := range publicURLRe.FindAllString(line, -1) {
		u := strings.TrimRight(m, ".,;)'\"")
		low := strings.ToLower(u)
		if strings.HasPrefix(low, "https://admin.localhost.run") ||
			strings.HasPrefix(low, "https://localhost.run") ||
			strings.HasPrefix(low, "https://www.localhost.run") ||
			strings.HasPrefix(low, "https://docs.") {
			continue
		}
		return u
	}
	if m := bareLhrRe.FindString(line); m != "" {
		return "https://" + strings.ToLower(m)
	}
	return ""
}
