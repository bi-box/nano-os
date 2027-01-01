package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"nano/internal/core"
	"nano/internal/ddns"
	"nano/internal/dl"
	"nano/internal/i18n"
	"nano/internal/monitor"
	"nano/internal/runner"
	"nano/internal/s3"
	"nano/internal/sched"
	"nano/internal/store"
	"nano/internal/sub"
	"nano/internal/sysmon"
	"nano/internal/tgbot"
	"nano/internal/tools"
	"nano/internal/tunnel"
	"nano/internal/wake"
	"nano/internal/web"

	_ "time/tzdata"
)

var cliLang = i18n.ZH

func cliIsEN() bool         { return i18n.IsEN(cliLang) }
func tr(zh, en string) string { return i18n.Pick(cliLang, zh, en) }
func trMsg(s string) string { return i18n.Translate(cliLang, s) }
func trErr(err error) string {
	if err == nil {
		return ""
	}
	return i18n.Translate(cliLang, err.Error())
}

func extractGlobalLang(args []string) (string, []string) {
	var out []string
	var lang string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		if a == "--lang" && i+1 < len(args) {
			lang = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(a, "--lang=") {
			lang = strings.TrimPrefix(a, "--lang=")
			continue
		}
		out = append(out, a)
	}
	return lang, out
}

func initCLILang(override string, args []string) {
	dataDir := envOr("NANO_DATA_DIR", "./data")
	for i := 0; i < len(args); i++ {
		if args[i] == "--data" && i+1 < len(args) {
			dataDir = args[i+1]
			break
		}
		if strings.HasPrefix(args[i], "--data=") {
			dataDir = strings.TrimPrefix(args[i], "--data=")
			break
		}
	}
	cliLang = i18n.CLILang(override, dataDir)
}

func cmdLang(args []string) {
	fs := flag.NewFlagSet("lang", flag.ExitOnError)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "data directory")
	norm := normalizeFlagsFirst(args, map[string]bool{"data": true})
	fs.Parse(norm)
	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("data dir: %v", err)
	}
	if fs.NArg() == 0 {
		cur := i18n.ServerLang(absData)
		if cur == "" {
			cur = "auto"
		}
		fmt.Printf("%s: %s (effective: %s)\n", tr("当前系统语言", "Current system language"), cur, cliLang)
		fmt.Println(tr("用法: nano lang <en|zh|auto> [--data <目录>]", "Usage: nano lang <en|zh|auto> [--data <dir>]"))
		return
	}
	raw := strings.ToLower(strings.TrimSpace(fs.Arg(0)))
	target := i18n.Normalize(raw)
	if target == "" && raw != "auto" && raw != "default" {
		fatal("%s", tr("无效语言，请使用 en、zh 或 auto", "Invalid language; use en, zh, or auto"))
	}
	if err := i18n.SaveFile(absData, target); err != nil {
		fatal("save lang: %v", err)
	}
	if target != "" {
		cliLang = target
	}
	if target == "" {
		fmt.Printf("%s (%s/lang)\n", tr("已重置系统语言为自动检测", "System language reset to auto"), absData)
	} else {
		fmt.Printf("%s: %s (%s/lang)\n", tr("已切换系统语言", "System language updated"), target, absData)
	}
}

func main() {
	core.InitAndroidDNS()
	langFlag, args := extractGlobalLang(os.Args[1:])
	initCLILang(langFlag, args)
	// Multicall convenience: symlink binary as `nanod` or `nanodl` if desired.
	cmd := "help"
	if len(args) > 0 {
		cmd = args[0]
		args = args[1:]
	}

	switch cmd {
	case "serve", "server", "daemon":
		cmdServe(args)
	case "lang", "language":
		cmdLang(args)
	case "dl", "download":
		cmdDL(args)
	case "sub-sync":
		cmdSubSync(args)
	case "speed", "speedtest":
		cmdSpeed(args)
	case "probe":
		cmdProbe(args)
	case "diag":
		cmdDiag(args)
	case "rss":
		cmdRSS(args)
	case "rtun":
		cmdRtun(args)
	case "img":
		cmdImg(args)
	case "monitor":
		cmdMonitor(args)
	case "ddns":
		cmdDDNS(args)
	case "vault":
		cmdVault(args)
	case "wake":
		cmdWake(args)
	case "s", "shortlink":
		cmdShortlink(args)
	case "site":
		cmdSite(args)
	case "backup":
		cmdBackup(args)
	case "decrypt-backup", "s3-decrypt":
		cmdDecryptBackup(args)
	case "sys":
		cmdSys(args)
	case "api":
		cmdAPI(args)
	case "__run":
		cmdSandboxRun(args)
	case "version", "--version", "-v":
		fmt.Printf("%s %s (%s, go %s)\n", core.Name, core.Version, core.Codename, runtime.Version())
	case "help", "--help", "-h":
		printHelp()
	default:
		fmt.Fprintf(os.Stderr, tr("未知子命令 %q\n\n", "unknown subcommand %q\n\n"), cmd)
		printHelp()
		os.Exit(2)
	}
}

