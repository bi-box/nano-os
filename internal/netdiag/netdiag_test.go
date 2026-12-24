package netdiag

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

func TestTraceValidationAndLocal(t *testing.T) {
	ctx := context.Background()
	if _, err := Trace(ctx, "", 443, 5, 2, 200); err == nil {
		t.Fatal("empty host accepted")
	}
	if _, err := Trace(ctx, "example.com", 0, 5, 2, 200); err == nil {
		t.Fatal("port 0 accepted")
	}
	if _, err := Trace(ctx, "bad host", 443, 5, 2, 200); err == nil {
		t.Fatal("host with space accepted")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	res, err := Trace(ctx, "127.0.0.1", port, 4, 2, 400)
	if err != nil {
		t.Fatalf("Trace local: %v", err)
	}
	if res.IP != "127.0.0.1" || res.Port != port {
		t.Fatalf("unexpected target: %+v", res)
	}
	if len(res.Hops) == 0 || res.Hops[0].TTL != 1 {
		t.Fatalf("expected hops starting at ttl 1, got %+v", res.Hops)
	}
	if !res.Reachable || !res.PortOpen {
		t.Fatalf("loopback listener not reached: %+v", res)
	}
	for _, h := range res.Hops {
		if h.LossPct < 0 || h.LossPct > 100 {
			t.Fatalf("invalid loss pct: %d", h.LossPct)
		}
	}
}

func TestPortsMatrix(t *testing.T) {
	ctx := context.Background()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	openPort := ln.Addr().(*net.TCPAddr).Port
	// Find a likely closed port without relying on any particular service.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedPort := probe.Addr().(*net.TCPAddr).Port
	probe.Close()

	res, err := Ports(ctx, []string{"127.0.0.1"}, []int{openPort, closedPort}, 500)
	if err != nil {
		t.Fatalf("Ports: %v", err)
	}
	if len(res.Hosts) != 1 || len(res.Hosts[0].Cells) != 2 {
		t.Fatalf("unexpected matrix shape: %+v", res)
	}
	if !res.Hosts[0].Cells[0].Open || res.Hosts[0].Cells[1].Open {
		t.Fatalf("expected [open, closed], got %+v", res.Hosts[0].Cells)
	}
	if res.TotalOpen != 1 || res.Hosts[0].Open != 1 {
		t.Fatalf("unexpected open count: %+v", res)
	}
	if _, err := Ports(ctx, nil, []int{80}, 500); err == nil {
		t.Fatal("empty hosts accepted")
	}
	if _, err := Ports(ctx, []string{"127.0.0.1"}, []int{70000}, 500); err == nil {
		t.Fatal("invalid port accepted")
	}
	if _, err := Ports(ctx, []string{"127.0.0.1\r\nEVIL"}, []int{80}, 500); err == nil {
		t.Fatal("CRLF in host accepted")
	}
}

func TestWhoisMockServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	expiry := time.Now().Add(120 * 24 * time.Hour).UTC().Format("2006-01-02T15:04:05Z")
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				sc := bufio.NewScanner(c)
				if !sc.Scan() {
					return
				}
				if strings.TrimSpace(sc.Text()) != "example.com" {
					return
				}
				fmt.Fprintf(c, "Domain Name: EXAMPLE.COM\r\nRegistrar: Example Registrar, LLC\r\nRegistry Expiry Date: %s\r\n", expiry)
			}(c)
		}
	}()
	res, err := Whois(context.Background(), "https://EXAMPLE.com/abc", ln.Addr().String())
	if err != nil {
		t.Fatalf("Whois: %v", err)
	}
	if res.Domain != "example.com" {
		t.Fatalf("domain not normalized: %q", res.Domain)
	}
	if res.Expiry != expiry[:10] {
		t.Fatalf("expiry = %q, want %q", res.Expiry, expiry[:10])
	}
	if res.DaysLeft < 118 || res.DaysLeft > 121 {
		t.Fatalf("days_left = %d", res.DaysLeft)
	}
	if res.Registrar != "Example Registrar, LLC" {
		t.Fatalf("registrar = %q", res.Registrar)
	}
	if !strings.Contains(res.Raw, "EXAMPLE.COM") {
		t.Fatalf("raw missing: %q", res.Raw)
	}
}

func TestNormalizeDomainRejectsInjection(t *testing.T) {
	for _, bad := range []string{"", "a", "example.com\r\nEVIL: 1", "foo bar.com", "-bad.com", "example.com/path", "测试.com"} {
		if _, err := normalizeDomain(bad); err == nil {
			t.Fatalf("accepted bad domain %q", bad)
		}
	}
}

func TestExtractDateFormats(t *testing.T) {
	cases := []string{
		"Registry Expiry Date: 2027-06-15T04:00:00Z",
		"Expiration Time: 2027-06-15 04:00:00",
		"Expiry Date: 15-Jun-2027",
		"Expire Date: 2027/06/15",
		"paid-till: 2027-06-15",
	}
	for _, line := range cases {
		d, ok := extractDate(line)
		if !ok || d.Year() != 2027 || d.Month() != 6 || d.Day() != 15 {
			t.Fatalf("extractDate(%q) = %v, %v", line, d, ok)
		}
	}
}
