# 纳米工程（NanoEngine）项目长期记忆

## 核心目标与栈
- 目标：在 1 vCPU / 64 MiB RAM / 1 GiB 磁盘的小鸡上做开源级超轻工具平台（青龙-lite、视频解析/实时 MP4 合并流、小工具矩阵），多会话持续演进。
- 技术栈铁律：**Go 纯标准库（零第三方依赖）+ `CGO_ENABLED=0` 静态编译**；二进制约 8.06 MiB，面板 RSS ~8–10 MiB。禁用 UPX（解压吃 RSS）；不用嵌套 Podman（容器内无权限无设备）；不用子 cgroup `memory.max`（无委派权限）。
- 每次改完必跑：`go vet ./...`、`go test ./...`、`GOOS=linux` vet 与交叉编译。部署用 `go run scripts/deploy.go`（绝不往目标机 `/tmp` 写文件，`/tmp` 是吃内存的 tmpfs）。

## 目标机与网络事实
- 达拉斯小鸡是宿主机 Podman 里的 Alpine 3.24 + OpenRC 容器；PID 1 活着面板就显示“运行中”，**即使内部 sshd/nano 被 OOM 杀掉**。
- SSH 入口：**`ssh root@2602:fdb7:0:aa3::2c -p 42821`**（IPv6 入口地址 + 外部转发端口；面板 IPv4 `23.188.240.197` 是母鸡，不能当入口）。Web 入口：IPv6 地址 `:8745` 或 `:14163`（映射内部 80）。
- 本机无公网 IPv6，靠本地 sing-box SOCKS `127.0.0.1:10808` + `~/.ssh/config` 别名 `nano-dal`（密钥 `nano_ed25519`，ProxyCommand `scripts/dev/socks5_stdio.py`）连接。密码不写文件。
- **用户家宽带没有 IPv6**：给用户的面板链接必须考虑 IPv4 可达（内置 `internal/tunnel` 公网 HTTPS 隧道：localhost.run 或自有 VPS ssh -R，或本机代理转发），并提供网页终端做无 SSH 自救。

## 用户偏好与排障纪律（非常重要）
- 用户对“卡顿几分钟就被催着重启面板”非常反感。**连不上时先查本地代理/分流，间隔 20–30s 重试并持续等待至少 5–10 分钟，边等边做本地工作；不要反复弹窗催用户重启。**
- 用户喜欢直接、有真数据支撑、敢做难事的执行风格，不要空话套话。
