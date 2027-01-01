package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"nano/internal/rtun"
)

func printRtunHelp() {
	if cliIsEN() {
		fmt.Print(`nano rtun — Pure-Go encrypted reverse tunnel (replaces frpc / ssh -R; single binary for server & client)

Usage:
  rtun keygen [--data <dir>] [--out <file>] [--print]
      Generate a 32-byte shared secret token (default <data>/rtun.key, mode 0600); --print prints the full token

  rtun server [--control :7443] [--public :8080] [--data <dir>] [--token-file <file>]
              [--max-streams 32]
      Run on a public VPS: --control accepts tunnel clients, --public exposes forwarded traffic
      Token source: NANO_RTUN_TOKEN env or <data>/rtun.key (never passed via argv)

  rtun client --server <host:port> [--target 127.0.0.1:80] [--data <dir>] [--token-file <file>]
              [--max-streams 32]
      Run behind NAT/IPv6-only host: connects to server --control and forwards public traffic to --target

Security: Mutual HMAC-SHA256 challenge-response handshake + per-session AES-256-GCM encrypted frames.

Examples:
  # Public VPS (server)
  nano rtun keygen --out /etc/nano/rtun.key
  nano rtun server --control :7443 --public :8080 --token-file /etc/nano/rtun.key
  # Private host (client, exposes local :80 to VPS :8080)
  nano rtun client --server vps.example.com:7443 --target 127.0.0.1:80 --token-file /etc/nano/rtun.key
`)
		return
	}
	fmt.Print(`nano rtun — 纯 Go 反向隧道（替代 frpc / ssh -R，服务端 + 客户端同一二进制）

用法:
  rtun keygen [--data <目录>] [--out <文件>] [--print]
      生成 32 字节随机共享令牌（默认写入 <data>/rtun.key，权限 0600）；--print 同时打印完整令牌便于复制到对端

  rtun server [--control :7443] [--public :8080] [--data <目录>] [--token-file <文件>]
              [--max-streams 32]
      在拥有公网 IPv4 的服务器上运行：--control 接收隧道客户端，--public 暴露给访问者
      令牌来源：环境变量 NANO_RTUN_TOKEN 优先，否则读取 <data>/rtun.key（绝不经命令行传令牌，防 ps 泄露）

  rtun client --server <host:port> [--target 127.0.0.1:80] [--data <目录>] [--token-file <文件>]
              [--max-streams 32]
      在内网/无公网 IPv4 的机器上运行：连上 server 控制端口，把服务端公网连接转发到 --target
      断线自动指数退避重连（1s→30s 带抖动）；同一令牌的新连接会原子替换旧连接

安全：握手用共享令牌做双向 HMAC-SHA256 挑战应答，之后所有帧由令牌与随机数派生的
AES-256-GCM 会话密钥全程加密（无需证书，明文绝不落网）。

示例:
  # 公网 VPS（服务端）
  nano rtun keygen --out /etc/nano/rtun.key
  nano rtun server --control :7443 --public :8080 --token-file /etc/nano/rtun.key
  # 内网小鸡（客户端，把本机 80 面板暴露到 VPS 的 8080）
  nano rtun client --server vps.example.com:7443 --target 127.0.0.1:80 --token-file /etc/nano/rtun.key
`)
}

func cmdRtun(args []string) {
	if len(args) == 0 {
		printRtunHelp()
		os.Exit(2)
	}
	sub := strings.ToLower(args[0])
	rest := args[1:]
	switch sub {
	case "keygen", "key", "token":
		rtunCmdKeygen(rest)
	case "server", "serve":
		rtunCmdServer(rest)
	case "client", "connect":
		rtunCmdClient(rest)
	case "help", "--help", "-h":
		printRtunHelp()
	default:
		fmt.Fprintf(os.Stderr, tr("nano rtun: 未知子命令 %q\n\n", "nano rtun: unknown subcommand %q\n\n"), sub)
		printRtunHelp()
		os.Exit(2)
	}
}

func rtunLoadToken(dataDir, tokenFile string) ([]byte, error) {
	if env := os.Getenv("NANO_RTUN_TOKEN"); env != "" {
		return rtun.ParseToken(env)
	}
	path := tokenFile
	if path == "" {
		path = filepath.Join(dataDir, "rtun.key")
	}
	return rtun.LoadTokenFile(path)
}

