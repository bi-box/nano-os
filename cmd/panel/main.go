//go:build panel_tasks || panel_media || panel_tools || panel_vault || panel_ops || panel_studio

// NanoEngine on-demand sub-panel. Built with exactly one of -tags
// panel_tasks / panel_media / panel_vault / panel_ops / panel_studio / panel_tools
// so it links only that module's code.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"nano/internal/core"
	"nano/internal/runner"
	"nano/internal/store"
	"nano/internal/tunnel"
	"nano/internal/web"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "__run" {
		runner.RunSandboxCLI(os.Args[2:])
		return
	}
	fs := flag.NewFlagSet("panel", flag.ExitOnError)
	addr := fs.String("addr", "127.0.0.1:18080", "listen address")
	dataDir := fs.String("data", "./data", "data directory on real disk")
	_ = fs.Bool("no-tunnel", false, "ignored: only one process runs at a time")
	idleExec := fs.String("idle-exec", "", "hub binary to exec back to when idle")
	idleSec := fs.Int64("idle-sec", 180, "idle seconds before exec back to hub")
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	fs.Parse(args)

	core.TuneRuntime(2 << 20)
	absData, err := filepath.Abs(*dataDir)
	if err != nil || absData == "" {
		fatal("data dir: %v", err)
	}
	_ = os.MkdirAll(filepath.Join(absData, "tmp"), 0o700)
	_ = os.Setenv("TMPDIR", filepath.Join(absData, "tmp"))

	st, err := store.Open(absData)
	if err != nil {
		fatal("open store: %v", err)
	}
	srv, initialPw, err := web.NewServer(st, *addr, os.Getenv("NANO_ADMIN_PASSWORD"))
	if err != nil {
		fatal("init panel: %v", err)
	}
	if initialPw != "" {
		fmt.Fprintf(os.Stderr, "[nano-panel] INITIAL ADMIN PASSWORD: %s\n", initialPw)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	binDir := envOr("NANO_BIN_DIR", filepath.Dir(absData))
	core.StartPageCacheJanitor(ctx, binDir)
	tm := tunnel.NewManager(absData)
	defer tm.ShutdownChild()
	go func() {
		time.Sleep(time.Second)
		tm.RestoreOnBoot()
	}()
	if *idleExec != "" {
		core.StartIdleExec(*idleSec, *idleExec,
			[]string{*idleExec, "hub", "--addr", *addr, "--data", *dataDir},
			tm.ShutdownChild)
	}
	initPanel(srv, st, ctx)

	fmt.Fprintf(os.Stderr, "[nano-panel] %s %s (%s) ready on %s, data=%s\n", core.Name, core.Version, panelName(), *addr, absData)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			fatal("http server: %v", err)
		}
	}()
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh
	cancel()
	shutCtx, shutCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer shutCancel()
	_ = srv.Shutdown(shutCtx)
	stopPanel()
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func fatal(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[nano-panel] "+format+"\n", args...)
	os.Exit(1)
}
