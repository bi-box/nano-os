package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"nano/internal/rss"
)

func printRSSHelp() {
	fmt.Print(`nano rss — 超轻 RSS / Atom 订阅聚合阅读器（状态存 <data>/rss.json 0600）

用法: nano rss <子命令> [参数]

  add <url> [--name 名称] [--no-fetch]   添加订阅源并立即抓取一次（--no-fetch 仅添加）
  list                                  列出订阅源（ID / 名称 / 条目数 / 未读 / 最近抓取 / 错误）
  fetch [--id <ID>]                     抓取全部（或指定）订阅源，合并去重并保留已读状态
  items [--feed <ID>] [--unread] [--limit 20]   列出最新条目
  read <条目ID前缀|all> [--feed <ID>]    标记已读（all 可配合 --feed 只清某个源）
  rm <订阅源ID|URL>                      删除订阅源及其条目
  digest [--since 24h] [--limit 20]     输出纯文本摘要（适合定时推送 Telegram / 邮件）

通用参数: --data <目录>（默认 $NANO_DATA_DIR 或 ./data）、--json
`)
}

func cmdRSS(args []string) {
	if len(args) == 0 {
		printRSSHelp()
		os.Exit(2)
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "add":
		rssCmdAdd(rest)
	case "list", "ls":
		rssCmdList(rest)
	case "fetch", "sync", "refresh":
		rssCmdFetch(rest)
	case "items", "list-items":
		rssCmdItems(rest)
	case "read":
		rssCmdRead(rest)
	case "rm", "remove", "del":
		rssCmdRemove(rest)
	case "digest":
		rssCmdDigest(rest)
	case "help", "--help", "-h":
		printRSSHelp()
	default:
		fmt.Fprintf(os.Stderr, "nano rss: 未知子命令 %q\n\n", sub)
		printRSSHelp()
		os.Exit(2)
	}
}

// splitRSSArgs lets flags appear before or after positional arguments.
func splitRSSArgs(args []string, valueFlags map[string]bool) (flags, pos []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && a != "-" && a != "--" {
			flags = append(flags, a)
			name := strings.TrimLeft(strings.SplitN(a, "=", 2)[0], "-")
			if valueFlags[name] && !strings.Contains(a, "=") && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
		} else {
			pos = append(pos, a)
		}
	}
	return flags, pos
}

func rssEmitJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

func rssCmdAdd(args []string) {
	fs := flag.NewFlagSet("rss add", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "数据目录")
	name := fs.String("name", "", "订阅源显示名称（默认取站点标题）")
	noFetch := fs.Bool("no-fetch", false, "仅添加，不立即抓取")
	timeout := fs.Int("timeout", 20, "抓取超时秒数")
	asJSON := fs.Bool("json", false, "输出 JSON")
	flags, pos := splitRSSArgs(args, map[string]bool{"data": true, "name": true, "timeout": true})
	if err := fs.Parse(append(flags, pos...)); err != nil {
		os.Exit(2)
	}
	if fs.NArg() < 1 {
		fatal("用法: nano rss add <url> [--name 名称]")
	}
	st, err := rss.Load(*dataDir)
	if err != nil {
		fatal("%v", err)
	}
	now := time.Now()
	feed, added, err := rss.AddFeed(st, fs.Arg(0), *name, now)
	if err != nil {
		fatal("%v", err)
	}
	if !added {
		fmt.Printf("订阅源已存在: %s (%s) %s\n", feed.Name, feed.ID, feed.URL)
	} else {
		fmt.Printf("已添加: %s (%s) %s\n", feed.Name, feed.ID, feed.URL)
	}
	if *noFetch {
		if err := st.Save(*dataDir); err != nil {
			fatal("%v", err)
		}
		if *asJSON {
			rssEmitJSON(feed)
		}
		return
	}
	c := rss.NewClient()
	rep := rss.Refresh(context.Background(), st, c, rss.RefreshOptions{
		OnlyID:         feed.ID,
		Now:            now,
		PerFeedTimeout: time.Duration(*timeout) * time.Second,
	})
	if err := st.Save(*dataDir); err != nil {
		fatal("%v", err)
	}
	for i := range st.Feeds {
		if st.Feeds[i].ID == feed.ID {
			feed = st.Feeds[i]
		}
	}
	for _, r := range rep.Results {
		switch r.Status {
		case "error":
			fmt.Fprintf(os.Stderr, "抓取失败: %s\n", r.Error)
		case "not_modified":
			fmt.Printf("已抓取: %s — 无更新（%d 条）\n", feed.Name, r.Total)
		default:
			fmt.Printf("已抓取: %s — 新增 %d 条（共 %d 条，%dms，%d B）\n", feed.Name, r.Added, r.Total, r.MS, r.Bytes)
		}
	}
	if *asJSON {
		rssEmitJSON(map[string]any{"feed": feed, "report": rep})
	}
	if rep.Failed > 0 {
		os.Exit(1)
	}
}

