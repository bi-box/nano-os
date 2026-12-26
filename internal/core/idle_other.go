//go:build !linux

package core

import (
	"net"
	"os"
	"time"
)

func ListenOrInherit(network, addr string) (net.Listener, error) {
	_ = os.Unsetenv("NANO_LISTEN_FD")
	return net.Listen(network, addr)
}

func HasHubReturn() bool                               { return false }
func HubExecTarget() (string, int64)                   { return "", 0 }
func TriggerExec(string, []string, time.Duration) bool { return false }
func TriggerHubReturn(time.Duration) bool              { return false }
func StartIdleExec(int64, string, []string, func())    {}
