package tools

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"
)

func TestProbeIPLiteralIPv4AndIPv6(t *testing.T) {
	// Bare IPv4 must not be treated as host:port or sent to DNS.
	r := Probe(context.Background(), "1.1.1.1")
	if !r.OK || !strings.Contains(r.Message, "1.1.1.1") {
		t.Fatalf("IPv4 literal failed: %+v", r)
	}
	// Bare IPv6 has multiple colons; previously misparsed as host:port then DNS-failed.
	r = Probe(context.Background(), "2602:fdb7:0:aa3::2c")
	if !r.OK || !strings.Contains(r.Message, "2602:fdb7:0:aa3::2c") {
		t.Fatalf("IPv6 literal failed: %+v", r)
	}
	// Bracketed IPv6 with port goes through TCP path (closed port -> fast fail, not DNS error).
	r = Probe(context.Background(), "[::1]:1")
	if r.OK || strings.Contains(r.Message, "DNS failed") {
		t.Fatalf("bracketed IPv6:port should take TCP path, got: %+v", r)
	}
}

func TestProbeDNSBoundedTimeout(t *testing.T) {
	// A cancelled context must be respected by the DNS branch without hanging.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	r := Probe(ctx, "nonexistent.invalid")
	elapsed := time.Since(start)
	if r.OK {
		t.Fatal("cancelled DNS lookup unexpectedly succeeded")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("DNS branch ignored context cancellation: took %v", elapsed)
	}
	if !strings.Contains(r.Message, "DNS failed") {
		t.Fatalf("expected DNS failure message, got %q", r.Message)
	}
}

func TestRepeatReaderAndLimitedRepeat(t *testing.T) {
	src := &repeatReader{buf: []byte("abcd"), pos: 0}
	lr := &limitedRepeat{r: src, remain: 10}
	buf := make([]byte, 3)
	var got []byte
	for {
		n, err := lr.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			if err.Error() != "EOF" {
				t.Fatalf("unexpected err: %v", err)
			}
			break
		}
	}
	if string(got) != "abcdabcdab" {
		t.Fatalf("limitedRepeat produced %q", got)
	}
	// Sanity: net.ParseIP used by Probe handles canonical forms.
	if net.ParseIP("::ffff:1.1.1.1") == nil {
		t.Fatal("expected IPv4-mapped IPv6 to parse")
	}
}
