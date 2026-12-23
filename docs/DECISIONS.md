# 决策记录（ADR）

## ADR-001：选用 Go 1.26 纯标准库而非 Rust / C / Python
- 日期：2026-12-23
- 背景：目标机 64MB RAM / 1GB 盘 / Alpine musl；开发机 Windows，预装 Go 1.26.7，无 rustc/cargo、无 zig、无 Docker/WSL、无 gcc。
- 决策：Go + 100% 标准库 + `CGO_ENABLED=0`。
- 理由：
  - 交叉编译开箱即用（`GOOS=linux GOARCH=amd64`），2 秒级产出静态 ELF，无 musl C linker / ring 编译障碍。
  - `net/http`（含 TLS/HTTP2/Range/ServeContent）、`crypto/tls`、`archive/zip`、`embed`、`time/tzdata` 全部内置，功能多而二进制不膨胀。
  - 对比 Rust：纯 Rust TLS 没有成熟零 C 依赖的 HTTP/2 全家桶（ring/aws-lc-rs 都要 C 编译器）；虽然 Rust musl RSS 极限更低 2-3MB，但工具生态与交付速度在本环境下 Go 完胜。
  - 对比 Python/Node：运行时本身就 30MB+ RSS、几十 MB 磁盘，违背根本约束。

## ADR-002：不用 SQLite，用原子 JSON 快照 + 独立限额日志文件
- 理由：避免 `modernc.org/sqlite` 体积/RSS 开销与 `cgo sqlite3` 交叉编译问题。面板元数据量（几百任务、几百环境变量）序列化 JSON < 200KB，`tmp + fsync + rename` 原子替换 3ms 内完成且断电不损坏。日志写文件流，永不把大文本塞进内存结构体。

## ADR-003：不用嵌套 Podman / 虚拟机 / chroot 隔离
- 实测容器内无 `podman`、无 `/dev/fuse`、无 `CAP_SYS_ADMIN`（Seccomp=2），cgroup 根目录不能启用 `subtree_control`（`memory.max` 写入 Permission denied），且 `/tmp` 是共享 cgroup 内存的 tmpfs。
- 决策：隔离用 Linux 原生轻量手段组合：`Setpgid` 进程组 + `Pdeathsig` + `RLIMIT_*` + `/proc` RSS 看门狗 + 环境变量最小授权（`inherit_env` / `env_allow`）。

## ADR-004：视频下载以“实时流式转发 + 纯 Go fMP4 实时合并”为第一公民，落盘为辅
- 实测 YouTube googlevideo 签名 URL 绑定出口 IP（用户家庭 IP 直接下载会 403），且服务器只有 1GB 磁盘。
- 实时流式经过小鸡（26MB/s 带宽）→ 用户浏览器，既绕开 IP 绑定、Referer 防盗链和 CORS，又完全不占服务器磁盘。
- 后台落盘下载走子进程任务，带断点续传、磁盘最低水位保护与 RLIMIT_FSIZE。

## ADR-005：视频解析不走 Python yt-dlp 全家桶，原生实现 extractor
- yt-dlp 需要 Python 运行时 + 每次拉取整个 youtube extractor 包，单次运行 RSS 常达 40–80MB。
- 实测 `ANDROID_VR 1.60.19` 直接返回免 JS 解密的明文 URL，B站 WBI 签名仅 MD5 + 字符重排即可在 Go 中几十行实现。
- 风险：平台接口随时间变动。缓解：解析器独立模块化、支持用户自配 Cookie / PO Token / UA、保留多客户端 fallback、提供 Web 诊断日志与回归测试命令 `nano dl <url> --info`。
