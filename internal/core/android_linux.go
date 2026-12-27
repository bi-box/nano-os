//go:build linux

package core

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

var (
	androidDNSOnce sync.Once
	androidDNSMu   sync.Mutex
	androidDNSList []string
	androidDNSExp  time.Time
)

// IsAndroid reports whether the process is running in an Android environment
// (standalone Android APK, Termux, Magisk, or ADB shell).
func IsAndroid() bool {
	if os.Getenv("NANO_ANDROID") != "" || os.Getenv("TERMUX_VERSION") != "" || os.Getenv("ANDROID_ROOT") != "" {
		return true
	}
	if fileExists("/system/build.prop") || fileExists("/system/bin/app_process") || fileExists("/system/bin/app_process64") {
		return true
	}
	return false
}

// InitAndroidDNS installs a pure-Go DNS resolver fallback when /etc/resolv.conf is absent
// (Android and Termux lack /etc/resolv.conf, causing CGO_ENABLED=0 Go binaries to fail DNS
// lookups against [::1]:53). No-op on standard Linux hosts where /etc/resolv.conf exists.
func InitAndroidDNS() {
	androidDNSOnce.Do(func() {
		if os.Getenv("NANO_FORCE_ANDROID_DNS") == "" {
			if st, err := os.Stat("/etc/resolv.conf"); err == nil && !st.IsDir() && st.Size() > 0 {
				return
			}
		}
		net.DefaultResolver = &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				servers := discoverAndroidDNS()
				d := &net.Dialer{Timeout: 3 * time.Second}
				var lastErr error
				for _, srv := range servers {
					conn, err := d.DialContext(ctx, network, srv)
					if err == nil {
						return conn, nil
					}
					lastErr = err
				}
				return nil, lastErr
			},
		}
	})
}

func discoverAndroidDNS() []string {
	androidDNSMu.Lock()
	if len(androidDNSList) > 0 && time.Now().Before(androidDNSExp) {
		out := append([]string(nil), androidDNSList...)
		androidDNSMu.Unlock()
		return out
	}
	androidDNSMu.Unlock()

	var list []string
	seen := map[string]bool{}
	add := func(host string) {
		host = strings.TrimSpace(host)
		if host == "" || strings.HasPrefix(host, "127.") || host == "::1" {
			return
		}
		if net.ParseIP(host) == nil {
			return
		}
		addr := net.JoinHostPort(host, "53")
		if !seen[addr] {
			seen[addr] = true
			list = append(list, addr)
		}
	}

	// 1. Termux resolv.conf ($PREFIX/etc/resolv.conf).
	var resolvPaths []string
	if pref := strings.TrimSpace(os.Getenv("PREFIX")); pref != "" {
		resolvPaths = append(resolvPaths, pref+"/etc/resolv.conf")
	}
	resolvPaths = append(resolvPaths, "/data/data/com.termux/files/usr/etc/resolv.conf")
	for _, p := range resolvPaths {
		if b, err := os.ReadFile(p); err == nil {
			for _, ip := range parseResolvConfNameservers(b) {
				add(ip)
			}
		}
	}

	// 2. Android system DNS properties via getprop (handles Wi-Fi / 5G switches).
	for _, prop := range []string{"net.dns1", "net.dns2", "net.dns3", "net.dns4"} {
		if v := readAndroidProp(prop); v != "" {
			add(v)
		}
	}

	// 3. Reliable public DNS fallbacks (Alibaba DNS, DNSPod, Cloudflare, Google).
	for _, pub := range []string{"223.5.5.5", "119.29.29.29", "1.1.1.1", "8.8.8.8"} {
		add(pub)
	}

	androidDNSMu.Lock()
	androidDNSList = list
	androidDNSExp = time.Now().Add(60 * time.Second)
	androidDNSMu.Unlock()
	return list
}

func readAndroidProp(name string) string {
	bin := "/system/bin/getprop"
	if !fileExists(bin) {
		p, err := exec.LookPath("getprop")
		if err != nil {
			return ""
		}
		bin = p
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, name).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func parseResolvConfNameservers(b []byte) []string {
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			out = append(out, fields[1])
		}
	}
	return out
}
