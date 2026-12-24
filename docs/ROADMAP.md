# 路线图与多会话 Backlog — 纳米工程

目标：用单个 ~6–10MB 的静态二进制（以及按需的子进程/脚本生态），在 1C64M 机器上覆盖传统需要几百 MB 甚至几 GB 内存的工具栈。

## 阶段规划

### ✅ M0 — 极限环境勘察与立项（已完成，2026-12-23）
- 实测容器真实边界：Podman 内嵌 Alpine 3.24、OpenRC、cgroup2 64MiB 硬顶、无 CAP_SYS_ADMIN/RESOURCE、`/tmp` tmpfs 陷阱、无嵌套 cgroup memory 委派。
- 找到真实入口 `ssh root@2602:fdb7:0:aa3::2c -p 42821`，打通密钥 + SOCKS5 ProxyCommand。
- 实测 YouTube `ANDROID_VR 1.60.19` 明文直链 ~26MB/s、B站 WBI + 未登录 720p ~6–10MB/s。
- 锁定 Go 纯标准库技术栈。

### ✅ M1 — 纳米核心面板（青龙-lite）+ 视频流引擎 v1（已完成真机回归：沙箱 12/12、媒体 e2e 7/7）
- 原子 JSON 存储、5/6 位 Cron + `@every`、并发队列（默认 1）、进程组隔离沙箱（RSS 看门狗 + RLIMIT_FSIZE/CPU/NOFILE + Pdeathsig + TMPDIR 重定向）。
- REST API + 内嵌 Web SPA：仪表盘、定时任务 CRUD/手动跑/停止、实时日志、环境变量（支持遮罩/单任务授权）、脚本文件在线编辑、订阅拉库（GitHub zip 流式落盘解压 + Zip Slip 防护）、备份/恢复。
- 安全：PBKDF2-HMAC-SHA256 密码哈希、HMAC 会话 Cookie、登录限流、Origin/CSRF 校验、安全响应头。
- 下载引擎 v1：B站（b23 解析、WBI、SESSDATA 支持、DASH/单文件）+ YouTube（ANDROID_VR 明文 URL、144p–1080p、Cookie 透传）+ 通用 HTTP 直链；实时 fMP4 双流合并边下边播到浏览器（不占盘）+ 后台落盘下载任务（断点续传、磁盘水位保护）；内置 tg/企微/钉钉通知。
- 原生小工具首批：Cloudflare 上下行测速、HTTP/TCP/TLS 证书到期探测、DNS 查询。
- OpenRC 托管开机自启，实测体积、RSS、cgroup 内存曲线并记录 `docs/BENCHMARKS.md`。
- **超额提前交付的自愈与无 IPv6 访问能力**（源于实测脏页 OOM 复盘）：
  - `memguard` 用户态 `memory.high`（SIGSTOP/sync/SIGCONT/Kill 分层节流）+ 单测
  - `sshd` 自愈守护 + OpenRC `respawn_max=0` 无限重试
  - 公网 HTTPS 隧道管理器（`srv.us` 推荐 / `localhost.run` 备用 / 自有 VPS SSH `-R`）+ 网页终端（无需 SSH/IPv6 自救）
  - 视频引擎加固：B站海外 CDN 只认闭区间 Range → `mp4.RangeReader` 自动 4MiB 闭区间顺序拉流并回退普通 GET；修复 `mvhd` 时长误用媒体 timescale 导致 16 倍偏差；`SaveToFile` 流中断自动 Range 续传重试（最多 5 次退避）。
  - 状态：本地 `go vet`（Windows/Linux）与全部 `go test` 通过；真机 `smoke_remote.py` **12/12 PASS**（`memory.events` 内核 oom_kill 增量 0）、`e2e_media_test.py` **7/7 PASS**；`srv.us` 公网 HTTPS 隧道实测 IPv4 可访问、重启自动恢复、跨源 POST 返回 403。

### 📋 M2 — 稳定性、分发与下载体验进阶（下一个会话优先）
- YouTube 抗风控与签名兜底：
  - [x] 多客户端自动回退矩阵（2026-12-24 实测：`ANDROID_VR` 1.60.19/1.61.22/1.62.20/1.63.10 共 6 档可用，1.64+ 媒体 403、ANDROID/IOS `FAILED_PRECONDITION`；探针 `scripts/dev/yt_probe.sh`，见 BENCHMARKS §11.3）。
  - `n` 参数限速检测（监控前 5s 吞吐量，若低于阈值告警）+ 纯 Go 微型 `n` 变换器（从 `base.js` 定位 `n` 函数，用小 DSL 解释器执行字符串置换而非内嵌完整 JS 引擎；避免 goja 的 10MB+ 堆）。
  - [ ] 支持用户填 PO Token / visitorData 解锁更高清晰度与受限视频（已有 Cookie/PO Token 字段透传，待补 visitorData 与测试）。
