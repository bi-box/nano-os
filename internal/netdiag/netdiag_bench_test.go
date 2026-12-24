package netdiag

import (
	"context"
	"net"
	"testing"
)

func BenchmarkPortsMatrix8x16(b *testing.B) {
	b.StopTimer()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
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
	hosts := make([]string, 8)
	for i := range hosts {
		hosts[i] = "127.0.0.1"
	}
	ports := make([]int, 16)
	ports[0] = openPort
	for i := 1; i < 16; i++ {
		ports[i] = 45000 + i // usually closed
	}
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Ports(context.Background(), hosts, ports, 100); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTraceLocal(b *testing.B) {
	b.StopTimer()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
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
	b.StartTimer()
	for i := 0; i < b.N; i++ {
		if _, err := Trace(context.Background(), "127.0.0.1", port, 4, 2, 300); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkNormalizeDomain(b *testing.B) {
	for i := 0; i < b.N; i++ {
		if _, err := normalizeDomain("https://sub.example.com/path"); err != nil {
			b.Fatal(err)
		}
	}
}