func printHelp() {
	if cliIsEN() {
		fmt.Printf(`NanoEngine %s — Single-binary all-in-one server toolkit built for 1 vCPU / 64 MiB machines

Usage: nano [--lang en|zh] <subcommand> [flags]

Server & Management:
  serve [--addr :80] [--data ./data]    Start Web panel + Cron scheduler (env: NANO_LISTEN / NANO_DATA_DIR / NANO_ADMIN_PASSWORD / NANO_LANG)
  lang [en|zh|auto] [--data ./data]     Show or switch system-wide server language (shared by Web, C Core, CLI, Bot, and status page)
  api <METHOD> </api/path> [JSON]       Call the local running panel API (auto-authenticates via env or /etc/nano.env)
  sys                                   Show current memory (cgroup / RSS), disk, and Go runtime metrics

Media & Downloads:
  dl <URL> --info                       Parse Bilibili / YouTube / Douyin / Instagram / X / direct URL and list formats
  dl <URL> -o <dir_or_file>             Download to disk (resumable .part + free-disk guard; best avc1+AAC mux by default)
      [--opt <id>] [--filename <name>] [--min-free-mb N]
  dl <URL> --stream [--opt <id>]        Stream media directly to stdout (e.g. nano dl URL --stream --opt mux:137 > out.mp4)
  sub-sync --url <URL> --dest <dir>     Sync GitHub repo zip / zip URL / single script into destination directory

Built-in Utilities:
  speed [--sec 4]                       Cloudflare download/upload bandwidth test
  probe <https://... | host:port | host> HTTP / TLS cert expiry / TCP / DNS probe
  diag <trace|ports|whois> ...          Network diagnostics: TCP TTL trace / port matrix / WHOIS expiry
  rss <add|list|fetch|items|read|rm|digest>  Lightweight streaming RSS/Atom reader & digest
  rtun <keygen|server|client>           Pure-Go encrypted reverse tunnel (replaces frpc / ssh -R)
  img <info|resize|thumb|compress|batch> Low-RAM image optimizer (direct YCbCr JPEG resampling + RSS guard)
  monitor --once [--data <dir>]         Run one uptime/TLS check pass and print results (auto-runs in serve)
  ddns [--once | --ip] [--data <dir>]   DDNS updater for Cloudflare / Aliyun DNS (--ip prints public IPv4/IPv6)
  vault <init|list|add|get|rm|passwd|otp|status>  AES-256-GCM password vault + TOTP generator (<data>/vault.json 0600)
  s <add|list|rm> [--data <dir>]        24x7 shortlink manager
  site <build|list> [--data <dir>]      Zero-copy Markdown static blog builder

Object Storage Backup (S3 / Cloudflare R2 / Backblaze B2):
  backup --endpoint <URL> --bucket <name> [--key <key>] [--data <dir>]
         Reads NANO_S3_ACCESS_KEY / NANO_S3_SECRET_KEY / NANO_S3_REGION; set NANO_S3_ENCRYPT_KEY for AES-256-GCM E2EE
  decrypt-backup --in <backup.tar.gz.enc> --out <dir>
         Decrypt and verify an encrypted backup (passphrase via NANO_S3_ENCRYPT_KEY)

Internal Sandbox Entrypoint (invoked by daemon):
  __run --fsize-mb N --cpu-sec N -- <command...>
`, core.Version)
		return
	}
	fmt.Printf(`NanoEngine (纳米工程) %s — 为 1C/64MB 极限机器而生的单文件工具中枢

用法: nano [--lang en|zh] <子命令> [参数]

服务与管理:
  serve [--addr :80] [--data ./data]    启动 Web 控制面板 + Cron 调度器 (环境变量 NANO_LISTEN / NANO_DATA_DIR / NANO_ADMIN_PASSWORD / NANO_LANG)
  lang [en|zh|auto] [--data ./data]     查看或切换全系统语言（同步 Web / C 微核 / CLI / Bot / 状态页）
  api <METHOD> </api/path> [JSON]       调用本机运行中的面板 API（自动从环境或 /etc/nano.env 读取管理员密码登录）
  sys                                  查看当前内存(cgroup/进程RSS)、磁盘与 Go 运行时指标

视频与下载:
  dl <URL> --info                      解析 B站/YouTube/直链，列出可用清晰度
  dl <URL> -o <目录或文件路径>          落盘下载（支持断点续传 .part 与磁盘水位保护，默认合并最优 avc1+AAC）
      [--opt <选项ID>] [--filename <名>] [--min-free-mb N]
  dl <URL> --stream [--opt <选项ID>]    实时流输出到标准输出（例如: nano dl URL --stream --opt mux:137 > out.mp4）
  sub-sync --url <URL> --dest <目录>     拉取 GitHub 仓库 zip / zip 直链 / 单脚本到指定目录（带安全校验）

原生小工具:
  speed [--sec 4]                      Cloudflare 上下行带宽测速
  probe <https://... | host:port | 域名> HTTP / TLS 证书到期 / TCP / DNS 探测
  diag <trace|ports|whois> ...         网络诊断箱：TCP 逐跳追踪 / 端口连通矩阵 / WHOIS 域名到期
  rss <add|list|fetch|items|read|rm|digest>  RSS/Atom 订阅聚合阅读器（流式解析、去重、摘要输出）
  rtun <keygen|server|client>           纯 Go 反向隧道：公网服务端 + 内网客户端多路复用转发（替代 frpc / ssh -R）
  img <info|resize|thumb|compress|batch> 超轻图片压缩/缩略图：JPEG 直接在 YCbCr 平面重采样（不分配 RGBA），像素上限+RSS 自保护
  monitor --once [--data <目录>]        立即执行一轮监控巡检并打印存活/延迟/TLS 剩余天数（后台定时巡检随 serve 自动运行）
  ddns [--once | --ip] [--data <目录>]   DDNS 动态域名：检测本机公网 IPv4/IPv6 并自动更新 Cloudflare / 阿里云 DNS 的 A/AAAA 记录
                                         （--ip 仅探测并打印当前公网 IP；凭据与记录存 <data>/ddns.json 0600；后台定时检查随 serve 自动运行）
  vault <init|list|add|get|rm|passwd|otp|status>   超轻加密密码库 + TOTP 动态口令（AES-256-GCM 落盘 <data>/vault.json 0600，主密码经 NANO_VAULT_PASS/stdin 传入）

备份到对象存储 (S3 / Cloudflare R2 / Backblaze B2):
  backup --endpoint <URL> --bucket <桶> [--key <对象键>] [--data <目录>]
         凭证走环境变量 NANO_S3_ACCESS_KEY / NANO_S3_SECRET_KEY / NANO_S3_REGION
         设置 NANO_S3_ENCRYPT_KEY 时启用 AES-256-GCM 流式端到端加密（明文 tar.gz 绝不落盘）
  decrypt-backup --in <backup.tar.gz.enc> --out <恢复目录>
         解密并校验备份（密码取 NANO_S3_ENCRYPT_KEY），全部帧认证通过后才原子落盘恢复

内部沙箱入口（由守护进程调用）:
  __run --fsize-mb N --cpu-sec N -- <命令...>
`, core.Version)
}

