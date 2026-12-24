package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"nano/internal/netdiag"
)

func cmdDiag(args []string) {
	if len(args) == 0 {
		printDiagHelp()
		os.Exit(2)
	}
	kind := strings.ToLower(args[0])
	fs := flag.NewFlagSet("diag "+kind, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "输出 JSON")
	hostFlag := fs.String("hosts", "", "逗号分隔的主机列表（ports 模式）")
	portsFlag := fs.String("ports", "22,80,443", "逗号分隔的端口列表（ports 模式）")
	port := fs.Int("port", 443, "目标 TCP 端口（trace 模式）")
	hops := fs.Int("hops", 16, "最大跳数（trace 模式）")
	probes := fs.Int("probes", 3, "每跳探测包数（trace 模式）")
	timeout := fs.Int("timeout", 0, "单次探测超时毫秒")
	server := fs.String("server", "", "指定 WHOIS 服务器（可带 :port，whois 模式）")
	flags, pos := splitDiagArgs(args[1:])
	if err := fs.Parse(append(flags, pos...)); err != nil {
		os.Exit(2)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	emit := func(v any) {
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(v)
			return
		}
		switch r := v.(type) {
		case netdiag.TraceResult:
			fmt.Printf("TCP 路由追踪 %s:%d (%s)  可达=%v 端口开放=%v  耗时=%dms\n",
				r.Target, r.Port, r.IP, r.Reachable, r.PortOpen, r.ElapsedMS)
			fmt.Println("TTL   最小RTT  平均RTT  丢包   状态")
			for _, h := range r.Hops {
				fmt.Printf("%3d   %6dms %6dms  %3d%%   %s\n", h.TTL, h.MinRTTMS, h.RTTMS, h.LossPct, h.Note)
			}
			fmt.Println("说明:", r.Note)
		case netdiag.PortsResult:
			fmt.Printf("端口连通矩阵  耗时=%dms  开放=%d/%d\n", r.ElapsedMS, r.TotalOpen, len(r.Hosts)*len(r.Ports))
			fmt.Print("HOST")
			for _, p := range r.Ports {
				fmt.Printf(" %7d", p)
			}
			fmt.Println()
			for _, row := range r.Hosts {
				fmt.Printf("%-28s", row.Host)
				for _, c := range row.Cells {
					if c.Open {
						fmt.Printf(" %7d", c.LatencyMS)
					} else {
						fmt.Printf(" %7s", c.Error)
					}
				}
				fmt.Println()
			}
		case netdiag.WhoisResult:
			fmt.Printf("域名: %s\nWHOIS: %s\n到期: %s", r.Domain, r.Server, r.Expiry)
			if r.Expiry != "" {
				fmt.Printf("（剩余 %d 天）", r.DaysLeft)
			}
			fmt.Println()
			if r.Registrar != "" {
				fmt.Println("注册商:", r.Registrar)
			}
			if r.Note != "" {
				fmt.Println("说明:", r.Note)
			}
			fmt.Printf("耗时: %dms\n", r.ElapsedMS)
		}
	}

	switch kind {
	case "trace":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "用法: nano diag trace <host> [--port 443] [--hops 16] [--probes 3] [--json]")
			os.Exit(2)
		}
		res, err := netdiag.Trace(ctx, fs.Arg(0), *port, *hops, *probes, *timeout)
		if err != nil {
			fmt.Fprintln(os.Stderr, "追踪失败:", err)
			os.Exit(1)
		}
		emit(res)
	case "ports":
		hosts := splitCSV(*hostFlag)
		ports, err := parsePorts(*portsFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(2)
		}
		res, err := netdiag.Ports(ctx, hosts, ports, *timeout)
		if err != nil {
			fmt.Fprintln(os.Stderr, "矩阵探测失败:", err)
			os.Exit(1)
		}
		emit(res)
	case "whois":
		if fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "用法: nano diag whois <domain> [--server whois.example.com] [--json]")
			os.Exit(2)
		}
		res, err := netdiag.Whois(ctx, fs.Arg(0), *server)
		if err != nil {
			fmt.Fprintln(os.Stderr, "WHOIS 查询失败:", err)
			os.Exit(1)
		}
		emit(res)
	default:
		printDiagHelp()
		os.Exit(2)
	}
}

// splitDiagArgs lets flags appear before or after the positional argument
// (Go's flag package stops at the first non-flag token).
func splitDiagArgs(args []string) (flags, pos []string) {
	valueFlags := map[string]bool{
		"hosts": true, "ports": true, "port": true, "hops": true,
		"probes": true, "timeout": true, "server": true,
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && a != "-" {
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

func splitCSV(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func parsePorts(s string) ([]int, error) {
	parts := splitCSV(s)
	if len(parts) == 0 {
		return nil, fmt.Errorf("缺少 --ports 参数")
	}
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("无效端口: %q", p)
		}
		out = append(out, n)
	}
	return out, nil
}

func printDiagHelp() {
	io.WriteString(os.Stdout, `网络诊断箱（无需 CAP_NET_RAW，纯 Go 标准库）:
  nano diag trace <host> [--port 443] [--hops 16] [--probes 3] [--timeout 600] [--json]
       TCP 逐跳 TTL 追踪：不读 ICMP 中间跳 IP，仅测逐跳 RTT/丢包与可达性
  nano diag ports --hosts <h1,h2> --ports <22,80,443> [--timeout 1200] [--json]
       主机 x 端口连通矩阵（最多 8 主机 x 16 端口，8 并发）
  nano diag whois <domain> [--server <host[:port]>] [--json]
       TCP/43 WHOIS 查询与域名到期剩余天数（IANA / 内置 TLD 表自动定位）
`)
}
