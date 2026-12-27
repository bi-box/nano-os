<div align="center">

<img src="assets/banner.jpg" alt="NanoOS — The 100 KB Personal Cloud" width="100%" />

<br />

<p>
  <a href="https://github.com/bi-box/nano-os/releases"><img src="https://img.shields.io/github/v/release/bi-box/nano-os?style=flat-square&color=18181b&labelColor=09090b&label=RELEASE" alt="Release" /></a>
  <a href="https://github.com/bi-box/nano-os/actions"><img src="https://img.shields.io/github/actions/workflow/status/bi-box/nano-os/ci.yml?style=flat-square&color=27272a&labelColor=09090b&label=BUILD" alt="Build" /></a>
  <img src="https://img.shields.io/badge/CORE-100%20KB-27272a?style=flat-square&labelColor=09090b" alt="Core size" />
  <img src="https://img.shields.io/badge/RAM-%3C%201%20MiB-27272a?style=flat-square&labelColor=09090b" alt="Idle RAM" />
  <img src="https://img.shields.io/badge/GO%20DEPS-0-27272a?style=flat-square&labelColor=09090b" alt="Zero Go deps" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/LICENSE-MIT-27272a?style=flat-square&labelColor=09090b" alt="License" /></a>
</p>

# NanoOS — 100 KB 个人云

常驻 100 KB 静态 musl C 核心，待机 < 1 MiB 内存，0 第三方 Go 依赖。不依赖 Docker / Python / Node / FFmpeg。支持 Linux / Windows / Android。

<br />

<p>
  <a href="#快速开始"><b>快速开始</b></a>
  &nbsp;&nbsp;·&nbsp;&nbsp;
  <a href="#架构">架构</a>
  &nbsp;&nbsp;·&nbsp;&nbsp;
  <a href="#数据对比">数据对比</a>
  &nbsp;&nbsp;·&nbsp;&nbsp;
  <a href="#功能矩阵">功能矩阵</a>
  &nbsp;&nbsp;·&nbsp;&nbsp;
  <a href="#全部指令速查">指令速查</a>
  &nbsp;&nbsp;·&nbsp;&nbsp;
  <a href="#常见问题">FAQ</a>
</p>

</div>

---

## 核心指标

<table>
  <tr align="center">
    <td width="25%"><h1>100<small> KB</small></h1></td>
    <td width="25%"><h1>&lt; 1<small> MiB</small></h1></td>
    <td width="25%"><h1>0</h1></td>
    <td width="25%"><h1>3</h1></td>
  </tr>
  <tr align="center">
    <td><sub>常驻静态 musl C 核心</sub></td>
    <td><sub>64 MiB 容器待机内存</sub></td>
    <td><sub>第三方 Go 模块</sub></td>
    <td><sub>原生操作系统覆盖</sub></td>
  </tr>
</table>

---

## 快速开始

**Linux**（Debian / Ubuntu / Alpine，amd64 & arm64）

```sh
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh
```

**Windows**（Windows 10 / 11 / Server，无需管理员权限）

```powershell
irm https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.ps1 | iex
```

**Android**（免 Root）

