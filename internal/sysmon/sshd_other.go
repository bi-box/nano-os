//go:build !linux

package sysmon

import "context"

func StartSSHDGuard(ctx context.Context) {}
