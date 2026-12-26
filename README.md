# NanoOS · 纳米工程

> **108 KiB 常驻 C 微核 + 9.96 MiB 按需 Go 引擎。把 64 MiB 内存小鸡跑成完整个人云工作台。**
> 零第三方依赖（100% Go 标准库 + 静态 musl C）、无 Docker/Python/Node/FFmpeg，全天候待机整机容器内存 **`< 1 MiB`**。

[![Release](https://img.shields.io/github/v/release/bi-box/nano-os?style=flat-square&color=10b981)](https://github.com/bi-box/nano-os/releases)
[![CI](https://img.shields.io/github/actions/workflow/status/bi-box/nano-os/ci.yml?style=flat-square&label=CI)](https://github.com/bi-box/nano-os/actions)
![Deps](https://img.shields.io/badge/Go%20deps-0-10b981?style=flat-square)
![C Core](https://img.shields.io/badge/C%20Core-108.6%20KiB-38bdf8?style=flat-square)
![Idle RAM](https://img.shields.io/badge/Idle%20cgroup-0.90%20MiB-a78bfa?style=flat-square)
![License](https://img.shields.io/badge/license-MIT-gray?style=flat-square)

---

## 一键安装（Debian / Ubuntu / Alpine · `amd64` & `arm64`）

```sh
# 交互式模块化安装（自动弹出序号菜单：0.所有功能 / 1-10.按需多选模块 / 11.删除面板）
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh
```

常用参数（也支持非交互模式）：

```sh
# 无人值守安装全部功能并指定端口与密码
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- -y --port 8080 --password 'YourStrongPassword'

# 仅按需安装指定模块（如 1=媒体下载, 6=系统监控, 7=零拷贝文件；只装 C 模块仅占 ~109 KiB）
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --modules 1,6,7

# 国内加速镜像
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --mirror https://gh-proxy.com/

# 装完后随时用极简指令 `nos` 管理面板（3 个字母，不与系统 nano 编辑器冲突）
nos                 # 打开快捷控制台（拉起/停止/重启/改端口/改密码/增删模块/日志/更新）
nos up              # 一键拉起面板并打印访问地址
nos info            # 查看访问地址、已装模块与实时内存
nos port 8080       # 一键修改监听端口
nos passwd          # 一键重置管理员密码
nos menu            # 进入 0-11 模块增删与卸载菜单
```

> 自动识别 **Debian / Ubuntu (`systemd`)** 与 **Alpine (`OpenRC`)**；所有下载与解压均落真实磁盘（绝不写 `/tmp` tmpfs），自动完成三重 SHA-256 校验，升级无损保留数据与密码。

---

## 为什么做 NanoOS（64 MiB 极限实测数据）

以下所有数字均实测于 **1 vCPU / 64 MiB RAM（无 Swap）/ 1 GiB 磁盘** 的 Alpine 3.24 Podman 容器（详细过程见 [`docs/BENCHMARKS.md`](docs/BENCHMARKS.md)）：

| 指标 | 传统方案（青龙 + yt-dlp + Vaultwarden + Uptime Kuma） | **NanoOS v0.4.0 实测** |
| --- | --- | --- |
| 磁盘占用 | 1.5–3.0 GiB（Docker 镜像 + 运行时） | **仅 2 个静态文件：`108.6 KiB` C + `9.96 MiB` Go**（整机仅用 1.4%） |
| 24×7 常驻内存（整机 cgroup） | 300–800 MiB | **`0.90 MiB / 64 MiB`**（常驻 C 微核 `VmRSS = 176 KiB`） |
| 6 大日常面板切换延迟 | 页面重加载 / 多容器常驻 | **`0 ms` 同进程 SPA 直切**（0 Go RAM） |
| 按需 Go 引擎启动峰值 | — | **`8.85–11.70 MiB`**（`POSIX_FADV_RANDOM` 禁盲预读 + `memory.reclaim`） |
| 按需 Go 引擎稳态内存 | — | **`8.09–9.14 MiB`**（Go 堆仅 `0.42–0.45 MiB`） |
| Go → C 闲置回落速度 | 无法释放 | **`2.9s` 压回 `0.90 MiB`**，全程内核 `oom = 0 / oom_kill = 0` |
| 主控首屏传输 | 几百 KB – 数 MB | **`14,196 B`**（构建期 `gzip -9` 预压缩直出，0 运行时 CPU） |

---

## 2 文件混合架构

```mermaid
flowchart LR
  U[浏览器 / ⌘K / CLI] --> C["/opt/nano/nano (108.6 KiB 静态 musl C)<br/>24×7 常驻 · 0.90 MiB cgroup"]
  C --> C1[6 大 0ms 原生工作区<br/>总览·系统/进程·零拷贝文件·短链/博客·C终端·TCP探针]
  C --> C2[24×7 零 Go 后台服务<br/>/s/* 302 · /site/* sendfile · /status · Nano Wake]
  C -- "按需单进程 execve<br/>(同一 PID，零内存叠加)" --> G["/opt/nano/nano-full --mode ... (9.96 MiB 纯标准库 Go)<br/>POSIX_FADV_RANDOM + memory.reclaim · 8–11 MiB"]
  G -- "闲置 180s 或一键返回" --> C
  G --> G1[定时任务 · 媒体/HLS/云搬运 · 密码库<br/>运维/DDNS/Uptime/rtun · RSS/图片/插件 · 全功能]
```

---

## 核心功能矩阵

### 常驻 C 微核（`0ms` 秒切 · `<1 MiB` 常驻 · 0 Go 内存）
- **实时总览与系统监控**：极简留白界面、实时 SVG 内存曲线、cgroup v2 内存细项（`anon`/`file`/`slab`/`dirty`/`memory.events`）、`/proc` 进程扫描与终止、服务日志查看。
- **零拷贝文件管理**：Linux `sendfile()` 零拷贝下载 + `POSIX_FADV_DONTNEED`、固定 `64 KiB` 流式上传（128 MiB 剩余磁盘红线保护）、在线文本弹窗编辑、0600 凭据文件沙箱隔离。
- **纯 C 沙箱极速终端**：直接 `pipe2 + fork + setpgid` 执行命令（`1–2 ms` 响应），内建 `RLIMIT_FSIZE=64 MiB` 与超时整组强杀，无需拉起 Go 即可排障。
- **24×7 短链与零 Go 静态博客**：`/s/<code>` 302 跳转 + `/site/` 零拷贝 Markdown 静态建站 + 公开状态页 `/status`。
- **网络探针与极客工具**：纯 C 非阻塞 TCP/DNS 延迟测速（`2 ms`）+ 浏览器本地 Base64/URL/JSON/JWT/SHA-256/时间戳/强密码生成。

### 按需 Go 专精引擎（单二进制 `--mode` 启动 · 稳态 `8–9 MiB`）
- **定时任务中枢（青龙-lite）**：5/6 位 Cron + `@every` / `@reboot`、环境变量与 `EnvAllow` 最小授权、GitHub/ZIP 订阅拉库（防 Zip Slip）、进程组 `RLIMIT` + RSS 看门狗 + `memguard` 节流。
- **视频解析与零盘云搬运**：B 站（WBI/`SESSDATA`）+ YouTube + **HLS/m3u8（含 AES-128 解密）**、纯 Go 实时 fMP4 双流合并推浏览器、**WebDAV / S3 Multipart 零落盘边下边传**（1 GiB 磁盘搬运几十 GB 视频）。
- **安全密码保险柜（Vault）**：AES-256-GCM + PBKDF2-HMAC-SHA256 密码库、零分配 TOTP 动态口令（支持 `otpauth://`）、阅后即焚加密便签（落盘零明文）。
- **运维监控与网络**：轻量 Uptime 存活与 TLS 证书监控、Cloudflare / 阿里云 DDNS、TCP 逐跳追踪 / 端口矩阵 / WHOIS、Cloudflare 测速、S3/R2 加密异机备份、纯 Go 加密反向隧道 `rtun`（替代 frpc）、IPv4 公网 HTTPS 隧道（`srv.us` / `localhost.run` / 自有 VPS）。
- **内容与插件生态**：流式 RSS/Atom 阅读器、YCbCr 低内存图片压缩工坊、入站 Webhook 中枢（GitHub HMAC 验签）、CLI + JSON Manifest 沙箱外部插件、Telegram Bot 远程控制。

---

## 本地构建与进阶部署

需要 Go 1.26+ 与 Zig 0.13（仅交叉编译 C 微核需要）：

```bash
# 运行全部单元测试与 6 个构建变体检查
go test -count=1 ./...

# 打包双架构 (linux/amd64 + linux/arm64) 2 文件 Release 包到 build/dist/
make release

# 1 条命令 SSH 部署到任意 Debian / Ubuntu / Alpine 服务器（不依赖 GitHub）
go run scripts/deploy.go --ssh root@your-server --port 80

# Docker 部署（~14 MiB Alpine 2 文件镜像）
docker build -t nanoos:latest .
docker run -d --name nanoos -p 8080:80 -v nanoos-data:/opt/nano/data nanoos:latest
```

---

## 许可协议

[MIT License](LICENSE)