- [x] fMP4 实时合并器热路径零分配重写（2026-12-24：字节级 box 扫描/改写 + 每轨复用缓冲；40 段 2 轨基准 4276→419 allocs/op（-90.2%）、堆分配 541,650→370,534 B/op（-31.6%），真机 e2e 7/7；见 BENCHMARKS §20）。
- Web 流播放器内嵌预览（浏览器直接播合并流）、HLS/m3u8 直播流录制与切片任务。
- 下载增强：[x] 分块并发 Range 下载器（2026-12-25 已完成：`internal/mp4/chunked.go` + `internal/dl/chunked_dl.go`，1 MiB 闭区间 × 默认 4 线程（`NANO_DL_WORKERS` 可调 1–8）、32 KiB 流式 `WriteAt` 常驻内存与文件大小无关、200/429 快速降级回顺序路径；目标机 B站 720P 单文件 5.19 → 12.48 MB/s 中位数（+2.4×），二进制 +28 KiB，见 BENCHMARKS §32）；[x] 断点续传校验（2026-12-25 已完成：分块下载 72 字节位图状态 + 64 KiB 内容指纹跨签名 URL 续传、中断保留进度、远端变化自动丢弃旧进度，顺序路径 206 `Content-Range` 偏移校验与 416 自动重启；真机 12/19 块续传 sha256 一致、跳过 63% 流量，见 BENCHMARKS §33）；[ ] WebDAV/SFTP/本地目录挂载上传（下载完自动推走再删本地文件——**解决 1GB 硬盘看 4K 的终极方案：边下边传 rclone 式搬运，缓冲区 2MB 封顶**）。
- 存储优化：`state.json` 增量 WAL 或 SQLite 取舍重评（仅当任务数 > 2000 时）。

