//go:build linux

package sched

func wrapTerminalShell(command, cwd string) string {
	return "cd " + shellSingleQuote(cwd) + " 2>/dev/null || true\necho __NANO_BEGIN__\n( " + command + " )\n__nano_rc=$?\necho __NANO_CWD__$(pwd)\necho __NANO_RC__=$__nano_rc\nexit $__nano_rc"
}
