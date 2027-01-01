<p align="center">
  <img src="assets/banner.jpg" alt="NanoOS — The 100 KB Personal Cloud" width="100%" />
</p>

<p align="center">
  <a href="https://github.com/bi-box/nano-os/releases"><img src="https://img.shields.io/github/v/release/bi-box/nano-os?style=flat-square&color=2563EB&labelColor=09090b&label=RELEASE" alt="Release" /></a>
  <a href="https://github.com/bi-box/nano-os/actions"><img src="https://img.shields.io/github/actions/workflow/status/bi-box/nano-os/ci.yml?style=flat-square&color=2563EB&labelColor=09090b&label=BUILD" alt="Build" /></a>
  <img src="https://img.shields.io/badge/CORE-100%20KB-2563EB?style=flat-square&labelColor=09090b" alt="Core size" />
  <img src="https://img.shields.io/badge/RAM-%3C%201%20MiB-2563EB?style=flat-square&labelColor=09090b" alt="Idle RAM" />
  <img src="https://img.shields.io/badge/GO%20DEPS-0-2563EB?style=flat-square&labelColor=09090b" alt="Zero Go deps" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/LICENSE-GPLv3-2563EB?style=flat-square&labelColor=09090b" alt="License" /></a>
</p>

<p align="center">
  <a href="README.md">简体中文</a> &nbsp;·&nbsp; <b>English</b>
</p>

<p align="center">
  100 KB Static musl C Core · &lt; 1 MiB Idle RAM · Zero Go Dependencies · Full Bilingual (EN / 中文)<br />
  Linux / Windows / Android · No Docker / Python / Node / FFmpeg
</p>

<p align="center">
  <sub>
    <a href="#quick-start">Quick Start</a>
    &nbsp;·&nbsp;
    <a href="#demos">Demos</a>
    &nbsp;·&nbsp;
    <a href="#architecture">Architecture</a>
    &nbsp;·&nbsp;
    <a href="#benchmarks">Benchmarks</a>
    &nbsp;·&nbsp;
    <a href="#faq">FAQ</a>
  </sub>
</p>

## Quick Start

**Linux** (Debian / Ubuntu / Alpine, amd64 & arm64)

```sh
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh
```

**Windows** (Windows 10 / 11 / Server, no admin privileges required)

```powershell
irm https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.ps1 | iex
```

**Android** (no root required)