### 🌱 M3 — “无数个牛到炸的小工具”候选池（按价值/内存比排序，每个做成 `nano <tool>` + 面板一键入口）
1. **✅ 文件闪传 / 临时分享 `drop`（已实现，见 BENCHMARKS §21）**（替代 transfer.sh / 文件快递柜）：浏览器拖拽上传 → 落盘配额检查 → 生成一次性/限时下载链接；支持从 URL 拉取后分享。预估 RSS 增量 < 2MB。
2. **✅ 动态域名 DDNS `ddns`（已实现，2026-12-24，见 BENCHMARKS §24）**：支持 Cloudflare / 阿里云 DNS API，公网 IPv6/IPv4 变动自动改 AAAA/A 记录；IP 稳定零写盘、凭据 0600 脱敏、`nano ddns --ip/--once` + 面板卡片。预估 RSS < 1MB。
3. **✅ 超轻 Uptime Kuma 替代 `monitor`（已实现，2026-12-24，见 BENCHMARKS §23）**：HTTP/TCP：HTTP/TCP/Ping(ICMP 不可用时 TCP)/TLS 证书到期巡检 + 状态页公开页 + 异常 Webhook/TG 告警 + 连续失败防抖。预估 RSS 增量 < 2MB。
4. **批量图片压缩/缩略图 `img`**（纯 Go `image/jpeg` + `image/png`，WebP 需无 CGO 编码方案评估）：证件照改尺寸、HEIC/相机大图压缩（限制并发 1、解码像素上限防内存爆）。注意：大图解码需严格 `RLIMIT` 子进程化。
5. **Markdown → 静态站点 / 文档生成器 `site`**（纯 Go Markdown 子集渲染 + 模板，替代 Hugo/Node）：博客一键发布到内置静态目录。
6. **✅ RSS/订阅聚合阅读器 `rss`（已实现，2026-12-25，见 BENCHMARKS §35）**：`internal/rss` 流式 `xml.Decoder` 解析 RSS 2.0 / Atom / RDF（2 MiB 文档硬限、8 KiB 字段、200 条/次、`StripHTML` 边扫边转纯文本防终端转义注入），条件 GET 304、稳定条目 ID 去重+保留已读、`<data>/rss.json` 0600 原子写（64 源 / 每源 100 条 / 全局 800 条）、`nano rss add|list|fetch|items|read|rm|digest`（纯文本摘要可直接推 Telegram）；零常驻协程/零后台内存，二进制 +160 KiB，真机 6 源 139 条 1.10s 抓完。
7. **✅ 密码库 / TOTP 动态口令保险柜 `vault`（已实现，2026-12-24，见 BENCHMARKS §27）**：纯标准库 AES-256-GCM + `crypto/pbkdf2`（PBKDF2-HMAC-SHA256 10 万轮），`data/vault.json` 0600 原子写、落盘零明文、主密码密钥只驻内存且锁定即清零、面板闲置 10 分钟自动锁，支持 `otpauth://` 解析、`nano vault` CLI 与面板卡片。二进制增量 +100 KiB，常驻协程仅 1 个分钟级看门。
8. **短链接 + 访问统计 `s`**：带过期、密码、点击统计（内存环形计数 + 定期刷盘）。
9. **Git 轻量同步器（无 git 二进制）**：直接调 GitHub/GitLab tarball API（已实现基础）+ 增量 diff 对比，替代 git pull（git 在 64MB 上 clone 大库会 OOM）。
10. **✅ 定时备份到对象存储（S3 兼容 PUT，含 AES-256-GCM 端到端加密，BENCHMARKS §22）**：纯标准库手写 AWS SigV4 签名（`crypto/hmac`/`sha256` ~40 行），把面板配置/脚本目录加密打包流式传到 Cloudflare R2 / Backblaze B2（`PutObject` 流式 Body 无需落临时盘）。**极推荐优先做，用户感知极强**。
11. **✅ 纯 Go 反向隧道 `rtun`（已实现，2026-12-25，见 BENCHMARKS §36）**：单二进制服务端 + 客户端，NR1 协议（HMAC-SHA256 双向挑战应答 + 令牌/随机数派生 AES-256-GCM 全帧加密 + 16 KiB 帧多路复用 + 128 KiB/流信用窗口 + FIN 半关闭 + 32 并发流上限），服务端新客户端原子替换旧连接、客户端 1s→30s 指数退避重连；`nano rtun keygen|server|client`，令牌存 `<data>/rtun.key` 0600 且绝不经命令行传参。真机 1 MiB 回显 90 MB/s、100/100 请求 200、空闲 RSS 7.4–7.9 MB、二进制仅 +104 KiB（替代 frpc ~15MB RSS / ssh -R）。
12. **✅ 网络诊断箱 `diag`（已实现，2026-12-24，见 BENCHMARKS §30）**：纯 Go 标准库 TCP 逐跳 TTL 追踪（`Dialer.Control` 设 `IP_TTL`/`IPV6_UNICAST_HOPS`，无需 `CAP_NET_RAW`、不读 ICMP 中间跳 IP，靠握手成功/RST 判定到达）、主机×端口连通矩阵（8 并发上限）、TCP/43 WHOIS 域名到期查询（IANA/内置 TLD 表 + 注册商跳转）；`nano diag <trace|ports|whois>` + 面板「网络诊断箱」卡片，零后台协程、零磁盘写。
13. **✅ Telegram Bot 控制端（已内置进面板，2026-12-24 实现）**：`internal/tgbot` + `nano` 守护进程内置 long polling（无需 `nano bot` 单独进程、零公网回调、不占 80 端口）。支持 `/status` `/tasks` `/runs` `/run` `/stop` `/dl` `/save` `/help`；严格 `chat_id` 白名单鉴权（陌生人一律静默忽略，仅 `/id` 回显其自身 Chat ID 便于首次配置）；启动 `offset=-1` 跳过积压防重启重放；token 存 `data/tgbot.json`(0600) 打码显示，面板支持一键测试连接并发送测试消息。

## 开源化清单（冲向 GitHub Star 的硬指标）
- [x] MIT License、`go.mod` 零依赖、`go vet` / 单元测试覆盖核心包
- [ ] GitHub Actions CI（`go vet` + `go test -race ./...` + 多架构静态编译 `linux/amd64`、`linux/arm64` 附 sha256）
- [ ] 每次 Release 附实测内存/体积对比表（对比 Qinglong 官方镜像、yt-dlp+ffmpeg、Vaultwarden/Uptime-Kuma 等）
- [ ] `curl ... | sh` 一键安装脚本（自动检测 Alpine/OpenRC、Debian/systemd、OpenWrt/procd、内存限制，安全生成初始密码）
- [ ] 英文 README + 演示 GIF + Docker 极小镜像（`FROM scratch` + `nano` 单文件，< 10MB，拉满传播力）
- [ ] 插件生态：不必上 WASM 运行时（wasmtime 本身 20MB+），采用 **`nano` CLI 契约的外部子进程插件 + JSON manifest**（任何语言写的可执行文件都能成为面板工具，且享受统一沙箱）