func rtunCmdKeygen(args []string) {
	fs := flag.NewFlagSet("rtun keygen", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), tr("数据目录", "data directory"))
	out := fs.String("out", "", tr("令牌输出文件（默认 <data>/rtun.key）", "token output file (default <data>/rtun.key)"))
	print := fs.Bool("print", false, tr("同时打印完整令牌", "also print full token"))
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	tok, err := rtun.GenerateToken()
	if err != nil {
		fatal("rtun keygen: %v", err)
	}
	path := *out
	if path == "" {
		path = filepath.Join(*dataDir, "rtun.key")
	}
	if err := rtun.WriteTokenFile(path, tok); err != nil {
		fatal(tr("rtun keygen: 写入 %s 失败: %v", "rtun keygen: write %s failed: %v"), path, err)
	}
	parsed, _ := rtun.ParseToken(tok)
	fmt.Printf(tr("已生成 rtun 共享令牌（0600）: %s\n", "Generated rtun shared token (0600): %s\n"), path)
	fmt.Printf(tr("令牌指纹: %s\n", "Token fingerprint: %s\n"), rtun.RedactToken(parsed))
	if *print {
		fmt.Printf(tr("完整令牌（仅显示这一次，请复制到对端同路径 rtun.key）: %s\n", "Full token (shown once; copy to peer rtun.key): %s\n"), tok)
	} else {
		fmt.Println(tr("提示: 把该文件复制到服务端/客户端相同位置，或加 --print 打印完整令牌（注意不要留在聊天记录/日志里）", "Tip: copy this file to the peer server/client or pass --print to display it once."))
	}
}

func rtunCmdServer(args []string) {
	fs := flag.NewFlagSet("rtun server", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), tr("数据目录", "data directory"))
	control := fs.String("control", ":7443", tr("控制端口监听地址", "control listen address"))
	public := fs.String("public", ":8080", tr("公网入口监听地址", "public listen address"))
	tokenFile := fs.String("token-file", "", tr("共享令牌文件（默认 <data>/rtun.key）", "shared token file (default <data>/rtun.key)"))
	maxStreams := fs.Int("max-streams", rtun.DefaultMaxStreams, tr("最大并发转发连接数", "max concurrent forwarded streams"))
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	tok, err := rtunLoadToken(*dataDir, *tokenFile)
	if err != nil {
		fatal(tr("rtun server: 读取令牌失败: %v（先运行 nano rtun keygen --out <文件> 或设置 NANO_RTUN_TOKEN）", "rtun server: failed to load token: %v (run nano rtun keygen or set NANO_RTUN_TOKEN)"), err)
	}
	srv := &rtun.Server{
		Token:       tok,
		ControlAddr: *control,
		PublicAddr:  *public,
		MaxStreams:  *maxStreams,
	}
	lg := log.New(os.Stderr, "[rtun-srv] ", log.LstdFlags)
	srv.Logf = lg.Printf
	if err := srv.Listen(); err != nil {
		fatal("rtun server: %v", err)
	}
	fmt.Printf(tr("rtun server 已启动: 控制 %s | 公网 %s | 最大并发 %d | AES-256-GCM 加密 + HMAC 认证 | 令牌 %s\n", "rtun server started: control %s | public %s | max_streams %d | AES-256-GCM + HMAC | token %s\n"),
		srv.ControlListenAddr(), srv.PublicListenAddr(), *maxStreams, rtun.RedactToken(tok))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := srv.Serve(ctx); err != nil {
		fatal("rtun server: %v", err)
	}
}

func rtunCmdClient(args []string) {
	fs := flag.NewFlagSet("rtun client", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	dataDir := fs.String("data", envOr("NANO_DATA_DIR", "./data"), tr("数据目录", "data directory"))
	serverAddr := fs.String("server", "", tr("隧道服务端控制地址 host:port（必填）", "tunnel server control address host:port (required)"))
	target := fs.String("target", "127.0.0.1:80", tr("本地目标地址（服务端公网连接转发到这里）", "local target address"))
	tokenFile := fs.String("token-file", "", tr("共享令牌文件（默认 <data>/rtun.key）", "shared token file (default <data>/rtun.key)"))
	maxStreams := fs.Int("max-streams", rtun.DefaultMaxStreams, tr("最大并发转发连接数", "max concurrent forwarded streams"))
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	if *serverAddr == "" {
		fatal("%s", tr("rtun client: 必须提供 --server host:port", "rtun client: --server host:port is required"))
	}
	tok, err := rtunLoadToken(*dataDir, *tokenFile)
	if err != nil {
		fatal(tr("rtun client: 读取令牌失败: %v（先运行 nano rtun keygen --out <文件> 或设置 NANO_RTUN_TOKEN）", "rtun client: failed to load token: %v (run nano rtun keygen or set NANO_RTUN_TOKEN)"), err)
	}
	cl := &rtun.Client{
		ServerAddr: *serverAddr,
		TargetAddr: *target,
		Token:      tok,
		MaxStreams: *maxStreams,
	}
	lg := log.New(os.Stderr, "[rtun-cli] ", log.LstdFlags)
	cl.Logf = lg.Printf
	fmt.Printf(tr("rtun client 启动: 服务端 %s → 本地目标 %s（最大并发 %d，令牌 %s）\n", "rtun client started: server %s -> target %s (max_streams %d, token %s)\n"),
		*serverAddr, *target, *maxStreams, rtun.RedactToken(tok))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cl.Run(ctx); err != nil {
		fatal("rtun client: %v", err)
	}
}
