package tools

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type SpeedResult struct {
	DownMbps  float64 `json:"down_mbps"`
	UpMbps    float64 `json:"up_mbps"`
	DownMBps  float64 `json:"down_MBps"`
	UpMBps    float64 `json:"up_MBps"`
	SampleSec float64 `json:"sample_sec"`
	BytesDown uint64  `json:"bytes_down"`
	BytesUp   uint64  `json:"bytes_up"`
}

type repeatReader struct {
	buf []byte
	pos int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	for n := 0; n < len(p); {
		m := copy(p[n:], r.buf[r.pos:])
		n += m
		r.pos = (r.pos + m) % len(r.buf)
	}
	return len(p), nil
}

// SpeedTest measures real download and upload throughput against Cloudflare speed endpoints
// with bounded buffers (constant < 1 MiB memory footprint).
func SpeedTest(ctx context.Context, durSec int) (SpeedResult, error) {
	if durSec <= 0 {
		durSec = 4
	}
	if durSec > 15 {
		durSec = 15
	}
	res := SpeedResult{}
	transport := &http.Transport{
		MaxIdleConns:          4,
		IdleConnTimeout:       15 * time.Second,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		DisableCompression:    true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport}

	// 1. Download: run 2 parallel streams for durSec or target byte budget.
	dctx, dcancel := context.WithTimeout(ctx, time.Duration(durSec+3)*time.Second)
	defer dcancel()
	start := time.Now()
	var totalDown atomic.Uint64
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(dctx, http.MethodGet, "https://speed.cloudflare.com/__down?bytes=100000000", nil)
			req.Header.Set("User-Agent", "NanoEngine-SpeedTest/1.0")
			resp, err := client.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			buf := make([]byte, 64*1024)
			// Stop after target duration.
			for time.Since(start) < time.Duration(durSec)*time.Second {
				n, err := resp.Body.Read(buf)
				totalDown.Add(uint64(n))
				if err != nil {
					return
				}
			}
		}()
	}
	doneCh := make(chan struct{})
	go func() { wg.Wait(); close(doneCh) }()
	select {
	case <-doneCh:
	case <-time.After(time.Duration(durSec+2) * time.Second):
		dcancel()
	}
	dElapsed := time.Since(start).Seconds()
	res.BytesDown = totalDown.Load()
	if dElapsed > 0 {
		res.DownMbps = float64(res.BytesDown) * 8 / dElapsed / 1e6
		res.DownMBps = res.DownMbps / 8
	}

	// 2. Upload: POST random-ish fixed buffer stream with known content length.
	upBytes := int64(8 << 20) // 8 MiB default upload volume (scaled down on very fast links? keep 8MiB bounded time by client timeout)
	if res.DownMbps > 300 {
		upBytes = 24 << 20
	}
	upBody := &repeatReader{buf: make([]byte, 64*1024)}
	for i := range upBody.buf {
		upBody.buf[i] = byte(i*31 + 17)
	}
	uctx, ucancel := context.WithTimeout(ctx, 12*time.Second)
	defer ucancel()
	upStart := time.Now()
	uReq, _ := http.NewRequestWithContext(uctx, http.MethodPost, "https://speed.cloudflare.com/__up", io.NopCloser(&limitedRepeat{r: upBody, remain: upBytes}))
	uReq.ContentLength = upBytes
	uReq.Header.Set("Content-Type", "application/octet-stream")
	uReq.Header.Set("User-Agent", "NanoEngine-SpeedTest/1.0")
	uResp, err := client.Do(uReq)
	if err == nil {
		io.CopyN(io.Discard, uResp.Body, 4096)
		uResp.Body.Close()
		res.BytesUp = uint64(upBytes)
	}
	uElapsed := time.Since(upStart).Seconds()
	res.SampleSec = dElapsed + uElapsed
	if uElapsed > 0 && err == nil {
		res.UpMbps = float64(upBytes) * 8 / uElapsed / 1e6
		res.UpMBps = res.UpMbps / 8
	}
	if res.BytesDown == 0 && res.BytesUp == 0 {
		return res, errors.New("speedtest failed: no bytes transferred (network unreachable?)")
	}
	return res, nil
}

type limitedRepeat struct {
	r      *repeatReader
	remain int64
}