func defaultListenAddr() string {
	if runtime.GOOS == "windows" || core.IsAndroid() {
		return ":8745"
	}
	return ":80"
}

func displayLoopbackURL(listenAddr string) string {
	a := strings.TrimSpace(listenAddr)
	if a == "" {
		a = defaultListenAddr()
	}
	if strings.HasPrefix(a, ":") {
		return "http://127.0.0.1" + a
	}
	if strings.HasPrefix(a, "0.0.0.0:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(a, "0.0.0.0:")
	}
	if strings.HasPrefix(a, "[::]:") {
		return "http://127.0.0.1:" + strings.TrimPrefix(a, "[::]:")
	}
	if strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://") {
		return a
	}
	return "http://" + a
}

func cmdServe(args []string) {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	addr := fs.String("addr", envOr("NANO_LISTEN", defaultListenAddr()), "listen address, e.g. :80 or :8745 or 127.0.0.1:8080")
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "data directory on real disk (NOT /tmp)")
	mode := fs.String("mode", "full", "panel mode: full|tasks|media|vault|ops|studio")
	noTunnel := fs.Bool("no-tunnel", false, "skip tunnel auto-restore")
	idleExec := fs.String("idle-exec", "", "hub binary to exec back to when idle")
	idleSec := fs.Int64("idle-sec", 180, "idle seconds before exec back to hub")
	fs.Parse(args)

	m := strings.ToLower(strings.TrimSpace(*mode))
	if m == "" {
		m = "full"
	}
	core.DisableBinaryReadahead()
	core.ReclaimCgroupPageCache(true)
	limitMB := core.ParseMemLimitMB(os.Getenv("NANO_MEM_LIMIT_MB"))
	if limitMB == 0 {
		if mo := core.ReadMemOverview(); mo.Max > 0 {
			limitMB = mo.Max >> 20
		}
	}
	core.TuneRuntime(core.RecommendedGoSoftMemBytes(limitMB))
	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("data dir: %v", err)
	}
	// Redirect Go's own os.TempDir() away from Linux tmpfs /tmp.
	_ = os.MkdirAll(filepath.Join(absData, "tmp"), 0o700)
	if runtime.GOOS != "windows" {
		_ = os.Setenv("TMPDIR", filepath.Join(absData, "tmp"))
	}

	st, err := store.Open(absData)
	if err != nil {
		fatal("open store: %v", err)
	}
	srv, initialPw, err := web.NewServerWithMode(st, *addr, os.Getenv("NANO_ADMIN_PASSWORD"), m)
	if err != nil {
		fatal("init web server: %v", err)
	}

	fmt.Fprintf(os.Stderr, "[nano] %s %s (%s, os=%s/%s, mode=%s) starting on %s, data=%s\n",
		core.Name, core.Version, core.Codename, runtime.GOOS, runtime.GOARCH, m, *addr, absData)
	fmt.Fprintf(os.Stderr, "[nano] panel URL: %s\n", displayLoopbackURL(*addr))
	if initialPw != "" {
		fmt.Fprintf(os.Stderr, "[nano] INITIAL ADMIN PASSWORD (save it now): %s\n", initialPw)
	}

	var sc *sched.Service
	if m == "full" || m == "tasks" || m == "ops" {
		sc = sched.New(st, nil)
		srv.SetSched(sc)
	}
	if m == "full" || m == "media" {
		dlSvc := dl.NewService(func() dl.Config {
			var s store.Settings
			st.View(func(d *store.Data) { s = d.Settings })
			return dl.Config{
				BilibiliCookie:  s.BilibiliCookie,
				YouTubeCookie:   s.YouTubeCookie,
				YouTubePoToken:  s.YouTubePoToken,
				InstagramCookie: s.InstagramCookie,
				TwitterCookie:   s.TwitterCookie,
				DouyinCookie:    s.DouyinCookie,
				ProxyURL:        s.DownloadProxy,
			}
		})
		srv.SetDL(dlSvc)
	}

	tm := tunnel.NewManager(absData)
	srv.SetTunnelManager(tm)
	defer tm.ShutdownChild()
	if *idleExec != "" {
		core.StartIdleExec(*idleSec, *idleExec,
			[]string{*idleExec, "hub", "--addr", *addr, "--data", *dataDir},
			func() {
				wake.Refresh(absData)
				tm.ShutdownChild()
			})
	}

	guardCtx, cancelGuards := context.WithCancel(context.Background())
	defer cancelGuards()

	// Start serving HTTP immediately (inheriting the listening socket from C hub) so /api/health
	// and the console UI respond in milliseconds without waiting for background janitors.
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	runner.EnsureKernelMemHigh() // kernel-native cgroup throttle protects daemon/sshd even before first job
	core.StartPageCacheJanitor(guardCtx, envOr("NANO_BIN_DIR", filepath.Dir(absData)))
	if m == "full" || m == "ops" {
		sysmon.StartSSHDGuard(guardCtx)
		go srv.StartMonitor(guardCtx)
		go srv.StartDDNS(guardCtx)
	}
	if m == "full" || m == "studio" {
		go srv.StartTGBot(guardCtx)
		go srv.StartDropCleaner(guardCtx)
	}
	if m == "full" || m == "vault" {
		go srv.StartVaultJanitor(guardCtx)
	}
	if sc != nil {
		sc.Start()
	}
	if !*noTunnel && (m == "full" || m == "ops") {
		go func() {
			time.Sleep(1 * time.Second)
			tm.RestoreOnBoot()
		}()
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			fatal("http server: %v", err)
		}
	case s := <-sigCh:
		fmt.Fprintf(os.Stderr, "[nano] received %s, shutting down gracefully...\n", s)
		cancelGuards()
		runner.SetGuardSuspended(true)
		tm.ShutdownChild()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		go func() { _ = srv.Shutdown(ctx) }()
		if sc != nil {
			sc.Shutdown()
		}
		cancel()
	}
}

