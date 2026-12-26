<div align="center">

<img src="assets/banner.svg" alt="NanoOS" width="100%" />

<br /><br />

<p>
  <a href="https://github.com/bi-box/nano-os/releases"><img src="https://img.shields.io/github/v/release/bi-box/nano-os?style=flat-square&color=10b981&label=Release" alt="Release" /></a>
  <a href="https://github.com/bi-box/nano-os/actions"><img src="https://img.shields.io/github/actions/workflow/status/bi-box/nano-os/ci.yml?style=flat-square&label=CI" alt="CI" /></a>
  <img src="https://img.shields.io/badge/Arch-amd64%20%7C%20arm64-18181b?style=flat-square" alt="Arch" />
  <img src="https://img.shields.io/badge/OS-Debian%20%7C%20Ubuntu%20%7C%20Alpine-18181b?style=flat-square" alt="OS" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-18181b?style=flat-square" alt="MIT" /></a>
</p>

<p>
  <a href="#一键安装">一键安装</a> &nbsp;·&nbsp;
  <a href="#日常控制指令">快捷指令</a> &nbsp;·&nbsp;
  <a href="#功能模块">功能模块</a> &nbsp;·&nbsp;
  <a href="#64-mib-真机实测">真机实测</a> &nbsp;·&nbsp;
  <a href="#本地构建">本地构建</a>
</p>

</div>

---

## 一键安装

支持 **Debian / Ubuntu (`systemd`)** 与 **Alpine (`OpenRC`)**，自动识别 `amd64` / `arm64`，绝不写 `/tmp` tmpfs：

```sh
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh
```

运行后自动弹出交互式序号菜单，可一次装全量，也可按需单选 / 多选模块（只装 C 模块时全机仅占 **110 KiB**），输入末尾序号可随时精准删除单个功能或卸载面板。

<details>
<summary>更多安装方式（指定端口、镜像加速、非交互、Docker）</summary>

```sh
# 无人值守安装全量并指定端口与密码
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- -y --port 8080 --password 'YourStrongPassword'

# 仅安装指定模块（如 1=媒体下载, 6=系统监控, 7=零拷贝文件）
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --modules 1,6,7

# 国内网络镜像加速
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --mirror https://gh-proxy.com/

# Docker 运行（~14 MiB Alpine 双文件镜像）
docker build -t nanoos .
docker run -d --name nanoos -p 8080:80 -v nanoos-data:/opt/nano/data nanoos
```

</details>

---

## 日常控制指令

装完后在任意目录敲 **`nos`** 即可管理面板（不与系统 `nano` 编辑器冲突）：

| 指令 | 说明 |
| --- | --- |
| `nos` | 打开交互式快捷控制台 |
| `nos up` | 一键拉起 / 启动面板并打印访问地址 |
| `nos stop` / `nos restart` | 停止 / 重启面板 |
| `nos info` | 查看访问地址、已装模块与实时容器内存 |
| `nos port 8080` | 一键修改监听端口并自动生效 |
| `nos passwd` | 重置管理员密码 |
| `nos menu` | 重新进入 `0–11` 增删功能 / 卸载菜单 |
| `nos update` | 无损升级到 GitHub 最新版 |

---

## 功能模块

采用 **2 文件混合架构**：日常高频操作全部驻留在 **110 KiB 静态 musl C 微核**中（`0ms` 无刷新直切，零 Go 内存）；重型能力由共享单二进制 **Go 引擎**按需原地 `execve` 唤醒，闲置 180 秒自动释放回落 `< 1 MiB`。

### 常驻纯 C 工作区 · `0ms` 秒切 · `< 1 MiB` 常驻

| 序号 | 模块 | 能力 |
| :---: | --- | --- |
| `6` | **系统监控** | 实时 CPU / 内存波形、cgroup v2 构成细项、`/proc` 进程管理、日志查看 |
| `7` | **零拷贝文件** | `sendfile()` 零拷贝下载、64 KiB 流式上传（128 MiB 余盘保护）、在线编辑、0600 凭据隔离 |
| `8` | **纯 C 极速终端** | 0 Go 内存沙箱 Shell（`1–2 ms` 响应），内建 `RLIMIT` 与超时进程组强杀 |
| `9` | **短链与博客** | 24×7 `/s/*` 302 短链、零 Go Markdown 静态博客（`/site/`）、公开状态页 `/status` |
| `10` | **网络探针工具** | 纯 C 非阻塞 TCP/DNS 延迟探测（`2 ms`）+ 浏览器本地编解码 / JWT / SHA-256 / 密码生成 |

### 按需 Go 专精引擎 · 单进程 `execve` · 稳态 `8–9 MiB`

| 序号 | 模块 | 能力 |
| :---: | --- | --- |
| `1` | **媒体下载** | B 站 / YouTube / HLS(AES-128) 纯 Go 实时 fMP4 合并、WebDAV & S3 Multipart 零落盘云搬运 |
| `2` | **定时任务** | 青龙-lite 5/6 位 Cron、环境变量与白名单授权、GitHub/ZIP 拉库、RSS 看门狗与 `memguard` 防 OOM |
| `3` | **密码保险柜** | AES-256-GCM 密码库、TOTP 动态口令（`otpauth://`）、阅后即焚加密便签（落盘零明文） |
| `4` | **运维与网络** | Uptime 存活与 TLS 监控、Cloudflare/阿里云 DDNS、路由追踪/端口矩阵/WHOIS、S3 加密备份、`rtun` 隧道 |
| `5` | **内容与插件** | 流式 RSS/Atom 阅读器、YCbCr 低内存图片压缩工坊、Webhook 中枢、CLI 沙箱插件、Telegram Bot |

---

## 64 MiB 真机实测

测试环境：**1 vCPU / 64 MiB RAM（无 Swap）/ 1 GiB 磁盘**（Alpine 3.24 Podman 容器，Linux 6.12 cgroup v2）。

| 指标 | 传统多容器方案 | **NanoOS** |
| --- | :---: | :---: |
| 磁盘占用 | 1.5 – 3.0 GiB | **110 KiB C + 9.96 MiB Go**（整机仅用 1.4%） |
| 24×7 常驻容器内存 | 300 – 800 MiB | **`0.90 MiB / 64 MiB`**（C 核心 RSS `176 KiB`） |
| Go 引擎启动峰值 | — | **`8.85 – 11.70 MiB`**（`POSIX_FADV_RANDOM` + `memory.reclaim`） |
| Go 引擎收敛稳态 | — | **`8.09 – 9.14 MiB`**（Go 堆 `0.42 MiB`） |
| Go → C 回落耗时 | 无法释放 | **`2.9s` 回落 `0.90 MiB`**，全程内核 `oom = 0` |
| 首屏传输体积 | 数百 KB – 数 MB | **`14.1 KiB`**（构建期 `gzip -9` 预压缩直出） |

---

## 本地构建

<details>
<summary>展开查看源码编译与单命令 SSH 部署</summary>

依赖：Go 1.26+（零第三方 Go 模块）与 Zig 0.13（仅静态编译 C 微核需要）。

```sh
# 运行全部单元测试与 6 个构建变体
go test -count=1 ./...

# 打包双架构 (linux/amd64 + linux/arm64) 2 文件 Release 到 build/dist/
make release

# 1 条命令通过 SSH 部署到任意 Debian / Ubuntu / Alpine 服务器
go run scripts/deploy.go --ssh root@your-server --port 80
```

</details>

---

<div align="center">
  <sub>MIT License · Built with zero third-party Go dependencies for 64 MiB machines.</sub>
</div>
