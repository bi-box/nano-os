package runner

import (
	"flag"
	"fmt"
	"os"
)

// RunSandboxCLI implements the internal `__run` subcommand for every server
// binary (full and on-demand sub-panels alike). Sub-panel binaries must share
// this entry point: runner spawns os.Executable() __run ... for shell jobs.
func RunSandboxCLI(args []string) {
	fs := flag.NewFlagSet("__run", flag.ExitOnError)
	fsize := fs.Int("fsize-mb", 0, "RLIMIT_FSIZE in MiB")
	cpuSec := fs.Int("cpu-sec", 0, "RLIMIT_CPU seconds")
	nofile := fs.Int("nofile", 1024, "RLIMIT_NOFILE")
	dashIdx := -1
	for i, a := range args {
		if a == "--" {
			dashIdx = i
			break
		}
	}
	if dashIdx >= 0 {
		_ = fs.Parse(args[:dashIdx])
		args = args[dashIdx+1:]
	} else {
		_ = fs.Parse(args)
		args = fs.Args()
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "__run requires command after --")
		os.Exit(2)
	}
	if err := SandboxExec(args, *fsize, *cpuSec, *nofile); err != nil {
		fmt.Fprintf(os.Stderr, "exec failed: %v\n", err)
		os.Exit(127)
	}
}
