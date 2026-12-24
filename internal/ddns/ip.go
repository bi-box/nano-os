package ddns

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Default external echo services, tried in order only when no suitable local
// interface address exists (typical for a NAT container with only ULA IPv6).
var defaultIPv4Echo = []string{"https://api.ipify.org", "https://ipv4.ident.me"}
var defaultIPv6Echo = []string{"https://api6.ipify.org", "https://v6.ident.me"}

// resolvePublicIP returns the public IP of the requested family (A -> IPv4,
// AAAA -> IPv6). It prefers a locally configured global address and falls
// back to an external echo service (custom ipURL or built-in defaults).
// DetectPublicIP exposes the same detection logic used by the scheduler for
// diagnostics (`nano ddns --ip`): typ is "A" (IPv4) or "AAAA" (IPv6).
func DetectPublicIP(ctx context.Context, typ, ipURL string) (string, error) {
	return resolvePublicIP(ctx, typ, ipURL)
}

func resolvePublicIP(ctx context.Context, typ, ipURL string) (string, error) {
	if ip, ok := localPublicIP(typ); ok {
		return ip, nil
	}
	var urls []string
	if ipURL != "" {
		urls = []string{ipURL}
	} else if typ == "AAAA" {
		urls = defaultIPv6Echo
	} else {
		urls = defaultIPv4Echo
	}
	client := &http.Client{Timeout: 6 * time.Second}
	var errs []string
	for _, u := range urls {
		ip, err := fetchEchoIP(ctx, client, u, typ)
		if err == nil {
			return ip, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", u, err))
		if ctx.Err() != nil {
			break
		}
	}
	if len(errs) == 0 {
		return "", errors.New("没有可用的公网 IP 探测地址")
	}
	return "", errors.New(strings.Join(errs, "; "))
}

func localPublicIP(typ string) (string, bool) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return "", false
	}
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil || !usablePublicIP(ip, typ) {
			continue
		}
		return ip.String(), true
	}
	return "", false
}

// usablePublicIP rejects loopback, private, link-local, multicast, unspecified
// and IPv6 ULA (fc00::/7) addresses so we never publish an unroutable record.
func usablePublicIP(ip net.IP, typ string) bool {
	if typ == "A" {
		v4 := ip.To4()
		if v4 == nil {
			return false
		}
		if !v4.IsGlobalUnicast() || v4.IsPrivate() || v4.IsLoopback() || v4.IsLinkLocalUnicast() || v4.IsMulticast() || v4.IsUnspecified() {
			return false
		}
		if v4[0] == 100 && v4[1]&0xc0 == 64 { // 100.64.0.0/10 CGNAT shared address space
			return false
		}
		return true
	}
	if typ != "AAAA" || ip.To4() != nil {
		return false
	}
	v16 := ip.To16()
	if v16 == nil || !v16.IsGlobalUnicast() || v16.IsPrivate() || v16.IsLoopback() || v16.IsLinkLocalUnicast() || v16.IsMulticast() || v16.IsUnspecified() {
		return false
	}
	if len(v16) >= 2 && v16[0]&0xfe == 0xfc { // fc00::/7 unique local
		return false
	}
	return true
}

func fetchEchoIP(ctx context.Context, client *http.Client, url, typ string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "nano-ddns/1.0")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 128))
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	ip := net.ParseIP(s)
	if ip == nil {
		return "", fmt.Errorf("响应不是合法 IP: %q", truncate(s, 40))
	}
	if !usablePublicIP(ip, typ) {
		return "", fmt.Errorf("返回地址 %s 不是公网 %s 地址", s, typ)
	}
	if typ == "AAAA" {
		return ip.To16().String(), nil
	}
	return ip.To4().String(), nil
}