func dlConfigFromEnv() dl.Config {
	return dl.Config{
		BilibiliCookie:  os.Getenv("NANO_BILIBILI_COOKIE"),
		YouTubeCookie:   os.Getenv("NANO_YOUTUBE_COOKIE"),
		YouTubePoToken:  os.Getenv("NANO_YOUTUBE_POTOKEN"),
		InstagramCookie: os.Getenv("NANO_INSTAGRAM_COOKIE"),
		TwitterCookie:   os.Getenv("NANO_TWITTER_COOKIE"),
		DouyinCookie:    os.Getenv("NANO_DOUYIN_COOKIE"),
		ProxyURL:        envOr("NANO_DOWNLOAD_PROXY", os.Getenv("NANO_DL_PROXY")),
	}
}

func cmdDL(args []string) {
	// Support both `nano dl [flags] <url>` and `nano dl <url> [flags]` via flags-first normalization.
	fs := flag.NewFlagSet("dl", flag.ExitOnError)
	_ = fs.Bool("info", false, "print format options and exit (default when no -o/--stream)")
	jsonOut := fs.Bool("json", false, "with --info: print raw JSON")
	outPath := fs.String("o", "", "output file or directory")
	saveDir := fs.String("save-dir", "", "directory to save into (used by panel tasks)")
	optID := fs.String("opt", "", "format option ID from --info (default best mux/prog)")
	filename := fs.String("filename", "", "override output filename")
	minFreeMB := fs.Int("min-free-mb", 128, "minimum free disk space in MiB to preserve")
	streamStdout := fs.Bool("stream", false, "stream media directly to stdout")
	pushWebDAV := fs.String("push-webdav", "", "zero-disk stream push to WebDAV endpoint URL")
	davUser := fs.String("dav-user", os.Getenv("NANO_WEBDAV_USER"), "WebDAV username")
	davPass := fs.String("dav-pass", os.Getenv("NANO_WEBDAV_PASS"), "WebDAV password")
	pushS3 := fs.Bool("push-s3", false, "zero-disk stream push to configured S3/R2/B2 target")
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "data dir for S3/WebDAV config")
	sessdata := fs.String("sessdata", "", "Bilibili SESSDATA cookie")
	proxy := fs.String("proxy", "", "http:// or socks5:// proxy for downloads")
	quiet := fs.Bool("quiet-banner", false, "suppress extra banner")

	norm := normalizeFlagsFirst(args, map[string]bool{
		"o": true, "save-dir": true, "opt": true, "filename": true,
		"min-free-mb": true, "sessdata": true, "proxy": true,
		"push-webdav": true, "dav-user": true, "dav-pass": true, "data": true,
	})
	fs.Parse(norm)

	cfg := dlConfigFromEnv()
	if *sessdata != "" {
		cfg.BilibiliCookie = *sessdata
	}
	if *proxy != "" {
		cfg.ProxyURL = *proxy
	}
	svc := dl.NewService(func() dl.Config { return cfg })

	urls := fs.Args()
	if len(urls) == 0 {
		fatal("%s", tr("请提供 URL，例如: nano dl https://www.bilibili.com/video/BVxxxx --info", "Please provide a URL, e.g. nano dl https://www.youtube.com/watch?v=... --info"))
	}
	rawURL := urls[0]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if *pushWebDAV != "" {
		logf := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format, a...) }
		res, err := svc.PushWebDAV(ctx, rawURL, *optID, dl.WebDAVConfig{
			Endpoint: *pushWebDAV, Username: *davUser, Password: *davPass,
		}, *filename, logf)
		if err != nil {
			fatal("WebDAV push failed: %v", err)
		}
		fmt.Printf("%s (%s, %s)\n", res.Target, core.FormatBytes(uint64(res.Bytes)), res.Elapsed)
		return
	}
	if *pushS3 {
		tgt, err := s3.LoadTarget(*dataDir)
		if err != nil || tgt == nil {
			fatal("S3 target not configured in %s/backup_target.json", *dataDir)
		}
		logf := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format, a...) }
		res, err := svc.PushS3(ctx, rawURL, *optID, *tgt, *filename, 0, logf)
		if err != nil {
			fatal("S3 push failed: %v", err)
		}
		fmt.Printf("%s (%s, %s)\n", res.Target, core.FormatBytes(uint64(res.Bytes)), res.Elapsed)
		return
	}

	if *streamStdout {
		sp, err := svc.OpenStream(ctx, rawURL, *optID, "")
		if err != nil {
			fatal("open stream: %v", err)
		}
		defer sp.Close()
		if _, err := sp.Stream(ctx, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "\n[nano] stream error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	dir := *saveDir
	explicitFile := ""
	if *outPath != "" {
		if strings.HasSuffix(*outPath, string(os.PathSeparator)) || strings.HasSuffix(*outPath, "/") {
			dir = *outPath
		} else if ext := filepath.Ext(*outPath); ext != "" {
			dir = filepath.Dir(*outPath)
			explicitFile = filepath.Base(*outPath)
		} else {
			dir = *outPath
		}
	}

	if dir != "" || *outPath != "" {
		logf := func(format string, a ...any) { fmt.Fprintf(os.Stderr, format, a...) }
		p, err := svc.SaveToFile(ctx, rawURL, *optID, dir, firstNonEmpty(explicitFile, *filename), *minFreeMB, logf)
		if err != nil {
			fatal("download failed: %v", err)
		}
		fmt.Println(p)
		return
	}

	// Info mode (default when no -o / --stream).
	cctx, ccancel := context.WithTimeout(ctx, 30*time.Second)
	defer ccancel()
	info, err := svc.Parse(cctx, rawURL)
	if err != nil {
		fatal(tr("解析失败: %s", "Parse failed: %s"), trErr(err))
	}
	if *jsonOut {
		b, _ := json.MarshalIndent(info, "", "  ")
		fmt.Println(string(b))
		return
	}
	if cliIsEN() {
		fmt.Printf("Site: %s  ID: %s\nTitle: %s\nAuthor: %s  Duration: %ds\nURL: %s\n", info.Site, info.ID, trMsg(info.Title), info.Uploader, info.DurationSec, info.PageURL)
		if info.Warning != "" {
			fmt.Printf("Warning: %s\n", trMsg(info.Warning))
		}
		fmt.Println("\nAvailable formats (select with --opt <ID>):")
		for _, o := range info.Options {
			sz := "unknown"
			if o.SizeBytes > 0 {
				sz = core.FormatBytes(uint64(o.SizeBytes))
			}
			fmt.Printf("  %-18s %-36s %-10s %s\n", o.ID, shortRunes(trMsg(o.Label), 34), sz, trMsg(o.Note))
		}
		if !*quiet {
			fmt.Printf("\nExamples:\n  nano dl %s -o . --opt <ID>\n  nano dl %s --stream --opt <ID> > out.mp4\n", rawURL, rawURL)
		}
		return
	}
	fmt.Printf("站点: %s  ID: %s\n标题: %s\nUP主: %s  时长: %ds\n链接: %s\n", info.Site, info.ID, info.Title, info.Uploader, info.DurationSec, info.PageURL)
	if info.Warning != "" {
		fmt.Printf("提示: %s\n", info.Warning)
	}
	fmt.Println("\n可选格式（--opt 指定 ID）:")
	for _, o := range info.Options {
		sz := "未知大小"
		if o.SizeBytes > 0 {
			sz = core.FormatBytes(uint64(o.SizeBytes))
		}
		fmt.Printf("  %-18s %-36s %-10s %s\n", o.ID, shortRunes(o.Label, 34), sz, o.Note)
	}
	if !*quiet {
		fmt.Printf("\n用法示例:\n  nano dl %s -o . --opt <ID>\n  nano dl %s --stream --opt <ID> > out.mp4\n", rawURL, rawURL)
	}
}

func cmdSubSync(args []string) {
	fs := flag.NewFlagSet("sub-sync", flag.ExitOnError)
	u := fs.String("url", "", "repository / zip / script URL")
	dest := fs.String("dest", "", "destination directory on real disk")
	branch := fs.String("branch", "", "branch (default main then master)")
	include := fs.String("include", "", "regex for relative file paths")
	minFree := fs.Int("min-free-mb", 128, "minimum free disk MiB")
	fs.Parse(args)
	if *u == "" || *dest == "" {
		fatal("sub-sync requires --url and --dest")
	}
	res, err := sub.Sync(context.Background(), sub.Options{
		URL: *u, Branch: *branch, Include: *include, DestDir: *dest, MinFreeDiskMB: *minFree,
	}, func(format string, a ...any) { fmt.Printf(format, a...) })
	if err != nil {
		fatal("sub sync failed: %v", err)
	}
	fmt.Printf(tr("订阅同步成功: %d 个文件，共 %s -> %s\n", "Subscription synced: %d files, %s -> %s\n"), res.Files, core.FormatBytes(uint64(res.Bytes)), res.TargetDir)
}

func cmdSpeed(args []string) {
	fs := flag.NewFlagSet("speed", flag.ExitOnError)
	sec := fs.Int("sec", 4, "download sample seconds")
	fs.Parse(args)
	r, err := tools.SpeedTest(context.Background(), *sec)
	if err != nil {
		fatal("speedtest: %v", err)
	}
	fmt.Printf(tr("下行: %.1f Mbps (%.2f MB/s) | 上行: %.1f Mbps (%.2f MB/s)\n", "Down: %.1f Mbps (%.2f MB/s) | Up: %.1f Mbps (%.2f MB/s)\n"), r.DownMbps, r.DownMBps, r.UpMbps, r.UpMBps)
}

func cmdProbe(args []string) {
	if len(args) < 1 {
		fatal("usage: nano probe <target>")
	}
	r := tools.Probe(context.Background(), args[0])
	b, _ := json.Marshal(r)
	fmt.Println(string(b))
	if !r.OK {
		os.Exit(1)
	}
}

func cmdBackup(args []string) {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	endpoint := fs.String("endpoint", "", "S3-compatible endpoint URL, e.g. https://<acct>.r2.cloudflarestorage.com")
	bucket := fs.String("bucket", "", "bucket name")
	key := fs.String("key", "", "object key (default: nano/backup-<unix>.tar.gz)")
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "nano data directory")
	region := fs.String("region", envOr("NANO_S3_REGION", "auto"), "S3 region (R2: auto)")
	fs.Parse(args)

	access := os.Getenv("NANO_S3_ACCESS_KEY")
	secret := os.Getenv("NANO_S3_SECRET_KEY")
	if *endpoint == "" || *bucket == "" || access == "" || secret == "" {
		fatal("%s", tr("usage: nano backup --endpoint <URL> --bucket <桶> with NANO_S3_ACCESS_KEY / NANO_S3_SECRET_KEY set", "usage: nano backup --endpoint <URL> --bucket <bucket> with NANO_S3_ACCESS_KEY / NANO_S3_SECRET_KEY set"))
	}
	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("data dir: %v", err)
	}
	// Archive goes to <data>/tmp on real disk (never tmpfs /tmp), removed after upload.
	// Per-PID filename avoids collisions between overlapping manual/scheduled backups.
	_ = os.MkdirAll(filepath.Join(absData, "tmp"), 0o700)
	pass := os.Getenv("NANO_S3_ENCRYPT_KEY")
	suffix := ".tar.gz"
	if pass != "" {
		suffix += ".enc"
	}
	archive := filepath.Join(absData, "tmp", fmt.Sprintf("nano-backup-%d%s", os.Getpid(), suffix))
	var size int64
	if pass != "" {
		size, err = s3.CreateEncryptedArchive(absData, archive, pass)
	} else {
		size, err = s3.CreateArchive(absData, archive)
	}
	if err != nil {
		fatal("create archive: %v", err)
	}
	defer os.Remove(archive)
	objKey := *key
	if objKey == "" {
		objKey = fmt.Sprintf("nano/backup-%d%s", time.Now().Unix(), suffix)
	}
	cred := s3.Credentials{AccessKey: access, SecretKey: secret, Region: *region}
	if err := s3.UploadBackup(nil, *endpoint, cred, *bucket, objKey, archive); err != nil {
		fatal("upload backup: %v", err)
	}
	mode := tr("未加密", "unencrypted")
	if pass != "" {
		mode = tr("AES-256-GCM 加密", "AES-256-GCM encrypted")
	}
	fmt.Printf(tr("备份成功 (%s): %s -> %s/%s (%s)\n", "Backup succeeded (%s): %s -> %s/%s (%s)\n"), mode, core.FormatBytes(uint64(size)), *bucket, objKey, *endpoint)
}

