package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nano/internal/shortlink"
	"nano/internal/site"
	"nano/internal/wake"
)

func cmdWake(args []string) {
	fs := flag.NewFlagSet("wake", flag.ExitOnError)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "data directory")
	refreshOnly := fs.Bool("refresh", false, "only recompute next_wake and status.html without running tasks")
	fs.Parse(args)

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("wake data dir: %v", err)
	}
	if *refreshOnly {
		nxt := wake.Refresh(absData)
		fmt.Printf("next_wake=%d\n", nxt)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := wake.RunDue(ctx, absData, func(format string, a ...any) {
		fmt.Fprintf(os.Stderr, format, a...)
	}); err != nil {
		fatal("wake failed: %v", err)
	}
}

func cmdShortlink(args []string) {
	if len(args) == 0 {
		fmt.Println(tr("用法: nano s <add|list|rm> [--data <目录>] ...", "Usage: nano s <add|list|rm> [--data <dir>] ..."))
		os.Exit(2)
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	fs := flag.NewFlagSet("s "+sub, flag.ExitOnError)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "data directory")
	code := fs.String("code", "", "custom short code")
	note := fs.String("note", "", "remark")
	ttl := fs.Int64("ttl", 0, "expiry TTL seconds (0=never)")
	fs.Parse(rest)

	st, err := shortlink.Open(*dataDir)
	if err != nil {
		fatal("shortlink open: %v", err)
	}
	switch sub {
	case "add", "new":
		if fs.NArg() < 1 {
			fatal("usage: nano s add [--code xx] [--ttl 3600] <url>")
		}
		l, err := st.Create(*code, fs.Arg(0), *note, *ttl)
		if err != nil {
			fatal("shortlink create: %v", err)
		}
		fmt.Printf("/s/%s -> %s\n", l.Code, l.URL)
	case "list", "ls":
		for _, l := range st.List() {
			fmt.Printf("%-12s hits=%-5d %s\n", l.Code, l.Hits, l.URL)
		}
	case "rm", "del":
		if fs.NArg() < 1 {
			fatal("usage: nano s rm <code>")
		}
		if err := st.Delete(fs.Arg(0)); err != nil {
			fatal("shortlink delete: %v", err)
		}
		fmt.Println("deleted:", fs.Arg(0))
	default:
		fatal("unknown shortlink subcommand %q", sub)
	}
}

func cmdSite(args []string) {
	if len(args) == 0 {
		fmt.Println(tr("用法: nano site <build|list> [--data <目录>]", "Usage: nano site <build|list> [--data <dir>]"))
		os.Exit(2)
	}
	sub := strings.ToLower(args[0])
	fs := flag.NewFlagSet("site "+sub, flag.ExitOnError)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "data directory")
	fs.Parse(args[1:])

	switch sub {
	case "build":
		stats, err := site.Build(*dataDir)
		if err != nil {
			fatal("site build: %s", trErr(err))
		}
		fmt.Printf(tr("站点构建完成: %d 篇文章, 共 %d 字节 -> %s/site/\n", "Site built: %d post(s), %d bytes -> %s/site/\n"), stats.Posts, stats.TotalBytes, *dataDir)
	case "list", "ls":
		for _, p := range site.ListPosts(*dataDir) {
			fmt.Printf("%-24s %s (%d B)\n", p.Slug, p.Title, p.Size)
		}
	default:
		fatal("unknown site subcommand %q", sub)
	}
}
