//go:build !linux

package core

import "time"

func HasHubReturn() bool                           { return false }
func HubExecTarget() (string, int64)               { return "", 0 }
func TriggerExec(string, []string, time.Duration) bool { return false }
func TriggerHubReturn(time.Duration) bool          { return false }
func StartIdleExec(int64, string, []string, func()) {}
