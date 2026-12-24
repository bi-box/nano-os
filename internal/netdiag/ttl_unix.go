//go:build !windows

package netdiag

import (
	"strings"
	"syscall"
)

// setTTL sets the IP unicast hop limit on a freshly created socket before
// connect(2), which is what makes TCP traceroute possible without raw sockets.
func setTTL(network string, fd uintptr, ttl int) error {
	if strings.HasSuffix(network, "6") {
		return syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_UNICAST_HOPS, ttl)
	}
	return syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_TTL, ttl)
}