func cmdDecryptBackup(args []string) {
	fs := flag.NewFlagSet("decrypt-backup", flag.ExitOnError)
	inPath := fs.String("in", "", "encrypted .tar.gz.enc file to decrypt and restore")
	outDir := fs.String("out", "", "destination directory (state.json / env.sh / scripts/ restored here)")
	fs.Parse(args)
	pass := os.Getenv("NANO_S3_ENCRYPT_KEY")
	if *inPath == "" || *outDir == "" || pass == "" {
		fatal("usage: NANO_S3_ENCRYPT_KEY=<pass> nano decrypt-backup --in <file.tar.gz.enc> --out <dir>")
	}
	if err := s3.ExtractEncryptedArchive(*inPath, pass, *outDir); err != nil {
		fatal("decrypt-backup failed: %v", err)
	}
	fmt.Printf(tr("恢复成功: %s -> %s (全部分帧 GCM 认证通过)\n", "Restore succeeded: %s -> %s (all GCM frames verified)\n"), *inPath, *outDir)
}

func cmdMonitor(args []string) {
	fs := flag.NewFlagSet("monitor", flag.ExitOnError)
	once := fs.Bool("once", false, "run one check pass now and print results")
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "nano data directory")
	fs.Parse(args)
	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("data dir: %v", err)
	}
	// Never call store.Open here: subcommands must not touch the daemon's live DB.
	// Fallback alert target comes from tgbot.json on disk if Telegram Bot is enabled.
	m, err := monitor.Open(absData, func() string {
		if cfg, err := tgbot.LoadConfig(absData); err == nil && cfg != nil && cfg.Enabled && cfg.Token != "" && cfg.ChatID != "" {
			return "tgbot://" + cfg.Token + "/" + cfg.ChatID
		}
		return ""
	})
	if err != nil {
		fatal("open monitor: %v", err)
	}
	items := m.List()
	if !*once {
		fmt.Printf(tr("已配置 %d 个监控项（后台定时巡检由 nano serve 守护进程自动执行）。加 --once 立即巡检一轮。\n", "%d monitor target(s) configured (checked automatically by nano serve). Pass --once to check now.\n"), len(items))
		for _, it := range items {
			fmt.Printf(tr("  [%s] %-20s %s  状态=%s 间隔=%ds\n", "  [%s] %-20s %s  status=%s interval=%ds\n"), it.Target.ID[:8], it.Target.Name, it.Target.URL, it.State.Status, it.Target.IntervalSec)
		}
		return
	}
	ctx := context.Background()
	for _, it := range items {
		if !it.Target.Enabled {
			continue
		}
		res, err := m.CheckNow(ctx, it.Target.ID)
		if err != nil {
			fmt.Printf(tr("  %-24s 检测失败: %s\n", "  %-24s check failed: %s\n"), it.Target.Name, trErr(err))
			continue
		}
		cert := ""
		if res.State.TLSDaysLeft > 0 {
			cert = fmt.Sprintf(tr("  TLS剩余=%d天", "  TLS=%dd"), res.State.TLSDaysLeft)
		}
		fmt.Printf(tr("  %-24s %-7s %5dms  24h可用率=%.1f%%%s  %s\n", "  %-24s %-7s %5dms  24h=%.1f%%%s  %s\n"), res.Target.Name, res.State.Status, res.State.LastMS, res.Uptime24h, cert, res.State.LastMsg)
	}
}