func rssCmdList(args []string) {
	fs := flag.NewFlagSet("rss list", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "数据目录")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	st, err := rss.Load(*dataDir)
	if err != nil {
		fatal("%v", err)
	}
	if *asJSON {
		type feedView struct {
			rss.Feed
			Items  int `json:"items"`
			Unread int `json:"unread"`
		}
		out := make([]feedView, 0, len(st.Feeds))
		for _, f := range st.Feeds {
			out = append(out, feedView{Feed: f, Items: rssCountFeed(st, f.ID), Unread: st.UnreadCount(f.ID)})
		}
		rssEmitJSON(map[string]any{"feeds": out, "items": len(st.Items), "unread": st.UnreadCount("")})
		return
	}
	if len(st.Feeds) == 0 {
		fmt.Println("尚未添加任何订阅源。使用 `nano rss add <url>` 添加。")
		return
	}
	fmt.Printf("共 %d 个订阅源，%d 条条目，%d 条未读\n", len(st.Feeds), len(st.Items), st.UnreadCount(""))
	fmt.Printf("%-8s %-6s %-4s %-16s %s\n", "ID", "条目", "未读", "最近抓取", "名称 / URL")
	for _, f := range st.Feeds {
		fetched := "-"
		if !f.FetchedAt.IsZero() {
			fetched = f.FetchedAt.Local().Format("01-02 15:04")
		}
		line := fmt.Sprintf("%-8s %-6d %-4d %-16s %s", f.ID, rssCountFeed(st, f.ID), st.UnreadCount(f.ID), fetched, f.Name)
		if f.LastError != "" {
			line += "  [错误: " + f.LastError + "]"
		}
		fmt.Println(line)
		fmt.Printf("         %s\n", f.URL)
	}
}

func rssCmdFetch(args []string) {
	fs := flag.NewFlagSet("rss fetch", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "数据目录")
	onlyID := fs.String("id", "", "只抓取指定订阅源 ID")
	timeout := fs.Int("timeout", 20, "单个订阅源超时秒数")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	st, err := rss.Load(*dataDir)
	if err != nil {
		fatal("%v", err)
	}
	if len(st.Feeds) == 0 {
		fmt.Println("尚未添加任何订阅源。")
		return
	}
	id := strings.TrimSpace(*onlyID)
	if id != "" && id != "all" {
		idx, err := st.FindFeed(id)
		if err != nil {
			fatal("%v", err)
		}
		id = st.Feeds[idx].ID
	} else {
		id = ""
	}
	c := rss.NewClient()
	start := time.Now()
	rep := rss.Refresh(context.Background(), st, c, rss.RefreshOptions{
		OnlyID:         id,
		Now:            start,
		PerFeedTimeout: time.Duration(*timeout) * time.Second,
		OnResult: func(r rss.FeedResult) {
			if *asJSON {
				return
			}
			switch r.Status {
			case "error":
				fmt.Printf("[%s] %s: 失败 — %s (%dms)\n", r.FeedID, r.Name, r.Error, r.MS)
			case "not_modified":
				fmt.Printf("[%s] %s: 无更新（%d 条）(%dms)\n", r.FeedID, r.Name, r.Total, r.MS)
			default:
				fmt.Printf("[%s] %s: 新增 %d 条（共 %d 条）(%dms, %d B)\n", r.FeedID, r.Name, r.Added, r.Total, r.MS, r.Bytes)
			}
		},
	})
	if err := st.Save(*dataDir); err != nil {
		fatal("%v", err)
	}
	if *asJSON {
		rssEmitJSON(rep)
	} else {
		fmt.Printf("完成：%d 个订阅源，新增 %d 条，失败 %d 个，用时 %dms；当前共 %d 条（%d 未读）\n",
			len(rep.Results), rep.Added, rep.Failed, time.Since(start).Milliseconds(), len(st.Items), st.UnreadCount(""))
	}
	if rep.Failed > 0 {
		os.Exit(1)
	}
}