Install **`NanoOS-android-arm64.apk`** from [Releases](https://github.com/bi-box/nano-os/releases/latest), or run inside Termux:

```sh
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install-android.sh | sh
```

<details>
<summary>Advanced Deployment · Unattended / Select Modules / Mirror / Docker / Build from Source</summary>

<br />

```sh
# Unattended full install with custom port and initial admin password
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- -y --port 8080 --password 'YourStrongPassword'

# Install only selected modules (1=Media, 6=System Monitor, 7=Zero-Copy Files)
curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | \
  sh -s -- --modules 1,6,7

# Switch system-wide language (syncs Web UI, C Core, Go API, CLI, Bot, status page)
nano lang en

# Run with Docker
docker build -t nanoos:latest .
docker run -d --name nanoos -p 8080:80 -v nanoos-data:/opt/nano/data -e NANO_LANG=en nanoos:latest

# Build from source (Go 1.26+ & Zig 0.13+, zero third-party Go modules)
make release
```

</details>

## Demos

<p align="center">
  <img src="assets/ui-preview.svg" alt="NanoOS Console" width="100%" />
  <br />
  <sub>Minimalist Launchpad · Light &amp; Dark Themes · One-Click EN / 中文 · <kbd>⌘K</kbd> Command Palette</sub>
</p>

<p align="center">
  <img src="assets/media-demo.svg" alt="Media engine demo" width="48%" />
  <img src="assets/monitor-demo.svg" alt="System monitor demo" width="48%" />
  <br />
  <sub>Media Engine · Live fMP4 Mux / WebDAV Push · System Monitor · cgroup Breakdown / Zero OOM</sub>
</p>

<details>
<summary>Full Feature Matrix</summary>

<br />

<table>
  <thead>
    <tr>
      <th>Layer</th>
      <th align="center">#</th>
      <th>Module</th>
      <th>Capabilities</th>
    </tr>
  </thead>
  <tbody>
    <tr>
      <td rowspan="5" valign="top"><b>Always-On C</b></td>
      <td align="center"><code>6</code></td>
      <td>System Monitor</td>
      <td>CPU / memory charts, cgroup breakdown, <code>/proc</code> process manager, logs</td>
    </tr>
    <tr>
      <td align="center"><code>7</code></td>
      <td>Zero-Copy Files</td>
      <td><code>sendfile()</code> downloads, streaming uploads, online code editor</td>
    </tr>
    <tr>
      <td align="center"><code>8</code></td>
      <td>Fast Terminal</td>
      <td>Millisecond sandboxed shell with process-group isolation and timeouts</td>
    </tr>
    <tr>
      <td align="center"><code>9</code></td>
      <td>Shortlinks &amp; Blog</td>
      <td>24×7 shortlinks, zero-Go static Markdown blog, public status page</td>
    </tr>
    <tr>
      <td align="center"><code>10</code></td>
      <td>Network &amp; Tools</td>
      <td>Non-blocking TCP / DNS probes, Base64 / URL / JWT / SHA-256 / password gen</td>
    </tr>
    <tr>
      <td rowspan="5" valign="top"><b>On-Demand Go</b></td>
      <td align="center"><code>1</code></td>
      <td>Media Downloader</td>
      <td>Bilibili / YouTube 4K / Douyin / Instagram / X / HLS live muxing &amp; cloud push</td>
    </tr>
    <tr>
      <td align="center"><code>2</code></td>
      <td>Scheduled Tasks</td>
      <td>5/6-field Cron, env vars, GitHub/ZIP repo sync, sandbox memory watchdog</td>
    </tr>
    <tr>
      <td align="center"><code>3</code></td>
      <td>Password Vault</td>
      <td>AES-256-GCM encrypted vault, 2FA TOTP, burn-after-read encrypted pastes</td>
    </tr>
    <tr>
      <td align="center"><code>4</code></td>
      <td>Ops &amp; Network</td>
      <td>Uptime / TLS monitor, DDNS, diagnostics / speedtest, S3 E2E backup, <code>rtun</code> tunnel</td>
    </tr>
    <tr>
      <td align="center"><code>5</code></td>
      <td>Studio &amp; Plugins</td>
      <td>RSS reader, low-RAM image optimizer, webhooks, sandbox plugins, Telegram Bot</td>
    </tr>
  </tbody>
</table>

</details>

## Architecture

Traditional stack: panel + cron runner + password vault + downloader + reverse proxy — easily 400+ MB of Docker images and runtimes.

NanoOS runs an always-on ~100 KB static musl C core with no GC and no runtime. The Go engine starts on demand via in-place `execve()` under the same PID, inheriting the listening socket through `NANO_LISTEN_FD`, and automatically returns to the C core after idle timeout — zero dropped connections.

<p align="center">
  <img src="assets/architecture.svg" alt="NanoOS Dual-Core Architecture" width="100%" />
  <br />
  <sub>Same-PID <code>execve()</code> Switching · <code>NANO_LISTEN_FD</code> Socket Inheritance · Zero Downtime</sub>
</p>

## Benchmarks

<p align="center">
  <img src="assets/compare.svg" alt="NanoOS vs Docker footprint comparison" width="100%" />
</p>

<details>
<summary>CLI Cheat Sheet</summary>

<br />

After installing on Linux, run **`nos`** from any directory to open the interactive console (or pass commands directly):

| Command | Description |
| :--- | :--- |
| `nos` | Open the interactive `0–8` console (accepts direct subcommands) |
| `nos /help` | Show all available commands and flags |
| `nos update` | Check GitHub Releases and upgrade in place without losing data |
| `nos menu` | Open the `0–11` module installer / uninstaller menu |
| `nos info` | Show IP, domain, port, password status, installed modules, and memory |
| `nos up` / `stop` / `restart` | Start / stop / restart the NanoOS service |
| `nos port 8080` | Change the listening port and restart automatically |
| `nos mem 128` | Set custom memory cap (min `8M` for C-only, `32M` with Go modules) |
| `nos passwd` | Reset administrator password |
| `nos log` | View the latest 40 lines of service logs |
| `nos doctor` | Reclaim cold page cache and inspect OOM / disk health |
| `nos uninstall` | Uninstall NanoOS (add `--purge` to remove data as well) |
| `nano lang en` / `zh` / `auto` | Switch system-wide language for Web UI, server API, CLI, Bot, and status page |

</details>

## FAQ

<details>
<summary><b>Why is the control command named <code>nos</code> instead of <code>nano</code>?</b></summary>
<p>To avoid colliding with the system's built-in <code>nano</code> text editor, Linux deployments use the 3-letter command <code>nos</code> (<b>N</b>ano<b>OS</b>).</p>
</details>

<details>
<summary><b>What happens if I install only the pure-C modules (6–10)?</b></summary>
<p>The installer automatically skips or removes <code>nano-full</code>, leaving just the ~100 KB C core on disk. Whenever you need heavier Go features later, run <code>nos menu</code> to add them.</p>
</details>

<details>
<summary><b>How do I switch between English and Chinese?</b></summary>
<p>Click the <b>EN / 中文</b> toggle on the login screen, sidebar, mobile top bar, <kbd>⌘K</kbd> command palette, or set <b>Tools &amp; Settings → System Language</b>. You can also run <code>nano lang en</code> in CLI or <code>/lang en</code> in Telegram Bot. Android follows your phone's system locale automatically and stays synced with the Web UI.</p>
</details>

<details>
<summary><b>How do I upgrade, limit memory, or uninstall cleanly?</b></summary>
<p>Run <code>nos update</code> to upgrade in place (keeps all config &amp; data), <code>nos mem 128</code> to adjust the memory limit, or <code>nos uninstall</code> (with <code>--purge</code> to wipe data).</p>
</details>

---

<p align="center"><sub><a href="https://github.com/bi-box/nano-os/releases">Releases</a> &nbsp;·&nbsp; <a href="https://github.com/bi-box/nano-os/issues">Issues</a> &nbsp;·&nbsp; <a href="LICENSE">GPL-3.0 License</a></sub></p>
