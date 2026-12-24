package netdiag

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type WhoisResult struct {
	Domain    string `json:"domain"`
	Server    string `json:"server"`
	Expiry    string `json:"expiry,omitempty"`
	DaysLeft  int    `json:"days_left,omitempty"`
	Registrar string `json:"registrar,omitempty"`
	Raw       string `json:"raw,omitempty"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Note      string `json:"note,omitempty"`
}

var commonWhois = map[string]string{
	"com":  "whois.verisign-grs.com",
	"net":  "whois.verisign-grs.com",
	"org":  "whois.pir.org",
	"cn":   "whois.cnnic.cn",
	"io":   "whois.nic.io",
	"dev":  "whois.nic.google",
	"app":  "whois.nic.google",
	"xyz":  "whois.nic.xyz",
	"cc":   "whois.nic.cc",
	"me":   "whois.nic.me",
	"co":   "whois.nic.co",
	"uk":   "whois.nic.uk",
	"de":   "whois.denic.de",
	"info": "whois.afilias.net",
	"ru":   "whois.tcinet.ru",
	"jp":   "whois.jprs.jp",
}

var (
	domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	whoisRe  = regexp.MustCompile(`(?i)^\s*whois:\s*([a-z0-9.\-]+)\s*$`)
	expiryRe = regexp.MustCompile(`(?i)(registry expiry date|registrar registration expiration date|expiration time|expire date|expiry date|expires on|expiration date|paid-till| expire\b| expiry\b)`)
	regRe    = regexp.MustCompile(`(?i)^\s*registrar:\s*(.+?)\s*$`)
)

var dateFormats = []string{
	time.RFC3339,
	"2006-01-02T15:04:05Z",
	"2006-01-02 15:04:05",
	"2006-01-02",
	"2006/01/02",
	"02-Jan-2006",
	"02-JAN-2006",
	"02 January 2006",
	"2006.01.02",
}

func normalizeDomain(in string) (string, error) {
	s := strings.TrimSpace(in)
	if strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") {
		if i := strings.Index(s, "://"); i >= 0 {
			s = s[i+3:]
		}
		if i := strings.IndexAny(s, "/?#"); i >= 0 {
			s = s[:i]
		}
	}
	if strings.ContainsAny(s, "/?#:\r\n\t ") {
		return "", errors.New("无效域名（仅支持 ASCII 域名，如 example.com）")
	}
	s = strings.ToLower(strings.TrimSuffix(s, "."))
	if len(s) < 4 || len(s) > 253 || !domainRe.MatchString(s) {
		return "", errors.New("无效域名（仅支持 ASCII 域名，如 example.com）")
	}
	return s, nil
}

func whoisQuery(ctx context.Context, server, query string) (string, error) {
	server = strings.TrimSpace(server)
	if server == "" || len(server) > 253 || strings.ContainsAny(server, " \t\r\n/@") {
		return "", errors.New("无效 WHOIS 服务器")
	}
	addr := server
	if host, portStr, err := net.SplitHostPort(addr); err == nil {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 || host == "" || (net.ParseIP(host) == nil && strings.ContainsAny(host, ":")) {
			return "", errors.New("无效 WHOIS 服务器端口")
		}
	} else {
		addr = net.JoinHostPort(server, "43")
	}
	d := net.Dialer{Timeout: 4 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return "", fmt.Errorf("连接 %s 失败: %w", server, err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, query+"\r\n"); err != nil {
		return "", err
	}
	// 64 KiB cap keeps a chatty WHOIS server from inflating daemon RSS.
	buf, err := io.ReadAll(io.LimitReader(conn, 64<<10))
	if err != nil {
		return "", err
	}
	return string(buf), nil
}

// Whois resolves the authoritative WHOIS server (IANA fallback), queries TCP/43,
// and extracts the registry expiry date and remaining days.
func Whois(ctx context.Context, domain, server string) (WhoisResult, error) {
	domain, err := normalizeDomain(domain)
	if err != nil {
		return WhoisResult{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, MaxWhoisMS*time.Millisecond)
	defer cancel()
	start := time.Now()
	res := WhoisResult{Domain: domain, Server: strings.TrimSpace(server)}

	if res.Server == "" {
		parts := strings.Split(domain, ".")
		tld := parts[len(parts)-1]
		if known, ok := commonWhois[tld]; ok {
			res.Server = known
		}
	}
	if res.Server == "" {
		iana, err := whoisQuery(ctx, "whois.iana.org", domain)
		if err != nil {
			return res, fmt.Errorf("IANA WHOIS 查询失败: %w", err)
		}
		sc := bufio.NewScanner(strings.NewReader(iana))
		for sc.Scan() {
			if m := whoisRe.FindStringSubmatch(sc.Text()); len(m) == 2 {
				res.Server = m[1]
				break
			}
		}
		if res.Server == "" {
			return res, errors.New("IANA 未返回权威 WHOIS 服务器")
		}
	}
	body, err := whoisQuery(ctx, res.Server, domain)
	if err != nil {
		return res, err
	}
	// Many registries (e.g. .com) point to a separate registrar WHOIS server.
	if m := regexp.MustCompile(`(?im)^\s*Registrar WHOIS Server:\s*([a-z0-9.\-]+)\s*$`).FindStringSubmatch(body); len(m) == 2 && !strings.EqualFold(m[1], res.Server) {
		if more, err2 := whoisQuery(ctx, m[1], domain); err2 == nil && len(more) > 0 {
			res.Server = m[1]
			body = body + "\n" + more
		}
	}
	if len(body) > 4096 {
		res.Raw = body[:4096]
	} else {
		res.Raw = body
	}
	sc := bufio.NewScanner(strings.NewReader(body))
	foundExpiry := false
	for sc.Scan() {
		line := sc.Text()
		if !foundExpiry && expiryRe.MatchString(line) {
			if d, ok := extractDate(line); ok {
				res.Expiry = d.Format("2006-01-02")
				res.DaysLeft = int(time.Until(d).Hours() / 24)
				foundExpiry = true
			}
		}
		if res.Registrar == "" {
			if m := regRe.FindStringSubmatch(line); len(m) == 2 {
				res.Registrar = m[1]
			}
		}
	}
	if !foundExpiry {
		res.Note = "未在 WHOIS 文本中找到可识别的到期日期（部分 TLD 已迁至 RDAP）"
	}
	res.ElapsedMS = time.Since(start).Milliseconds()
	return res, nil
}

func extractDate(line string) (time.Time, bool) {
	// Strip trailing parenthetical annotations and timezone names that are not
	// part of the standard layouts, while preserving ISO-8601 offsets.
	tail := line
	if idx := strings.IndexByte(line, ':'); idx >= 0 {
		rest := strings.TrimSpace(line[idx+1:])
		if len(rest) > 0 && len(rest) <= 96 {
			tail = rest
		}
	}
	tail = strings.TrimSpace(tail)
	if i := strings.Index(tail, " ("); i >= 0 {
		tail = strings.TrimSpace(tail[:i])
	}
	for _, layout := range dateFormats {
		if t, err := time.Parse(layout, tail); err == nil {
			return t, true
		}
	}
	// Some WHOIS servers emit "2027-01-02T03:04:05Z (GMT+...)": trim after Z.
	if i := strings.Index(tail, "Z"); i > 0 {
		if t, err := time.Parse(time.RFC3339, tail[:i+1]); err == nil {
			return t, true
		}
	}
	// Numeric epoch seconds (rare) or numeric-only YYYYMMDD.
	if len(tail) == 8 {
		if _, err := strconv.Atoi(tail); err == nil {
			if t, err := time.Parse("20060102", tail); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}