安装 [Releases](https://github.com/bi-box/nano-os/releases/latest) 中的 **`NanoOS-android-arm64.apk`**，或在 Termux 中运行：

```sh
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install-android.sh | sh
```

<details>
<summary>高级部署 · 无人值守 / 指定模块 / 国内镜像 / Docker / 源码构建</summary>

<br />

```sh
# 无人值守全量安装，预设端口与初始密码
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- -y --port 8080 --password 'YourStrongPassword'

# 只装需要的模块（1=媒体下载, 6=系统监控, 7=零拷贝文件）
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --modules 1,6,7

# 国内网络镜像加速
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --mirror https://gh-proxy.com/

# Docker 运行
docker build -t nanoos:latest .
docker run -d --name nanoos -p 8080:80 -v nanoos-data:/opt/nano/data nanoos:latest

# 源码构建（Go 1.26+ & Zig 0.13+，零第三方 Go 模块）
make release
```

</details>

<br />

<div align="center">
  <img src="assets/ui-preview.svg" alt="NanoOS Console" width="100%" />
  <br />
  <sub>极简 Launchpad · 深浅双主题 · <kbd>⌘K</kbd> 全局搜索 · Gzip 首屏 15 KB</sub>
</div>

---

## 架构

传统方案：面板 + 青龙 + 密码库 + 下载器 + 反代，Docker Compose 镜像与依赖合计 400+ MB。

NanoOS 常驻层是 100 KB 静态 musl C 核心，无 GC、无运行时。Go 引擎按需启动，通过 `execve()` 在同一 PID 内切换，用 `NANO_LISTEN_FD` 继承监听 socket；闲置后自动回落到 C 核心。切换期间连接不中断，反代不报 502。

<br />

<div align="center">
  <img src="assets/architecture.svg" alt="NanoOS Dual-Core Architecture" width="100%" />
  <br />
  <sub>同 PID <code>execve()</code> 切换 · <code>NANO_LISTEN_FD</code> 继承监听 fd · 零断流</sub>
</div>

<br />

### 数据对比

| | 传统 Docker 个人云 | **NanoOS** |
| :--- | :--- | :--- |
| 常驻磁盘 | 400+ MB 镜像与依赖 | **100 KB 静态 C 核心** |
| 待机内存 | 150 – 400 MB | **< 1 MiB** |
| 运行时依赖 | Docker / Python / Node / FFmpeg | **无** |
| 模块切换 | 重启容器，反代 502 | **同 PID 切换，零断流** |
| 最低运行内存 | 1 – 2 GB RAM | **64 MiB 无 Swap** |
| 完整性校验 | 各发行包自行处理 | **安装包与双二进制三重 SHA-256 校验** |

<br />

### 设计取舍

| | |
| :--- | :--- |
| **常驻体积** | 静态 musl C 核心约 100 KB；只装基础模块时，磁盘上只有这一个文件。 |
| **零断流切换** | `execve()` 同 PID 切换 + `NANO_LISTEN_FD` 继承监听端口；按需唤醒 Go 引擎，闲置回落。 |
| **媒体引擎** | 不依赖 FFmpeg / yt-dlp；支持 B 站、YouTube 4K、抖音、Instagram、X、HLS (AES-128)，实时 fMP4 封装，直推 WebDAV / S3。 |
| **依赖控制** | 0 第三方 Go 模块，纯标准库静态编译；不向 `/tmp` 写文件。 |
| **模块管理** | 安装时勾选模块，随时增删；可设置内存上限，升级保留全部数据。 |
| **平台支持** | Linux 服务器、Windows 免提权后台、Android 原生 APK / Termux。 |

---

## 功能矩阵

| 层级 | 序号 | 模块 | 能力 |
| :--- | :---: | :--- | :--- |
| **常驻纯 C** | `6` | 系统监控 | CPU / 内存波形、cgroup 细项、`/proc` 进程管理、日志 |
| **常驻纯 C** | `7` | 零拷贝文件 | `sendfile()` 下载、流式上传、在线编辑器 |
| **常驻纯 C** | `8` | 极速终端 | 毫秒级沙箱 Shell，进程组隔离与超时保护 |
| **常驻纯 C** | `9` | 短链与博客 | 24×7 短链跳转、零 Go 静态博客、公开状态页 |
| **常驻纯 C** | `10` | 网络与工具 | 非阻塞 TCP / DNS 探针、编解码 / JWT / SHA-256 / 强密码 |
| **按需 Go** | `1` | 媒体下载 | B 站 / YouTube 4K / 抖音 / INS / X / HLS 实时合并与云搬运 |
| **按需 Go** | `2` | 定时任务 | 5/6 位 Cron、环境变量、GitHub/ZIP 拉库、沙箱看门狗 |
| **按需 Go** | `3` | 密码保险柜 | AES-256-GCM 密码库、TOTP、阅后即焚加密便签 |
| **按需 Go** | `4` | 运维与网络 | Uptime / TLS、DDNS、诊断 / 测速、S3 备份、`rtun` 隧道 |
| **按需 Go** | `5` | 内容与插件 | RSS 阅读器、图片压缩工坊、Webhook、插件、Telegram Bot |

---

## 全部指令速查

装完后在任意目录输入 **`nos`** 打开交互式主菜单（菜单内可直接输入 `update`、`mem 128` 等指令），或直接执行单条命令：

| 指令 | 说明 |
| :--- | :--- |
| `nos` | 打开 `0–8` 交互式主控制台（支持直接输指令） |
| `nos /help` | 查看全部可用指令与参数 |
| `nos update` | 检测 GitHub Releases 最新版本并无损升级 |
| `nos menu` | 进入 `0–11` 模块下载 / 安装 / 删除菜单 |
| `nos info` | 查看 IP、域名、端口、密码状态、已装模块与内存 |
| `nos up` / `stop` / `restart` | 启动 / 停止 / 重启 NanoOS 服务 |
| `nos port 8080` | 修改监听端口并自动重启生效 |
| `nos mem 128` | 自定义内存上限（纯 C 最低 `8M`，含 Go 最低 `32M`） |
| `nos passwd` | 重置管理员密码 |
| `nos log` | 查看最近 40 行运行日志 |
| `nos doctor` | 一键回收冷页缓存并检查 OOM 与磁盘 |
| `nos uninstall` | 卸载 NanoOS（加 `--purge` 同步删除数据） |

---

## 常见问题

<details>
<summary><b>为什么控制命令叫 <code>nos</code> 而不是 <code>nano</code>？</b></summary>
<p>避免与系统自带的 <code>nano</code> 文本编辑器冲突，统一使用 3 字母 <code>nos</code>（<b>N</b>ano<b>OS</b>）。</p>
</details>

<details>
<summary><b>只安装纯 C 模块（6–10）会怎样？</b></summary>
<p>安装器会自动跳过或移除 <code>nano-full</code>，磁盘上仅保留一个百 KB 级的 C 核心。日后需要重型功能，随时 <code>nos menu</code> 追加。</p>
</details>

<details>
<summary><b>如何无损升级、限制内存或彻底卸载？</b></summary>
<p>升级敲 <code>nos update</code>（保留全部配置与数据）；限制内存敲 <code>nos mem 128</code>；卸载敲 <code>nos uninstall</code>（加 <code>--purge</code> 一并清除数据）。</p>
</details>

---

<p align="center"><sub><a href="https://github.com/bi-box/nano-os/releases">Releases</a> &nbsp;·&nbsp; <a href="https://github.com/bi-box/nano-os/issues">Issues</a> &nbsp;·&nbsp; <a href="LICENSE">MIT License</a></sub></p>
