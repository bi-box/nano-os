# NanoEngine · 纳米工程

> **One 8 MiB static binary. 64 MiB of RAM is a feature, not an excuse.**
> 为 **1 vCPU / 64 MiB RAM / 1 GiB 磁盘** 的极限小鸡打造的单文件「任务中枢 + 视频流引擎 + 小工具生态」。
> 100% Go 标准库、零第三方依赖、`CGO_ENABLED=0` 纯静态编译，在 Alpine(musl) 上零 libc 依赖直接运行。

[![CI](https://img.shields.io/badge/CI-go%20vet%20%2B%20go%20test-blue)](#开发与测试) ![Deps](https://img.shields.io/badge/dependencies-0-brightgreen) ![Binary](https://img.shields.io/badge/binary-8.06%20MiB-orange) ![License](https://img.shields.io/badge/license-MIT-lightgrey)

## 为什么做这个（更轻，而且更吊）

传统方案在这种机器上的真实窘境：

| 你想做的事 | 传统方案 | 在 1C / 64MB / 1GB 上的结局 | **NanoEngine 的做法** |
| --- | --- | --- | --- |
| 青龙面板（定时任务 + 环境变量 + 拉库 + 日志） | Python + Node 前端 + SQLite + Redis/内置调度 + Docker 镜像 | 镜像 ~1GB，常驻 RSS 200–400MB，1GB 硬盘先被镜像吃掉一半 | **单二进制 8.06 MiB，常驻 RSS 3.7–10 MiB**，内置 SPA gzip 后 **~18 KiB**，零外部运行时 |
| 下载 YouTube / B 站高清视频 | Python `yt-dlp` + `ffmpeg` 先落盘 m4s 再合并 | Python 单次 RSS 40–80MB，ffmpeg 另算；几个 GB 的临时文件直接撑爆 1GB 盘或 tmpfs `/tmp`（tmpfs 吃的就是那 64MB 内存！） | **纯 Go 实时 fMP4 合并流**：两路 DASH 直接按时间戳交织封装成一个 `.mp4` 推给浏览器，**服务器磁盘零占用、无 ffmpeg、恒定内存** |
| 脚本把内存吃爆 / 写盘把机器搞挂 | 指望 Docker `-m` 或系统 OOM Killer | 小鸡容器里根本没法改子 cgroup `memory.max`（Permission denied），OOM Killer 连 `sshd` 和面板一起杀 | **三层防线**：进程组 `RLIMIT_*` + `VmRSS` 看门狗 + 自研用户态 `memory.high`（`memguard`）+ SSHD 自愈看门狗 |
| 家里宽带没有 IPv6，面板在 IPv6 小鸡上 | 打不开 `http://[2602:...]`，干瞪眼 | 面板跑得好好的，家里却访问不到 | **内置公网 HTTPS 反向隧道开关**（`srv.us` / `localhost.run` 免注册 HTTPS 域名或自有 VPS `ssh -R`）+ **网页终端**（无需 SSH 也能执行命令） |

## 实测数据（目标机：Dallas，Alpine 3.24 x86_64，cgroup v2 `memory.max = 64 MiB`）

以下均为真机实测（详见 [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md)）：

- **二进制体积**：`8.06 MiB`（8,454,270 字节，未用 UPX，不牺牲运行时解压内存；含内嵌 Web UI、HTTPS 服务器、Cron、沙箱、拉库、B站/YouTube 解析、fMP4 合并器、隧道管理、测速工具）。
- **面板自身 RSS**：刚启动最低 `3.67 MiB`（`VmRSS`），正常登录操作后稳态约 `8–10 MiB`。
- **整机 cgroup 内存**：`sshd` + OpenRC + `supervise-daemon` + `nano` 面板同时在跑，整个容器 `memory.current` 约 **25–31 MiB / 64 MiB**，还有一半以上余量。
- **磁盘占用**：`/opt/nano` 根目录约 **8 MB**，状态文件几十 KB；**tmpfs `/tmp` 写入量为 0**（所有子进程强制 `TMPDIR=/opt/nano/data/tmp` 落 overlay 磁盘）。
- **出网拉流带宽**：
  - YouTube H.264 明文直链（`ANDROID_VR` 客户端）：持续 Range 下载 **26–27 MB/s（~210 Mbps）**，未触发 `n` 限速。
  - B 站 DASH CDN（带 Referer/UA/WBI 签名）：Range 测试 **6.3–10 MB/s**，未登录给到 **720P**（配置 `SESSDATA` 可解锁 1080P+）。
- **安全/隔离实测通过项（12/12 PASS）**：24MB 内存超额看门狗精确点杀、超时整组回收零孤儿、手动停止、服务重启无孤儿进程、`EnvAllow` 环境变量最小授权（全局密钥不泄漏给第三方脚本）、管理员密码绝不注入子进程环境；`memguard` 在 96MB `dd` 脏页洪峰下自动节流并正常写完（7.1s），在 80MB tmpfs 炸弹下定点杀掉失控任务，全程内核 `oom_kill` 增量 = 0、SSH 不断线。
- **视频端到端实测（7/7 PASS）**：B站 480P 实时合并流全量下载 8.75MB / 80 个 `moof+mdat` / `mvhd` 时长 197.0s；YouTube 144p 合并流 5.5MB / 60 个片段 / 时长 213.0s；1080p 抽样 2.75 MB/s；后台存盘子进程中断后自动 Range 续传完成，峰值 RSS 12.7MB；下载接口支持 Range 206 与删除。

## 功能一览

- **青龙-lite 核心**
  - Cron：支持标准 5 位（分 时 日 月 周）、青龙 6 位（秒 分 时 日 月 周，兼容 `?`）、`@every 10m`、`@daily`、`@reboot`；时区默认 `Asia/Shanghai`（内嵌 `time/tzdata` 与时区配置）。
  - 队列与并发：默认并发 `1`（可在设置调到 1–8），同一任务防重入叠加，避免在 1 核 64MB 上任务雪崩。
  - 环境变量：CRUD + **批量导入 `KEY=VALUE` / `export KEY=VALUE`** + 自动原子生成 `data/env.sh` + 单任务 `inherit_env` / `env_allow` 白名单授权 + 值打码显示。
  - 订阅拉库：支持 GitHub 仓库地址（自动 `main` → `master` 回退、自动剥离仓库顶层目录）、任意 `.zip` URL 或单脚本 URL；带 **Zip Slip 拦截、禁止落地软链接、zip bomb 字节上限校验、原子目录替换（失败保留旧脚本）**。
  - 在线脚本编辑、实时运行日志（增量 offset 轮询，打开页面自动追日志）、JSON 一键备份与恢复、失败通知（Telegram `tgbot://token/chat_id`、企业微信/钉钉 Webhook，5 分钟冷却防轰炸）。
- **视频解析与极速流引擎**
  - B 站：BV / av / `b23.tv` 短链解析（粘贴 App 整段分享文案自动提取链接）、多 P `?p=` 选集、`buvid3` Cookie + WBI 签名、`SESSDATA` 支持；H.264+AAC 自动配对的 MP4 实时合并选项、单文件 MP4、纯音频 `m4a`。
  - YouTube：`ANDROID_VR` 免 JS 解密明文流（144P–1080P H.264 + AAC 实时合并 MP4、单文件 MP4、纯音频），支持配置 Cookie / PO Token，多客户端回退框架。
  - 通用 HTTP 直链解析与下载。
  - **三种下载方式**：浏览器直接下载实时合并流（不占服务器盘）、网页内嵌 `<video>` 预览（单流支持 `Range` 进度条拖动）、后台落盘任务（`.part` 断点续传 + 最低剩余磁盘水位保护 + 沙箱子进程执行，落盘文件支持在线下载与删除）。
- **三层内存与系统生存防线（本项目的灵魂）**
  1. **任务级隔离**：每个任务以独立进程组运行（`Setpgid` + `Pdeathsig`），在 `execve` 前通过 `nano __run` 自替换设置 `RLIMIT_FSIZE`（单文件字节上限）、`RLIMIT_CPU`、`RLIMIT_NOFILE`、`RLIMIT_CORE=0`，并用 **250ms 进程树 `VmRSS` 看门狗**（超预算整组 SIGKILL）+ 日志文件字节硬封顶。
  2. **cgroup 级用户态 `memory.high`（`memguard`）**：在内核拒绝委派 cgroup 内存控制器的容器里，50ms 读取一次**紧约束祖先 cgroup 的 `memory.current`**（把脏页缓存和 tmpfs 都算在内，而这些根本不计入 `VmRSS`）：
     - 达到 **70% 水位**：对所有受管任务发 `SIGSTOP` 暂停 + 异步 `syscall.Sync()` 触发内核写回脏页；
     - 降到 **62% 水位**：`SIGCONT` 恢复执行（滞回区间防抖动）；
     - 冲到 **80% 紧急线**：立即杀掉全部受管任务进程组并标记 `oom_killed`，调用 `sync()`；
     - 暂停超过 **4 秒**内存仍不下降（典型是 tmpfs 无盘可写、`sync()` 刷不动）：直接杀掉该任务，绝不陪它撞 `memory.max`。
  3. **存活自愈**：OpenRC `supervise-daemon` 配 `respawn_max=0`（无限重试，不因短时故障放弃）+ **`sshd` 自愈守护**（每 5s 探测 `127.0.0.1:22`，发现 sshd 不在监听自动拉起 `/usr/sbin/sshd`，可用 `NANO_SSHD_GUARD=0` 关闭）+ 守护进程崩溃时通过 `Pdeathsig` 内核级回收所有子进程不留孤儿。
- **内置原生小工具**：Cloudflare 上下行测速、HTTP 状态与 TLS 证书到期探测（直接输出剩余天数）、TCP 端口探测、DNS 解析查询；全部统一 CLI `nano speed` / `nano probe` 和 Web API。

## 架构速览

```mermaid
flowchart LR
  B[浏览器 / CLI / API] --> W[internal/web<br/>REST + 内嵌 SPA + 鉴权]
  W --> S[internal/sched<br/>Cron + 队列 + 重试冷却]
  W --> D[internal/dl<br/>B站 WBI / YouTube / 直链]
  D --> M[internal/mp4<br/>纯 Go 实时 fMP4 双流合并]
  S --> R[internal/runner<br/>进程组 + RLIMIT + RSS 看门狗]
  R --> MG[memguard<br/>50ms cgroup memory.current<br/>SIGSTOP/Sync/SIGCONT/Kill]
  R --> CH[子进程: nano __run / nano dl / nano sub-sync]
  W --> T[internal/tunnel<br/>公网 HTTPS 反向隧道 管理器]
  SYS[internal/sysmon<br/>sshd 端口自愈守护] -. 5s 探活 .-> SSHD[/usr/sbin/sshd]
```

## 快速开始

### 1. 本地构建（Windows / macOS / Linux 均可，零依赖）

需要 Go 1.26+：

```bash
# 交叉编译 linux/amd64 静态二进制到 build/nano-linux-amd64（附 .sha256）
go run scripts/build.go

# 交叉编译 linux/amd64 + linux/arm64 并先跑 vet + 测试
go run scripts/build.go --all --test
```

### 2. 部署到目标小鸡（Alpine + OpenRC）

本项目内置部署脚本：交叉编译 → 直接上传到 `/opt/nano/.nano.upload`（**绝不写 tmpfs `/tmp`**）→ 原子 `mv` 替换 → 配置 OpenRC 开机自启 → 重启并健康检查：

```bash
# 默认使用 ~/.ssh/config 里的 nano-dal 别名
go run scripts/deploy.go

# 或指定任意 SSH 目标（需要已配好密钥免密登录）
go run scripts/deploy.go --ssh root@你的地址 --dir /opt/nano
```

安装完成后：
- 可执行文件：`/opt/nano/nano`
- 数据目录（脚本、日志、下载、配置）：`/opt/nano/data`（权限 0700）
- 服务环境配置：`/etc/nano.env`（权限 0600，存放 `NANO_ADMIN_PASSWORD` 等；**修改密码后执行 `rc-service nano restart` 即生效**，已有文件在重复部署时不会被覆盖）
- OpenRC 管理：`rc-service nano start|stop|restart|status`，日志 `/var/log/nano.log`
- 安装目录内保留 OpenRC 配置：`deploy/nano.openrc`；systemd 用户可直接用 `deploy/nano.service`。

也可以直接把编译好的单个 `nano` 二进制拷到任何 Linux（Alpine / Debian / OpenWrt）机器运行：
```bash
./nano serve --addr :80 --data ./data
# 首次未设置 NANO_ADMIN_PASSWORD 时会生成随机强密码并打印在控制台，同时只写入 auth.json 的哈希
```

### 3. 本实例的真实入口（重要！别被面板 IPv4 误导）

这台达拉斯小鸡是跑在母鸡 Podman 里的 NAT 容器：
- **IPv6 入口地址**：`2602:fdb7:0:aa3::2c`（宿主机 NAT 地址，不是小鸡网卡上的 ULA `fd91:...`）
- **正确 SSH 命令**：`ssh root@2602:fdb7:0:aa3::2c -p 42821`（端口仍是面板转发外部端口 `42821`）
- 面板给的 `ssh root@23.188.240.197 -p 42821` **不能用作 SSH 入口**（`23.188.240.197` 是母鸡 IPv4，`22` 是母鸡宿主机 OpenSSH_8.9p1，不是小鸡！）。
- 小鸡 Web 面板监听 `:80`，外部通过 IPv6 入口的 `8745` 或 `14163` 访问：`http://[2602:fdb7:0:aa3::2c]:8745`。

## 家里没有 IPv6，怎么访问面板？（三种方法）

如果你家里的宽带只有 IPv4，直接敲 `http://[2602:fdb7:0:aa3::2c]:8745` 浏览器是连不上的。按推荐顺序选：

1. **用内置「公网 HTTPS 隧道」一键开公网链接（最简单，手机/电脑 IPv4 直接打开）**
   - 打开面板 → 左侧「🌐 公网与终端」→ 选 `srv.us 免费免注册（推荐）` → 点「开启公网隧道」。
   - 3~8 秒后面板会显示一个 `https://xxxx.srv.us` 链接，**家里纯 IPv4 浏览器直接点开即可**，自带 HTTPS 证书；重启后自动恢复且地址不变（按密钥派生）。
   - `localhost.run` 作为备用模式保留，但免费档高峰期可能被限速到 ~1KB/s。
   - 如果你有任意一台公网 VPS（哪怕只有 IPv4），推荐选「自有 VPS SSH -R 私有隧道」，填 `root@你的VPS_IP` 和映射（如 `8080:127.0.0.1:80`），并在 VPS 上开启 `GatewayPorts`（若需外网访问端口），流量完全不经过第三方。
   - 注意：`srv.us` / `localhost.run` 属于第三方中转服务；面板本身有密码认证、登录防爆破、Origin CSRF 校验和 HttpOnly 会话，但请不要在面板里使用弱密码或复用重要密码。
2. **通过本机代理客户端访问 IPv6 入口（适合本机已有科学上网/代理软件的用户）**
   - 只要代理客户端的出站节点支持 IPv6，把浏览器的 HTTP/SOCKS 代理指向本机代理端口，直接访问 `http://[2602:fdb7:0:aa3::2c]:8745` 即可。
   - 同理 SSH 也可走 `ProxyCommand` 过本地 SOCKS5 连 `[2602:fdb7:0:aa3::2c]:42821`（本仓库开发脚本在 `scripts/dev/socks5_stdio.py`）。
3. **连不上 SSH 时先用「网页终端」自救**
   - 面板内置「网页终端」，每条命令都在沙箱里执行并记录工作目录。即使 `sshd` 被意外杀掉，只要面板 HTTP（或公网 HTTPS 隧道）还开着，就能在网页里直接运行 `/usr/sbin/sshd` 把 SSH 拉起来（内置 `sysmon` 也会每 5 秒自动帮你拉一次 sshd）。

## 命令行（CLI）

```bash
nano version
nano serve --addr :80 --data /opt/nano/data

# 解析视频清晰度（支持粘贴整段分享文本）
nano dl "https://www.bilibili.com/video/BVxxxx" --info
nano dl "https://www.youtube.com/watch?v=dQw4w9WgXcQ" --info --json

# 落盘下载（自动最优 avc1+AAC 合并为 MP4，断点续传）
nano dl "https://www.bilibili.com/video/BVxxxx" -o ./videos --opt mux:64:avc1

# 实时合并流输出到 stdout（Unix 管道友好，服务器端零临时文件）
nano dl "https://www.youtube.com/watch?v=dQw4w9WgXcQ" --stream --opt mux:136 > video.mp4

# 小工具
nano speed --sec 4
nano probe https://www.bilibili.com
nano probe 127.0.0.1:22

# 本机面板 API 快捷调用（自动读 /etc/nano.env 密码登录）
nano api GET /api/tasks
nano api POST /api/tasks '{"name":"test","command":"echo hi","cron":"@every 10m"}'
```

## 安全与边界（诚实清单）

- **不转码**：64MB 单核小鸡不做 H.264→H.265、压码率、烧字幕等重计算转码；只做无损容器合并/封装（DASH → fMP4）与高速流转发。
- **YouTube 接口易变**：当前依赖 `ANDROID_VR` 明文直链客户端（2026-12-23 实测稳定 26MB/s），Google 随时可能调整风控。失败时请先看报错原因，必要时在「小工具与设置」里填入 YouTube Cookie 或 PO Token；`n` 参数签名与多客户端自动矩阵在 M2 路线图中。
- **B 站清晰度与版权**：未登录 Cookie 最高一般 720P；1080P/4K/大会员清晰度需相应权限的 `SESSDATA`。部分海外机房 IP 可能遇到地区版权限制。
- **第三方脚本风险**：环境变量支持 `inherit_env=false` + `env_allow` 白名单来防止密钥被陌生脚本读走，但在同一容器里 root 运行的脚本理论上权限很大。订阅陌生仓库前请审查代码。
- **密码安全提示**：本实例初始 SSH 密码曾在聊天中明文出现过，建议方便时执行 `passwd` 更换 root 密码（已配置专用密钥 `~/.ssh/nano_ed25519` 免密登录，不会锁死自己）。面板密码保存在 `/etc/nano.env`（0600），哈希用 PBKDF2-HMAC-SHA256（60,000 轮）存在 `data/auth.json`。

## 开发与测试

```bash
go vet ./...
go test ./...
# 交叉编译验证
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -buildid=" ./cmd/nano
```

目录与多会话协作约定：
- `AGENTS.md`：后续所有会话/贡献者必读的铁律与踩坑清单
- `docs/ARCHITECTURE.md`：模块拓扑、fMP4 合并数学正确性证明、隔离设计
- `docs/ROADMAP.md`：多阶段路线图与候选「牛到炸」小工具池
- `docs/DECISIONS.md`：ADR 决策记录
- `docs/BENCHMARKS.md`：真机实测基准与故障复盘记录

## License

MIT