func cmdDDNS(args []string) {
	fs := flag.NewFlagSet("ddns", flag.ExitOnError)
	once := fs.Bool("once", false, "run one forced update cycle for all enabled records now")
	showIP := fs.Bool("ip", false, "print detected public IPv4/IPv6 addresses and exit")
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), "nano data directory")
	fs.Parse(args)
	if *showIP {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		for _, typ := range []string{"A", "AAAA"} {
			ip, err := ddns.DetectPublicIP(ctx, typ, "")
			if err != nil {
				fmt.Printf(tr("  %-4s 探测失败: %s\n", "  %-4s detect failed: %s\n"), typ, trErr(err))
				continue
			}
			fmt.Printf("  %-4s %s\n", typ, ip)
		}
		return
	}
	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		fatal("data dir: %v", err)
	}
	// Never call store.Open here: subcommands must not touch the daemon's live DB.
	m, err := ddns.Open(absData)
	if err != nil {
		fatal("open ddns: %v", err)
	}
	v := m.View()
	if !*once {
		if len(v.Records) == 0 {
			fmt.Println(tr("尚未配置 DDNS 记录（可在面板「工具与设置 → 动态域名」或 PUT /api/ddns 配置）。", "No DDNS records configured yet (configure in Tools & Settings → DDNS or PUT /api/ddns)."))
			return
		}
		fmt.Printf(tr("服务商=%s，共 %d 条记录（后台定时检查随 nano serve 自动运行）：\n", "provider=%s, %d record(s) (auto-checked by nano serve):\n"), v.Provider, len(v.Records))
		for _, r := range v.Records {
			en := tr("启用", "enabled")
			if !r.Enabled {
				en = tr("暂停", "paused")
			}
			fmt.Printf(tr("  %s %-32s [%s] 间隔=%ds 当前IP=%s 状态=%s %s\n", "  %s %-32s [%s] interval=%ds ip=%s status=%s %s\n"), r.Type, r.Name, en, r.IntervalSec, r.LastIP, r.Status, trMsg(r.LastError))
		}
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	results, runErr := m.RunOnce(ctx, true)
	if len(results) == 0 && runErr != nil {
		fatal("ddns: %s", trErr(runErr))
	}
	for _, res := range results {
		if res.Error != "" {
			fmt.Printf(tr("  %-4s %-32s 失败: %s\n", "  %-4s %-32s failed: %s\n"), res.Type, res.Name, trMsg(res.Error))
			continue
		}
		tag := tr("未变化", "unchanged")
		if res.Changed {
			tag = tr("已更新", "updated")
		}
		fmt.Printf("  %-4s %-32s %s  IP=%s  %s\n", res.Type, res.Name, tag, res.IP, trMsg(res.Message))
	}
	if runErr != nil {
		os.Exit(1)
	}
}

