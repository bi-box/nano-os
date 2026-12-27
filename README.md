<div align="center">

<img src="assets/banner.svg" alt="NanoOS Banner" width="100%" />

<br /><br />

<p>
  <a href="https://github.com/bi-box/nano-os/releases"><img src="https://img.shields.io/github/v/release/bi-box/nano-os?style=for-the-badge&color=10b981&labelColor=0f172a&label=RELEASE" alt="Release" /></a>
  <a href="https://github.com/bi-box/nano-os/actions"><img src="https://img.shields.io/github/actions/workflow/status/bi-box/nano-os/ci.yml?style=for-the-badge&labelColor=0f172a&label=BUILD" alt="CI" /></a>
  <img src="https://img.shields.io/badge/ARCH-amd64%20%7C%20arm64-38bdf8?style=for-the-badge&labelColor=0f172a" alt="Arch" />
  <img src="https://img.shields.io/badge/OS-Debian%20%7C%20Ubuntu%20%7C%20Alpine%20%7C%20Windows%20%7C%20Android-818cf8?style=for-the-badge&labelColor=0f172a" alt="OS" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/LICENSE-MIT-94a3b8?style=for-the-badge&labelColor=0f172a" alt="License" /></a>
</p>

<h3>追求极限</h3>

<p>
  <strong>110 KiB 常驻静态 C 微核</strong> + <strong>9.96 MiB 零依赖按需 Go 引擎</strong>。<br />
  没有 Docker、没有 Python、没有 Node、没有 FFmpeg，待机整机容器内存仅 <strong>0.90 MiB / 64 MiB</strong>。
</p>

<p>
  <a href="#-一键安装"><b>一键安装</b></a> &nbsp;•&nbsp;
  <a href="#-核心亮点"><b>核心亮点</b></a> &nbsp;•&nbsp;
  <a href="#-双核架构与内存对比"><b>双核架构</b></a> &nbsp;•&nbsp;
  <a href="#-模块化功能矩阵"><b>功能模块</b></a> &nbsp;•&nbsp;
  <a href="#-日常控制指令-nos"><b>快捷指令</b></a> &nbsp;•&nbsp;
  <a href="#-常见问题-faq"><b>FAQ</b></a>
</p>

</div>

<br />

<div align="center">
  <img src="assets/ui-preview.svg" alt="NanoOS Console Preview" width="100%" />
  <br />
  <sub>NanoOS 极简 Launchpad 控制台预览 · 暗夜极光 / 浅色瓷白双主题 · <code>⌘K</code> 全局命令面板 · 预压缩 Gzip 首屏仅 14.1 KiB</sub>
</div>

<br />

## ✨ 核心亮点

<table>
  <tr>
    <td width="33%" valign="top">
      <h4>⚡ 极致轻量 · 0.90 MiB 待机</h4>
      <p>常驻层是单个 <b>110 KiB</b> 静态 musl C 微核，直接服务 6 大高频工作区与 24×7 短链 / 静态博客，不驻留任何 GC 运行时。</p>
    </td>
    <td width="33%" valign="top">
      <h4>🔄 同一 PID 原地 <code>execve</code></h4>
      <p>重型功能由共享单二进制 Go 引擎按需唤醒，配合 <code>POSIX_FADV_RANDOM</code> 禁盲预读与 Linux <code>memory.reclaim</code>，峰值压至 <b>8.85–11.70 MiB</b>。</p>
    </td>
    <td width="33%" valign="top">
      <h4>🧩 真·模块化增删</h4>
      <p>安装时通过序号菜单自由多选模块，只装纯 C 模块时自动不落盘 Go 引擎（全机仅 <b>110 KiB</b>）；随时敲 <code>nos menu</code> 增删。</p>
    </td>
  </tr>
  <tr>
    <td width="33%" valign="top">
      <h4>🎬 零落盘视频与云搬运</h4>
      <p>纯 Go 实时 fMP4 双流合并直推浏览器，支持 B 站 / YouTube / <b>HLS (AES-128)</b>，以及 <b>WebDAV / S3 Multipart</b> 边下边传。</p>
    </td>
    <td width="33%" valign="top">
      <h4>🛡️ 三层防 OOM 生存防线</h4>
      <p>进程组 <code>RLIMIT_*</code> + <code>VmRSS</code> 看门狗 + cgroup v2 <code>memory.high</code> 节流保护，64 MiB 无 Swap 容器压测全程 <b>0 OOM</b>。</p>
    </td>
    <td width="33%" valign="top">
      <h4>🚀 零依赖 · 一行开箱</h4>
      <p>100% Go 标准库（0 第三方模块）+ Zig musl 静态 C，原生兼容 <b>Debian / Ubuntu (systemd)</b> 与 <b>Alpine (OpenRC)</b>，支持 <code>amd64 / arm64</code>。</p>
    </td>
  </tr>
