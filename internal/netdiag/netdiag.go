// Package netdiag provides low-memory network diagnostics that need neither
// CAP_NET_RAW nor external binaries: TCP TTL-limited hop tracing, a bounded
// port reachability matrix, and TCP/43 WHOIS expiry lookup.
package netdiag

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	MaxHops      = 24
	MaxProbes    = 4
	MaxHosts     = 8
	MaxPorts     = 16
	MaxHopMS     = 3000
	MaxMatrixMS  = 3000
	MaxWhoisMS   = 8000
	MaxWorkers   = 8
	maxTraceMS   = 20000
	maxTargetLen = 253
)

var ErrUnsupported = errors.New("TCP TTL tracing unavailable on this platform")

type TraceHop struct {
	TTL      int    `json:"ttl"`
	RTTMS    int64  `json:"rtt_ms"`
	MinRTTMS int64  `json:"min_rtt_ms"`
	LossPct  int    `json:"loss_pct"`
	Reached  bool   `json:"reached"`
	Open     bool   `json:"open"`
	Note     string `json:"note,omitempty"`
}

type TraceResult struct {
	Target    string     `json:"target"`
	IP        string     `json:"ip"`
	Port      int        `json:"port"`
	Reachable bool       `json:"reachable"`
	PortOpen  bool       `json:"port_open"`
	Hops      []TraceHop `json:"hops"`
	ElapsedMS int64      `json:"elapsed_ms"`
	Note      string     `json:"note"`
}