func cmdSys(args []string) {
	ms := &runtime.MemStats{}
	runtime.ReadMemStats(ms)
	mo := core.ReadMemOverview()
	cwd, _ := os.Getwd()
	free, _ := core.DiskFree(cwd)
	total, _ := core.DiskTotal(cwd)
	fmt.Printf("OS=%s/%s  GOMAXPROCS=%d  HeapAlloc=%s  RSS=%s\n",
		runtime.GOOS, runtime.GOARCH, runtime.GOMAXPROCS(0),
		core.FormatBytes(ms.HeapAlloc), core.FormatBytes(uint64(max(mo.SelfRSS, 0))))
	if mo.Max > 0 {
		fmt.Printf("Mem(%s)=%s / %s\n", mo.Scope, core.FormatBytes(uint64(max(mo.Current, 0))), core.FormatBytes(uint64(mo.Max)))
	}
	if total > 0 {
		fmt.Printf("Disk(%s)=free %s / total %s\n", cwd, core.FormatBytes(free), core.FormatBytes(total))
	}
	fmt.Printf("disk tmp=%s\n", os.TempDir())
}

func cmdSandboxRun(args []string) { runner.RunSandboxCLI(args) }

// cmdAPI talks to the local running daemon over loopback HTTP.
func cmdAPI(args []string) {
	if len(args) < 2 {
		fatal("usage: nano api <METHOD> </api/path> [jsonBody] (env NANO_API_ADDR default %s)", displayLoopbackURL(defaultListenAddr()))
	}
	method := strings.ToUpper(args[0])
	path := args[1]
	base := envOr("NANO_API_ADDR", displayLoopbackURL(envOr("NANO_LISTEN", defaultListenAddr())))
	pw := os.Getenv("NANO_ADMIN_PASSWORD")
	if pw == "" {
		envCandidates := []string{"/etc/nano.env"}
		if exe, err := os.Executable(); err == nil {
			envCandidates = append([]string{filepath.Join(filepath.Dir(exe), "nano.env")}, envCandidates...)
		}
		if localApp := os.Getenv("LOCALAPPDATA"); localApp != "" {
			envCandidates = append(envCandidates, filepath.Join(localApp, "NanoOS", "nano.env"))
		}
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			envCandidates = append(envCandidates, filepath.Join(home, "nano", "nano.env"))
		}
		for _, p := range envCandidates {
			if pw = readPasswordFromEnvFile(p); pw != "" {
				break
			}
		}
	}
	client := &http.Client{Timeout: 30 * time.Second}
	cookieVal := ""
	if path != "/api/login" && path != "/api/health" && pw != "" {
		body, _ := json.Marshal(map[string]string{"password": pw})
		lr, err := client.Post(base+"/api/login", "application/json", bytes.NewReader(body))
		if err != nil {
			fatal("login connect failed: %v", err)
		}
		io.Copy(io.Discard, io.LimitReader(lr.Body, 4096))
		lr.Body.Close()
		if lr.StatusCode != 200 {
			fatal("login failed: HTTP %d (check NANO_ADMIN_PASSWORD)", lr.StatusCode)
		}
		for _, c := range lr.Cookies() {
			if c.Name == "nano_sess" {
				cookieVal = c.Value
			}
		}
	}
	var bodyReader io.Reader
	if len(args) >= 3 {
		bodyReader = strings.NewReader(args[2])
	}
	req, err := http.NewRequest(method, base+path, bodyReader)
	if err != nil {
		fatal("request build: %v", err)
	}
	if bodyReader != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if cookieVal != "" {
		req.Header.Set("Cookie", "nano_sess="+cookieVal)
	}
	req.Header.Set(i18n.HeaderName, cliLang)
	resp, err := client.Do(req)
	if err != nil {
		fatal("api request: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	var pretty bytes.Buffer
	if json.Indent(&pretty, b, "", "  ") == nil {
		os.Stdout.Write(pretty.Bytes())
		fmt.Println()
	} else {
		os.Stdout.Write(b)
	}
	if resp.StatusCode >= 400 {
		os.Exit(1)
	}
}

func readPasswordFromEnvFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(line[7:])
		}
		if strings.HasPrefix(line, "NANO_ADMIN_PASSWORD=") {
			v := strings.TrimSpace(line[len("NANO_ADMIN_PASSWORD="):])
			v = strings.Trim(v, `"'`)
			return v
		}
	}
	return ""
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func normalizeFlagsFirst(args []string, valueFlags map[string]bool) []string {
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		t := args[i]
		if strings.HasPrefix(t, "-") && t != "-" && t != "--" {
			flags = append(flags, t)
			name := strings.TrimLeft(t, "-")
			if eq := strings.IndexByte(name, '='); eq >= 0 {
				name = name[:eq]
			}
			if !strings.Contains(t, "=") && valueFlags[name] && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
		} else {
			pos = append(pos, t)
		}
	}
	return append(flags, pos...)
}

func shortRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}

func fatal(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "nano: "+format+"\n", a...)
	os.Exit(1)
}