</table>

<br />

## 🚀 一键安装

在任意 **Debian / Ubuntu / Alpine** 服务器上直接执行：

```sh
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh
```

### Windows 一键部署（Windows 10 / 11 / Server，无需管理员权限）

在 **PowerShell** 中直接执行：

```powershell
irm https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.ps1 | iex
```

- 默认安装到 `%LOCALAPPDATA%\NanoOS`，监听端口 `8745`（`http://127.0.0.1:8745`），自动注册用户登录隐藏自启并加入 `PATH`；
- 装完后在任意 PowerShell / CMD 窗口输入 **`nos`** 即可开关、改端口、查密码、看日志、一键升级或卸载；
- 也可直接到 [GitHub Releases](https://github.com/bi-box/nano-os/releases/latest) 下载 `nano-windows-amd64.zip`（或 `arm64`），解压后双击 `start-nano.bat` 即开即用。

### Android 部署（原生 APK 直接安装 / Termux 命令行，均无需 Root）

- **方式 1：原生 APK（推荐，零命令行）**
  到 [GitHub Releases](https://github.com/bi-box/nano-os/releases/latest) 下载 **`NanoOS-android-arm64.apk`**（约 4.5 MiB）直接安装打开：
  - 内置前台保活服务 + 全屏 WebView 面板 + 顶部「密码 / 局域网 / 浏览器 / 退出」快捷栏；
  - 点下载自动调用安卓系统 `DownloadManager` 存入手机 `Download/` 目录（支持中文文件名，B站 / YouTube / 抖音 / INS / X 免 Cookie 下载）。
- **方式 2：Termux 一键部署（支持 arm64 / armv7 / x86_64）**
  ```sh
  curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install-android.sh | sh
  ```
  默认监听 `:8745`，内置安卓无 `/etc/resolv.conf` 自动 DNS 解析回退、`termux-wake-lock` 保活、Termux:Boot 自启与完整 `nos` 快捷命令。

脚本会自动识别系统发行版、CPU 架构与 Init 系统，**所有下载与解压均在真实磁盘完成（绝不写 `/tmp` tmpfs）**，并自动完成压缩包与双二进制三重 SHA-256 校验。运行后会弹出交互式序号菜单：

```text
==================================================
  NanoOS · 模块化安装管理 (alpine/debian/ubuntu · amd64/arm64)
==================================================
   0. 所有功能        全部 10 大模块（C微核 110 KiB + 按需 Go 引擎）
   1. 媒体下载        [未装] B站 / YouTube / HLS / WebDAV·S3 云搬运
   2. 定时任务        [未装] 青龙-lite Cron / 脚本 / 环境变量 / 拉库
   3. 密码保险柜      [未装] AES-256-GCM 密码库 / TOTP / 加密便签
   4. 运维与网络      [未装] Uptime / DDNS / 诊断 / 测速 / 备份 / 隧道
   5. 内容与插件      [未装] RSS 阅读器 / 图片工坊 / Webhook / 插件 / TG
   6. 系统监控        [未装] 实时 CPU / 内存波形 / 进程查杀 / 日志 [纯C]
   7. 零拷贝文件      [未装] sendfile 下载 / 流式上传 / 在线编辑 [纯C]
   8. 纯 C 极速终端   [未装] 0 Go 内存沙箱 Shell [纯C]
   9. 短链与静态博客  [未装] 24×7 短链跳转 / 零 Go 静态建站 [纯C]
  10. 网络探针与工具  [未装] 非阻塞 TCP/DNS 探针 / 编解码工具箱 [纯C]
  11. 删除面板        卸载面板或删除指定已装功能

请输入序号（支持多选，如 0 或 1,6,7）：
```

> 输入 **`11`** 会进入「删除面板」二级菜单，可精准移除单个功能（删光所有 Go 模块会自动删掉 `nano-full` 释放 10 MiB 磁盘），或选 `0` 卸载整个面板。

<details>
<summary><b>展开更多安装方式（无人值守、指定端口、国内镜像加速、Docker）</b></summary>

<br />

```sh
# 1) 无人值守安装全量 + 指定端口与初始密码
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- -y --port 8080 --password 'YourStrongPassword'

# 2) 按需只装指定模块（例：1=媒体下载, 6=系统监控, 7=零拷贝文件）
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --modules 1,6,7

# 3) 国内网络镜像加速
curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --mirror https://gh-proxy.com/

# 4) Docker 极简镜像运行（~14 MiB Alpine）
docker build -t nanoos:latest .
docker run -d --name nanoos -p 8080:80 -v nanoos-data:/opt/nano/data nanoos:latest
```

</details>

<br />

## ⌨️ 日常控制指令：`nos`

安装完成后，在终端任意目录直接输入 **`nos`**（3 个字母，不与系统 `nano` 文本编辑器冲突）即可管理面板：

| 指令 | 作用 |
| :--- | :--- |
| **`nos`** | 打开交互式快捷总控菜单（实时状态、访问地址、内存与 1–9 操作） |
| **`nos up`** | 一键拉起 / 启动面板并直接打印 IPv4 / IPv6 访问地址 |
| **`nos stop`** / **`nos restart`** | 停止 / 重启面板 |
| **`nos info`** | 查看运行状态、已装模块、访问地址与 cgroup 内存 |
| **`nos port 8080`** | 一键修改监听端口并自动重启生效 |
| **`nos passwd`** | 一键重置管理员密码 |
| **`nos menu`** | 重新进入 `0–11` 增删功能 / 删除面板序号菜单 |
| **`nos log`** | 查看最近 40 行运行日志 |
| **`nos update`** | 无损升级到 GitHub 最新 Release |

<br />

## 🏗 双核架构与内存对比

<div align="center">
  <img src="assets/architecture.svg" alt="NanoOS Architecture and Memory Comparison" width="100%" />
</div>

<br />

## 🧩 模块化功能矩阵

### 常驻纯 C 工作区 · `0ms` 同进程直切 · `< 1 MiB` 内存

| 序号 | 模块 | 核心能力 |
| :---: | :--- | :--- |
| `6` | **系统监控** | 实时 CPU / 60s 内存曲线、cgroup v2 构成（`anon` / `file` / `slab` / `dirty`）、`/proc` 进程管理、实时日志 |
| `7` | **零拷贝文件** | Linux `sendfile()` 零拷贝下载、64 KiB 流式上传（128 MiB 余盘保护）、弹窗在线编辑、0600 凭据隔离 |
| `8` | **纯 C 极速终端** | `pipe2 + fork + setpgid` 直连沙箱 Shell（`1–2 ms`），内建 `RLIMIT_FSIZE=64 MiB` 与超时整组强杀 |
| `9` | **短链与博客** | 24×7 `/s/*` 302 短链、零 Go Markdown 静态博客（`/site/` 零拷贝托管）、公开状态页 `/status` |
| `10` | **网络探针工具** | 纯 C 非阻塞 TCP / DNS 延迟测速（`2 ms`）+ 浏览器本地编解码 / JWT / SHA-256 / 时间戳 / 强密码 |

### 按需 Go 专精引擎 · 单二进制 `--mode` 共享 · 稳态 `8–9 MiB`

| 序号 | 模块 | 核心能力 |
| :---: | :--- | :--- |
| `1` | **媒体下载** | B 站（WBI / `SESSDATA`）、YouTube、HLS/m3u8（AES-128 解密）、实时 fMP4 合并、WebDAV / S3 零盘搬运 |
| `2` | **定时任务** | 青龙-lite 5/6 位 Cron、`@every` / `@reboot`、环境变量与白名单授权、GitHub/ZIP 拉库、沙箱看门狗 |
| `3` | **密码保险柜** | AES-256-GCM + PBKDF2 密码库、零分配 TOTP（`otpauth://`）、阅后即焚加密便签（落盘零明文） |
| `4` | **运维与网络** | Uptime / TLS 证书监控、Cloudflare / 阿里云 DDNS、路由追踪 / 端口矩阵 / WHOIS、S3 加密备份、`rtun` 隧道 |
| `5` | **内容与插件** | 流式 RSS/Atom 阅读器、YCbCr 低内存图片压缩工坊、Webhook 中枢、CLI 沙箱插件、Telegram Bot |

<br />

## 📊 64 MiB 真机实测数据

测试环境：**1 vCPU / 64 MiB RAM（无 Swap）/ 1 GiB overlay 磁盘**，Alpine 3.24 Podman 容器（Linux 6.12 cgroup v2）。

| 实测指标 | v0.3.0 (10 文件) | v0.3.1 (5 文件) | **v0.4.2 (2 文件)** |
| :--- | :---: | :---: | :---: |
| 静态二进制总大小 | 43.3 MiB | 9.38 MiB | **`110 KiB` C + `9.96 MiB` Go** |
| 整机磁盘剩余 | 966.9 MiB | 1,010.0 MiB | **1,009.3 MiB / 1.0 GiB** |
| 6 个日常面板切换耗时 | ~1.5s (`execve`) | ~1.5s (`execve`) | **`0 ms` 同进程直切** |
| C 核心待机 `cgroup` 内存 | 1.12 MiB | 0.80 MiB | **`0.90 MiB`**（`VmRSS 176 KiB`） |
| 5 个 Go 模式最高峰值 | 37.54 MiB | 23.38 MiB | **`11.70 MiB`**（`tasks` 峰值 `8.85 MiB`） |
| Go 模式稳态内存 | 18.59 – 37.54 MiB | 9.92 – 12.79 MiB | **`8.09 – 9.14 MiB`**（堆 `0.42 MiB`） |
| Go → C 回落收敛耗时 | 22.0s | 2.9s | **`2.9s → 0.90 MiB`**，全程 **0 OOM** |

<br />

## ❓ 常见问题 FAQ

<details>
<summary><b>为什么装完后控制命令叫 <code>nos</code>，而不是 <code>nano</code>？</b></summary>
<p>因为几乎所有 Linux 发行版都自带 <code>nano</code> 文本编辑器，避免覆盖系统命令，所以使用更短的 3 字母 <b><code>nos</code></b>（<b>N</b>ano<b>OS</b>）。</p>
</details>

<details>
<summary><b>为什么强调绝不写 <code>/tmp</code>？</b></summary>
<p>在 64 MiB 内存的小鸡 / Podman 容器里，<code>/tmp</code> 通常是 <code>tmpfs</code>（直接吃物理内存）。NanoOS 所有的安装包下载、解压、子进程 <code>TMPDIR</code> 与流式缓冲全部严格落在真实磁盘 <code>&lt;data&gt;/tmp</code>，避免无谓 OOM。</p>
</details>

<details>
<summary><b>只安装纯 C 模块（6–10）会怎样？</b></summary>
<p>脚本会自动跳过或删除 <code>nano-full</code> Go 引擎，整机磁盘上只保留一个 <b>110 KiB</b> 的静态 C 微核，待机容器内存稳定在 <b>1 MiB 以内</b>。以后需要 Go 模块随时敲 <code>nos menu</code> 追加即可。</p>
</details>

<details>
<summary><b>如何升级或彻底卸载？</b></summary>
<p>升级直接运行 <b><code>nos update</code></b>（保留配置、密码与全部数据）。卸载运行 <b><code>nos menu</code> → <code>11</code> → <code>0</code></b>，可选择保留数据或彻底清除。</p>
</details>

<br />

## 🛠 本地构建与一键 SSH 部署

<details>
<summary><b>展开查看源码构建步骤</b></summary>

<br />

需要 **Go 1.26+**（零第三方 Go 模块）与 **Zig 0.13+**（用于交叉静态编译 musl C 微核）。

```sh
# 运行全部单元测试及 6 个子面板构建变体
go test -count=1 ./...

# 打包双架构 (linux/amd64 + linux/arm64) 2 文件 Release 到 build/dist/
make release

# 1 条命令通过 SSH 部署到任意 Debian / Ubuntu / Alpine 服务器（无需 GitHub）
go run scripts/deploy.go --ssh root@your-server --port 80
```

</details>

<br />

## 📌 全部指令速查

装完后随时输入 **`nos`** 打开主菜单，或在任意位置直接敲单条快捷指令：

```text
==================================================
  NanoOS 控制台 (运行中 · 0.90/64 MiB · alpine)
==================================================
  0. 检测更新    检查 GitHub 最新版本并无损升级
  1. 下载        进入模块下载 / 安装菜单 (0-11)
  2. 卸载        进入功能移除 / 面板卸载菜单
  3. 基础信息    查看 IP、域名、端口、密码与模块
  4. 修改信息    修改端口、密码、域名与闲置时间
  5. 启动/重启   拉起或重启 NanoOS 面板服务
  6. 停止面板    停止服务释放内存
  7. 运行日志    查看最近 40 行运行日志
  8. 体检优化    一键回收冷页缓存并检查 OOM/磁盘

  提示: 输入 /help 查看全部指令（直接回车退出）
```

| 指令 | 说明 |
| :--- | :--- |
| `nos` | 打开 `0–8` 交互式主菜单 |
| `nos /help` | 查看全部可用指令与参数说明 |
| `nos update` | 检测 GitHub Releases 最新版本并无损升级 |
| `nos menu` | 直接进入 `0–11` 模块下载 / 安装 / 删除菜单 |
| `nos info` | 查看基础信息（IP / 域名 / 端口 / 密码状态 / 已装模块） |
| `nos up` | 一键拉起 / 启动面板并打印访问地址 |
| `nos stop` | 停止面板服务 |
| `nos restart` | 重启面板服务 |
| `nos port 8080` | 修改监听端口并自动重启生效 |
| `nos mem 128` | 自定义内存上限（纯 C 最低 `8M`，含 Go 最低 `32M`；systemd 实时生效） |
| `nos passwd` | 重置管理员密码 |
| `nos log` | 查看最近 40 行 `/var/log/nano.log` |
| `nos doctor` | 一键 `memory.reclaim` 回收冷页缓存并检查 OOM 与磁盘 |
| `nos uninstall` | 卸载 NanoOS（加 `--purge` 一并清除数据与配置） |

---

<div align="center">

<p>如果这个 110 KiB 的小玩具对你的 64 MiB 小鸡有帮助，欢迎点一个 <b>Star ⭐</b></p>

<p>
  <a href="https://github.com/bi-box/nano-os/releases">Releases</a> &nbsp;·&nbsp;
  <a href="https://github.com/bi-box/nano-os/issues">Issues</a> &nbsp;·&nbsp;
  <a href="LICENSE">MIT License</a>
</p>

<sub>Copyright © 2026 NanoOS · Zero third-party Go dependencies</sub>

</div>