func rssCmdItems(args []string) {
	fs := flag.NewFlagSet("rss items", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "数据目录")
	feedRef := fs.String("feed", "", "只显示指定订阅源（ID 或 ID 前缀）")
	unread := fs.Bool("unread", false, "只显示未读")
	limit := fs.Int("limit", 20, "最多显示条数")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	st, err := rss.Load(*dataDir)
	if err != nil {
		fatal("%v", err)
	}
	feedID := ""
	if *feedRef != "" {
		idx, err := st.FindFeed(*feedRef)
		if err != nil {
			fatal("%v", err)
		}
		feedID = st.Feeds[idx].ID
	}
	items := st.ListItems(rss.ListFilter{FeedID: feedID, UnreadOnly: *unread, Limit: *limit})
	names := make(map[string]string, len(st.Feeds))
	for _, f := range st.Feeds {
		names[f.ID] = f.Name
	}
	if *asJSON {
		rssEmitJSON(map[string]any{"items": items, "count": len(items)})
		return
	}
	if len(items) == 0 {
		if *unread {
			fmt.Println("没有未读条目。")
		} else {
			fmt.Println("没有条目。先运行 `nano rss fetch`。")
		}
		return
	}
	for _, it := range items {
		flag := " "
		if !it.Read {
			flag = "*"
		}
		ts := it.PublishedAt
		if ts.IsZero() {
			ts = it.FetchedAt
		}
		fmt.Printf("%s %-16s %s  [%s] %s\n", flag, it.ID, ts.Local().Format("01-02 15:04"), names[it.FeedID], it.Title)
		if it.Link != "" {
			fmt.Printf("    %s\n", it.Link)
		}
		if it.Summary != "" {
			fmt.Printf("    %s\n", shortRunes(it.Summary, 140))
		}
	}
}

func rssCmdRead(args []string) {
	fs := flag.NewFlagSet("rss read", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "数据目录")
	feedRef := fs.String("feed", "", "配合 all 使用：只标记该订阅源的条目")
	flags, pos := splitRSSArgs(args, map[string]bool{"data": true, "feed": true})
	if err := fs.Parse(append(flags, pos...)); err != nil {
		os.Exit(2)
	}
	if fs.NArg() < 1 {
		fatal("用法: nano rss read <条目ID前缀|all> [--feed ID]")
	}
	st, err := rss.Load(*dataDir)
	if err != nil {
		fatal("%v", err)
	}
	feedID := ""
	if *feedRef != "" {
		idx, err := st.FindFeed(*feedRef)
		if err != nil {
			fatal("%v", err)
		}
		feedID = st.Feeds[idx].ID
	}
	n, err := st.MarkRead(fs.Arg(0), feedID)
	if err != nil {
		fatal("%v", err)
	}
	if err := st.Save(*dataDir); err != nil {
		fatal("%v", err)
	}
	if n == 0 {
		fmt.Println("没有需要标记的未读条目。")
	} else {
		fmt.Printf("已标记 %d 条为已读（剩余未读 %d 条）。\n", n, st.UnreadCount(""))
	}
}

func rssCmdRemove(args []string) {
	fs := flag.NewFlagSet("rss rm", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "数据目录")
	flags, pos := splitRSSArgs(args, map[string]bool{"data": true})
	if err := fs.Parse(append(flags, pos...)); err != nil {
		os.Exit(2)
	}
	if fs.NArg() < 1 {
		fatal("用法: nano rss rm <订阅源ID|URL>")
	}
	st, err := rss.Load(*dataDir)
	if err != nil {
		fatal("%v", err)
	}
	f, _, err := st.RemoveFeed(fs.Arg(0))
	if err != nil {
		fatal("%v", err)
	}
	if err := st.Save(*dataDir); err != nil {
		fatal("%v", err)
	}
	fmt.Printf("已删除订阅源 %s (%s) 及其条目。\n", f.Name, f.ID)
}

func rssCmdDigest(args []string) {
	fs := flag.NewFlagSet("rss digest", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "数据目录")
	since := fs.Duration("since", 24*time.Hour, "只包含该时间窗口内的条目（0 表示全部）")
	limit := fs.Int("limit", 20, "最多列出条数")
	asJSON := fs.Bool("json", false, "输出 JSON")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	st, err := rss.Load(*dataDir)
	if err != nil {
		fatal("%v", err)
	}
	var sinceTime time.Time
	if *since > 0 {
		sinceTime = time.Now().Add(-*since)
	}
	text := st.Digest(sinceTime, *limit)
	if *asJSON {
		rssEmitJSON(map[string]any{"digest": text, "unread": st.UnreadCount(""), "items": len(st.Items)})
		return
	}
	fmt.Print(text)
}

// rssCountFeed counts retained items of one feed for the CLI table.
func rssCountFeed(st *rss.State, feedID string) int {
	n := 0
	for _, it := range st.Items {
		if it.FeedID == feedID {
			n++
		}
	}
	return n
}