func (l *limitedRepeat) Read(p []byte) (int, error) {
	if l.remain <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > l.remain {
		p = p[:l.remain]
	}
	n, err := l.r.Read(p)
	l.remain -= int64(n)
	return n, err
}

type ProbeResult struct {
	OK          bool   `json:"ok"`
	Target      string `json:"target"`
	StatusCode  int    `json:"status_code,omitempty"`
	LatencyMS   int64  `json:"latency_ms"`
	TLSDaysLeft int    `json:"tls_days_left,omitempty"`
	TLSExpiry   string `json:"tls_expiry,omitempty"`
	Message     string `json:"message"`
}

// Probe checks an HTTP(S) URL, host:port TCP endpoint, or domain (DNS).
func Probe(ctx context.Context, target string) ProbeResult {
	target = strings.TrimSpace(target)
	res := ProbeResult{Target: target}
	start := time.Now()

	if strings.HasPrefix(target, "http://") || strings.HasPrefix(target, "https://") {
		transport := &http.Transport{
			TLSHandshakeTimeout:   6 * time.Second,
			ResponseHeaderTimeout: 6 * time.Second,
			TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
			DisableKeepAlives:     true,
		}
		defer transport.CloseIdleConnections()
		client := &http.Client{Transport: transport}
		cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(cctx, http.MethodGet, target, nil)
		if err != nil {
			res.Message = err.Error()
			return res
		}
		req.Header.Set("User-Agent", "NanoEngine-Monitor/1.0")
		resp, err := client.Do(req)
		if err != nil {
			res.LatencyMS = time.Since(start).Milliseconds()
			res.Message = err.Error()
			return res
		}
		defer resp.Body.Close()
		io.CopyN(io.Discard, resp.Body, 32*1024)
		res.LatencyMS = time.Since(start).Milliseconds()
		res.StatusCode = resp.StatusCode
		res.OK = resp.StatusCode < 400
		res.Message = fmt.Sprintf("HTTP %d in %d ms", resp.StatusCode, res.LatencyMS)
		if resp.TLS != nil && len(resp.TLS.PeerCertificates) > 0 {
			cert := resp.TLS.PeerCertificates[0]
			res.TLSDaysLeft = int(time.Until(cert.NotAfter).Hours() / 24)
			res.TLSExpiry = cert.NotAfter.Format("2006-01-02")
		}
		return res
	}

	// Bare IP literal (IPv4 or IPv6): already resolved, no DNS query needed.
	// Checking this before host:port avoids misparsing a bare IPv6 address like "2602:db8::1"
	// as host:port and sending it to LookupHost as a hostname.
	if ip := net.ParseIP(target); ip != nil {
		res.OK = true
		res.LatencyMS = time.Since(start).Milliseconds()
		res.Message = ip.String() + fmt.Sprintf(" (%d ms)", res.LatencyMS)
		return res
	}

	// TCP host:port (covers bracketed IPv6 like [2602:db8::1]:443).
	if host, portStr, err := net.SplitHostPort(target); err == nil {
		if _, err := strconv.Atoi(portStr); err == nil {
			cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
			defer cancel()
			d := net.Dialer{}
			conn, err := d.DialContext(cctx, "tcp", net.JoinHostPort(host, portStr))
			res.LatencyMS = time.Since(start).Milliseconds()
			if err != nil {
				res.Message = "TCP unreachable: " + err.Error()
				return res
			}
			conn.Close()
			res.OK = true
			res.Message = fmt.Sprintf("TCP %s open in %d ms", target, res.LatencyMS)
			return res
		}
	}
	u := target
	if strings.Contains(u, "://") {
		if parsed, err := url.Parse(u); err == nil {
			u = parsed.Hostname()
		}
	}
	// Bound DNS lookup so a blackholed resolver cannot hang the CLI (which passes
	// context.Background()) or a web request indefinitely.
	dctx, dcancel := context.WithTimeout(ctx, 8*time.Second)
	defer dcancel()
	ips, err := net.DefaultResolver.LookupHost(dctx, u)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Message = "DNS failed: " + err.Error()
		return res
	}
	res.OK = true
	if len(ips) > 8 {
		ips = ips[:8]
	}
	res.Message = strings.Join(ips, ", ") + fmt.Sprintf(" (%d ms)", res.LatencyMS)
	return res
}
