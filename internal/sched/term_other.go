//go:build !linux

package sched

func wrapTerminalShell(command, cwd string) string {
	return command
}