type PortCell struct {
	Port      int    `json:"port"`
	Open      bool   `json:"open"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

type HostRow struct {
	Host  string     `json:"host"`
	IP    string     `json:"ip,omitempty"`
	Cells []PortCell `json:"cells"`
	Open  int        `json:"open"`
}

type PortsResult struct {
	Hosts     []HostRow `json:"hosts"`
	Ports     []int     `json:"ports"`
	TotalOpen int       `json:"total_open"`
	ElapsedMS int64     `json:"elapsed_ms"`
}

func clampInt(v, lo, hi, def int) int {
	if v <= 0 {
		return def
	}
	if v > hi {
		return hi
	}
	if v < lo {
		return lo
	}
	return v
}

func ttlControl(ttl int) func(string, string, syscall.RawConn) error {
	return func(network, _ string, c syscall.RawConn) error {
		var sockErr error
		if err := c.Control(func(fd uintptr) {
			sockErr = setTTL(network, fd, ttl)
		}); err != nil {
			return err
		}
		return sockErr
	}
}

// Trace walks TTL 1..maxHops with TCP SYN probes against host:port.
// Without CAP_NET_RAW we cannot read ICMP TIME_EXCEEDED payloads, so intermediate
// hops report RTT/loss only; reaching the destination is inferred from a completed
// handshake or ECONNREFUSED (SYN reached the host but the port is closed).
func Trace(ctx context.Context, host string, port, maxHops, probes, hopTimeoutMS int) (TraceResult, error) {
	host = strings.TrimSpace(host)
	if host == "" || len(host) > maxTargetLen {
		return TraceResult{}, errors.New("无效的目标主机")
	}
	if strings.ContainsAny(host, " \t\r\n/") {
		return TraceResult{}, errors.New("目标主机包含非法字符")
	}
	if port < 1 || port > 65535 {
		return TraceResult{}, errors.New("端口须在 1..65535 之间")
	}
	maxHops = clampInt(maxHops, 1, MaxHops, 16)
	probes = clampInt(probes, 1, MaxProbes, 3)
	hopTimeoutMS = clampInt(hopTimeoutMS, 100, MaxHopMS, 600)

	ctx, cancel := context.WithTimeout(ctx, maxTraceMS*time.Millisecond)
	defer cancel()

	dctx, dcancel := context.WithTimeout(ctx, 4*time.Second)
	ips, err := net.DefaultResolver.LookupHost(dctx, host)
	dcancel()
	if err != nil {
		return TraceResult{}, fmt.Errorf("DNS 解析失败: %w", err)
	}
	if len(ips) == 0 {
		return TraceResult{}, errors.New("DNS 无解析结果")
	}
	sort.Slice(ips, func(i, j int) bool { return net.ParseIP(ips[i]).To4() != nil && net.ParseIP(ips[j]).To4() == nil })
	ip := ips[0]
	addr := net.JoinHostPort(ip, fmt.Sprintf("%d", port))

	res := TraceResult{
		Target: host,
		IP:     ip,
		Port:   port,
		Hops:   make([]TraceHop, 0, maxHops),
		Note:   "无 CAP_NET_RAW，不读取 ICMP 中间跳 IP；仅显示逐跳 TCP 往返延迟/丢包，到达由握手成功或 RST 判定",
	}
	start := time.Now()
	for ttl := 1; ttl <= maxHops; ttl++ {
		if ctx.Err() != nil {
			break
		}
		type probeOut struct {
			rttMS   int64
			reached bool
			open    bool
			failed  bool
		}
		out := make(chan probeOut, probes)
		for i := 0; i < probes; i++ {
			go func(ttl int) {
				d := net.Dialer{
					Timeout: time.Duration(hopTimeoutMS) * time.Millisecond,
					Control: ttlControl(ttl),
				}
				t0 := time.Now()
				conn, err := d.DialContext(ctx, "tcp", addr)
				rtt := time.Since(t0).Milliseconds()
				o := probeOut{rttMS: rtt}
				if err == nil {
					conn.Close()
					o.reached, o.open = true, true
				} else {
					var errno syscall.Errno
					if errors.As(err, &errno) && errno == syscall.ECONNREFUSED {
						o.reached = true
					} else {
						o.failed = true
					}
				}
				out <- o
			}(ttl)
		}
		hop := TraceHop{TTL: ttl, Note: "no response"}
		var sum int64
		var failed int
		for i := 0; i < probes; i++ {
			o := <-out
			sum += o.rttMS
			if hop.MinRTTMS == 0 || (o.rttMS > 0 && o.rttMS < hop.MinRTTMS) {
				hop.MinRTTMS = o.rttMS
			}
			if o.reached {
				hop.Reached = true
				hop.Open = hop.Open || o.open
				hop.Note = ""
			}
			if o.failed {
				failed++
			}
		}
		hop.LossPct = failed * 100 / probes
		if hop.Reached {
			hop.RTTMS = sum / int64(probes)
			if !hop.Open {
				hop.Note = "目标端口关闭 (RST)"
			}
			res.Hops = append(res.Hops, hop)
			res.Reachable = true
			res.PortOpen = hop.Open
			break
		}
		// Intermediate hops report only the best observed RTT; a zero value
		// means every probe timed out before the TTL expired.
		hop.RTTMS = hop.MinRTTMS
		res.Hops = append(res.Hops, hop)
	}
	res.ElapsedMS = time.Since(start).Milliseconds()
	return res, nil
}

// Ports probes a bounded host x port matrix with at most MaxWorkers concurrent
// dials. All goroutines are counted once up front, before any are started.
func Ports(ctx context.Context, hosts []string, ports []int, timeoutMS int) (PortsResult, error) {
	if len(hosts) == 0 || len(hosts) > MaxHosts {
		return PortsResult{}, fmt.Errorf("主机数量须为 1..%d", MaxHosts)
	}
	if len(ports) == 0 || len(ports) > MaxPorts {
		return PortsResult{}, fmt.Errorf("端口数量须为 1..%d", MaxPorts)
	}
	for _, p := range ports {
		if p < 1 || p > 65535 {
			return PortsResult{}, errors.New("端口须在 1..65535 之间")
		}
	}
	timeoutMS = clampInt(timeoutMS, 100, MaxMatrixMS, 1200)
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()

	cleanHosts := make([]string, len(hosts))
	for i, h := range hosts {
		h = strings.TrimSpace(h)
		if h == "" || len(h) > maxTargetLen || strings.ContainsAny(h, " \t\r\n/") {
			return PortsResult{}, fmt.Errorf("无效主机: %q", h)
		}
		cleanHosts[i] = h
	}
	cleanPorts := append([]int(nil), ports...)
	res := PortsResult{
		Hosts: make([]HostRow, len(cleanHosts)),
		Ports: cleanPorts,
	}
	start := time.Now()
	sem := make(chan struct{}, MaxWorkers)
	var wg sync.WaitGroup
	total := len(cleanHosts) * len(cleanPorts)
	wg.Add(total)
	for hi, h := range cleanHosts {
		res.Hosts[hi].Host = h
		res.Hosts[hi].Cells = make([]PortCell, len(cleanPorts))
		for pi, p := range cleanPorts {
			hi, pi, h, p := hi, pi, h, p
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				cell := PortCell{Port: p}
				d := net.Dialer{Timeout: time.Duration(timeoutMS) * time.Millisecond}
				t0 := time.Now()
				conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(h, fmt.Sprintf("%d", p)))
				cell.LatencyMS = time.Since(t0).Milliseconds()
				if err == nil {
					conn.Close()
					cell.Open = true
				} else {
					cell.Error = shortDialErr(err)
				}
				res.Hosts[hi].Cells[pi] = cell
			}()
		}
	}
	wg.Wait()
	for i := range res.Hosts {
		for _, c := range res.Hosts[i].Cells {
			if c.Open {
				res.Hosts[i].Open++
				res.TotalOpen++
			}
		}
		if res.Hosts[i].Open == len(cleanPorts) {
			ip := net.ParseIP(res.Hosts[i].Host)
			if ip != nil {
				res.Hosts[i].IP = ip.String()
			}
		}
	}
	res.ElapsedMS = time.Since(start).Milliseconds()
	return res, nil
}

func shortDialErr(err error) string {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ECONNREFUSED:
			return "refused"
		case syscall.ETIMEDOUT:
			return "timeout"
		case syscall.EHOSTUNREACH, syscall.ENETUNREACH:
			return "unreachable"
		}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	msg := err.Error()
	if len(msg) > 64 {
		msg = msg[:64]
	}
	return msg
}
