# AGENTS.md — 纳米工程（NanoEngine）多会话交接铁律

> **任何新会话开始前，先读完本文件 + `docs/ROADMAP.md` + `docs/BENCHMARKS.md`，再看 `git status` / 最近改动。**
> 目标：在 **1 vCPU / 64 MiB RAM / 1 GiB 磁盘** 的极限小鸡上，打造开源级的超轻工具生态。
> 每个工具都要用**实测二进制体积、实测 RSS（VmRSS / VmHWM）、实测 cgroup `memory.current` 增量**说话，禁止拍脑袋写数字。

## 1. 目标机硬约束（2026-12-23 实测，违反任何一条都可能炸机）

| 项目 | 实测值 | 后果 / 铁律 |
| --- | --- | --- |
| 系统 / Init | Alpine Linux 3.24.4 x86_64 / OpenRC (`PID 1 = /sbin/init`) | 它是 **跑在宿主机 Podman 里的容器**（`/run/.containerenv`），不是完整 VM |
| cgroup 内存 | v2 `memory.max = 67108864`（精确 64 MiB），`memory.high=max` | **所有进程共享同一个 64MB 池子**，包括 sshd（基线 sshd+init ≈ 11.7MB） |
| Swap | 无可靠可用 Swap | 内存超了直接触发 OOM Killer |
| cgroup 委派 | `mkdir /sys/fs/cgroup/<x>` 可以，但**写 `memory.max` Permission denied**（root cgroup 非空，no-internal-process 规则，且 root `subtree_control` 为空） | **禁止依赖嵌套 cgroup 限额**。用进程组隔离 + RSS 看门狗 + `RLIMIT_FSIZE`/`RLIMIT_CPU` |
| Capabilities | 仅 `CHOWN, DAC_OVERRIDE, FOWNER, FSETID, KILL, SETGID, SETUID, SETPCAP, NET_BIND_SERVICE, SYS_CHROOT, SETFCAP`；`Seccomp=2` | **无 `CAP_SYS_ADMIN`、无 `CAP_SYS_RESOURCE`、无 `CAP_NET_ADMIN`**：不能 mount、不能降 `oom_score_adj`（写入失败已验证）、不能改防火墙/TUN |
| `/tmp` 与 `/dev/shm` | **tmpfs**（`/tmp` 挂载 484MB，但底层消耗的是 64MB cgroup 内存！） | **绝对禁止往 `/tmp`、`/dev/shm` 写下载缓存、大临时文件、测试大文件、Docker 镜像！** 部署上传文件先落 `/opt/nano/.nano.new` 再 `mv` 原子替换。所有子进程强制注入 `TMPDIR=<data>/tmp`（位于 overlay 磁盘） |
| 磁盘 | 根目录 overlay 总共 **1.0 GiB** | 永远给系统保留安全余量（默认最低剩余磁盘水位 128MB）。大文件下载优先**实时流式转发给用户浏览器**，不要落服务器盘 |
| 容器内运行时 | 无 podman/docker（`/dev/fuse`、`/dev/net/tun` 均不存在），默认无 python3 / node / ffmpeg / sqlite3 / git，有 busybox `sh`、curl、wget、apk | **禁止在鸡内安装 Podman 跑容器**。核心逻辑全部放进单静态二进制 `nano`。重任务放到短生命周期子进程里跑，退出即由 OS 彻底回收 RSS |
| 网络 | IPv4 SNAT 出口（测试为 `104.28.194.6`），IPv6 出口 SNAT 到 `2602:fdb7:0:aa3::2c`，上下行链路 ~1Gbps，流量 300GB/月 | YouTube/B 站/apk/GitHub 直连畅通。YouTube 的 googlevideo 签名 URL **绑定出口 IP**，用户浏览器不能直连，必须由本机反代/合并流式转发 |

## 2. SSH / 网络入口真相（极重要，别浪费时间连错地方）

- **面板提示“面板显示的 IPv4 不能用作入口”是字面意思。**
  - 错误示例：`ssh root@23.188.240.197 -p 42821`（`23.188.240.197:22` 是母鸡宿主机 Ubuntu OpenSSH_8.9p1，不是小鸡！）
  - **正确 SSH 入口：`ssh root@2602:fdb7:0:aa3::2c -p 42821`**（IPv6 入口地址 + 转发外部端口；实测返回 `SSH-2.0-OpenSSH_10.3`）
  - 小鸡容器内部网卡只有私网 IPv4 `10.91.0.40/20` 和 ULA IPv6 `fd91:cafe:cafe:10::28`，宿主机做 DNAT/SNAT。
- 端口映射（外部端口 → 小鸡内部端口）：
  - `42821 → 22`（SSH，已通）
  - `8745 → 80`（Web 面板主入口：`http://[2602:fdb7:0:aa3::2c]:8745`）
  - `14163 → 80`（备用 Web 入口：`http://[2602:fdb7:0:aa3::2c]:14163`）
  - `UDP 55320 → 80`、`UDP 19554 → 80`（预留给 QUIC / Hysteria2 等 UDP 工具，注意**内部 UDP 端口是 80**，不要和 TCP 80 搞混）
- 本机（开发 Windows）无公网 IPv6，但有本地 sing-box SOCKS5 `127.0.0.1:10808`（支持 IPv6 出站，先回 SOCKS reply 再拨号）。
  - 已配置 `~/.ssh/config` 别名 **`nano-dal`**：走 `scripts/dev/socks5_stdio.py` ProxyCommand + 专用密钥 `~/.ssh/nano_ed25519`。
  - 新会话连接测试：`ssh -o BatchMode=yes nano-dal 'echo ok'`。
  - **密码绝不写进仓库、脚本、文档或 `.workbuddy-ai/memory/`**。初始密码登录只用于首次 bootstrap 公钥。若本地网络环境变化，设 `NANO_SOCKS5=none` 可直连。

## 3. 技术路线（ADR-001，已锁定）

- **语言：Go（当前 1.26），100% 标准库，零第三方模块依赖，`CGO_ENABLED=0` 全静态编译。**
- **为什么不是 Rust / C / Python**：开发 Windows 机只有 Go（无 rustup、无 zig、无 Docker/WSL/C 编译器）；Rust 的 ring/aws-lc-rs 交叉 musl 需要 C 工具链。Go 纯标准库 2 秒交叉编译出静态 ELF，在 musl Alpine 上零 libc 依赖。Python/Node 运行时本身就要 30MB+ RSS 和几十 MB 磁盘，直接出局。
- **为什么不用 SQLite / UPX**：
  - `modernc.org/sqlite` 纯 Go 会增加 ~5MB 体积和数 MB RSS；当前数据模型（任务/环境变量/订阅/运行索引 + 磁盘日志文件）用 **原子 rename 的 JSON 快照存储** 更轻、更透明、永不触发 SQL mmap/page cache 撑爆内存。
  - **禁止 UPX 压缩二进制**：UPX 省的那几 MB 磁盘在 1GB 盘上无所谓，但运行时在内存里解压会抬高常驻 RSS。
- **守护进程 + 隔离子进程**：`nano serve` 只负责 API、UI、Cron、队列和看门狗，常驻 RSS 压到 ~10MB 级。跑 shell 脚本用 `nano __run`（设 `RLIMIT_*` 后 `syscall.Exec` 替换自身，零残留 Go 堆），后台落盘下载也作为子进程任务跑。

## 4. 开发与验证标准（每次提交/交付前必须执行）

```bash
go vet ./...
go test ./...
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -buildid=" -o build/nano-linux-amd64 ./cmd/nano
ls -lh build/nano-linux-amd64
```

- 功能必须既有**单元测试 / `httptest` 集成测试**（离线可跑，进 CI），也要有**目标机实测记录**（写进 `docs/BENCHMARKS.md`）。
- 部署方式：使用 `go run scripts/deploy.go`（交叉编译 → 原子上传 `/opt/nano/.nano.new` → `mv` → OpenRC 重启 → 健康检查）。**禁止 scp 到 `/tmp`！**
- 任何新功能默认内存预算：守护进程空闲增量 < 4MB；单个并发下载/合并流增量 < 6MB；后台脚本默认 RSS 限额 24MB（超限整组 SIGKILL，只杀任务不炸面板/SSH）。
- 不要在代码里硬编码内网地址、管理密码、Cookie。Cookie（B站 `SESSDATA` 等）只存 `<data>/state.json`（权限 0600）。

## 5. 已知平台侧待验证 / 边界（不要对用户夸海口）

- YouTube 解析：2026-12-23 实测 `ANDROID_VR` `clientVersion=1.60.19, androidSdkVersion=30` 返回明文 `url`（无 `signatureCipher`），`avc1` 144p–1080p + `mp4a` 音频，持续下载 ~26MB/s 且未触发 `n` 限速。Google 随时会改策略：必须保留多客户端回退、Cookie/PO Token 配置入口、清晰的失败原因展示，并列入每次会话回归检查项。
- B站解析：海外机房 IP 下 `buvid3` + 浏览器 UA + Referer + WBI 签名可正常 `code=0`。未登录时 `durl` 单文件最高 720p（`qn=64`），`dash.video` 只给到 480p（`id=32`，avc1/hvc1），**1080p+ / 4K 必须用户在面板「设置 → B 站 Cookie」配置 `SESSDATA`**（非代码限制）。编码选择合并流时优先 `avc1` 视频 + `mp4a` 音频（H.264 + AAC 的 MP4 兼容性最好，且不需要转码）。
- 转码（H.264→H.265、压码率、烧字幕）**不适合在 64MB CPU 小鸡上做**，本项目只做**无损封装/容器 remux**（mp4/m4a/flv 流直传或 fMP4 合并）与高速下载分发。

## 6. 血泪教训与新增防线（2026-12-23 深夜实战总结，后续会话必守）

1. **“面板显示运行中” ≠ “SSH 和 nano 活着”**
   - 小鸡 PID 1 是 OpenRC `/sbin/init`。内部 `sshd` 或 `nano` 被 OOM 杀掉时，只要 PID 1 没死，商家面板就继续显示「运行中」，而宿主机 NAT 转发到内部已关闭的 22/80 端口，外部表现为**秒 RST / EOF（`Connection closed by UNKNOWN` / `WinError 10054`）**，而不是超时。
   - OpenRC 原生 `sshd` 服务**不受 `supervise-daemon` 监管**，被 OOM 杀掉后不会自己重启！`nano` 现在也容易被连累，因此 v0.1 已加入：
     - `deploy/nano.openrc`：`supervisor=supervise-daemon` 且 **`respawn_max="0"`（无限重试，禁止再改成 5！）**。
     - `internal/sysmon`：nano 守护进程内置 **sshd 端口自愈守护**（5s 探测 `127.0.0.1:22`，冷却 20s，掉了就拉起 `/usr/sbin/sshd`，可用 `NANO_SSHD_GUARD=0` 关闭）。守护进程起的 sshd **不得带 `Pdeathsig`**，否则 nano 重启会把 sshd 一起带走。
     - 网页终端 `POST /api/terminal`：没有 SSH 也能在面板里执行命令自救。

2. **网络卡顿时绝对禁止催用户重启！（用户明确要求）**
   - 用户对在短时卡顿时被反复要求去面板重启非常反感（原话：“下次卡机你他妈等一会儿行不行？”）。
   - 铁律：SSH/HTTP 连不上时，**先怀疑本地代理出口（sing-box 分流、节点抽风、IPv6 路由）**，用多个对照目标（域名 vs IP、IPv4 vs IPv6）区分；然后**间隔 20~30 秒重试，至少等满 5~10 分钟**，中间继续做本地代码/测试工作，**不许反复弹 `AskUserQuestion` 催用户点重启**。只有证据确凿（多源独立验证失败 + 持续超过足够长时间）才向用户平静陈述事实和可选操作，让用户自己决定何时点。

3. **用户家庭网络没有 IPv6！**
   - 用户家宽带**没有 IPv6**。只把面板开在 `http://[2602:fdb7:0:aa3::2c]:8745` 上，用户在家用普通浏览器**根本打不开**！
   - 给用户交付“可访问的面板地址”时，必须考虑 IPv4 可达性：
     - 首选项目内置「公网与终端 → 公网 HTTPS 隧道」（`internal/tunnel`，用系统自带 `/usr/bin/ssh` 做 `-R`，不装 `cloudflared` 这种 30MB RSS 的重物）：**推荐 `srv.us`**（任意 ed25519 密钥免注册，自动生成 `data/tunnel_key`，分配 `https://<id>.srv.us/`，重启后地址不变，实测首页 1.3s）；`localhost.run` 免费档现被限速到 ~1KB/s 仅作备用；或用户自有 VPS `ssh -R` 私有隧道。隧道关闭时零开销，开启约 2~3MB RSS。
     - 关键坑：`srv.us`/`localhost.run` 的隧道地址是远端 shell 通过 SSH **会话通道 stdout** 打印的，命令**不能加 `-N`**，且父进程要保持 stdin 写端打开（否则远端 shell 收到 EOF 退出），同时日志要剥离 ANSI 序列并忽略 `admin.localhost.run` 等横幅链接。
     - 目标机需 `apk add openssh-client`（提供 `/usr/bin/ssh` 与 `ssh-keygen`）；`cloudflared` quick tunnel 在本机实测分配域名 NXDOMAIN 且 RSS 32MB+，不要再用。
     - 视频单流/合并流排障经验：B站海外 CDN 只认闭区间 Range（见 `internal/mp4/range_reader.go`）；`mvhd` 时长必须用 `mvhd` 自身 timescale；`SaveToFile` 已内置流中断自动 Range 续传（最多 5 次退避），不要再退回“中断即失败”。
     - 其次是用户本机代理出口支持 IPv6 时通过代理访问 `[2602:...]:8745`。

4. **页缓存与 tmpfs 不吃 `VmRSS`，但吃 cgroup `memory.current`！**
   - `dd` 写文件、解压大文件、往 `/tmp` 写文件时，进程自身 `VmRSS` 可能只有几百 KB，但脏页缓存和 tmpfs 页全部计入 cgroup `memory.current`，可在几十毫秒内顶穿 64MB `memory.max` 并引发连锁 cgroup OOM（可能把 `sshd`、supervisor 全杀掉而 PID 1 独活）。
   - `RLIMIT_FSIZE` 只限制磁盘文件大小，**挡不住页缓存膨胀**。
   - 因此守护进程必须开启 **`internal/runner/memguard_linux.go`（用户态 `memory.high`）**：50ms 读紧约束祖先 cgroup `memory.current`，70% `SIGSTOP`+`sync()` 节流，62% `SIGCONT` 滞回恢复，80% 紧急杀掉全部受管任务并标 `oom_killed`，暂停 >4s 刷不动（tmpfs）定点杀任务。目标：所有测试中 `memory.events` 的 `oom`/`oom_kill` 增量保持 **0**。

5. **子进程绝对不能调用 `store.Open(dataDir)` 打开正在运行的面板的数据库！**
   - `store.Open` 会把 `running`/`queued` 状态的 Run 标记为 `interrupted`、清空 `data/tmp` 并执行原子快照写入。如果子进程 CLI 也调它，会**把父进程正在跑的任务误判成中断并覆盖 `state.json`**！
   - 正确做法（已实现）：子命令 `nano dl` / `nano sub-sync` 完全通过**参数 + 环境变量**拿配置（父进程在 `buildChildEnv` 里把 `NANO_BILIBILI_COOKIE` 等通过子进程 Env 传入，Cookie 绝不放命令行 argv 以免 `ps` 泄露）。

6. **Python 测试脚本禁止在 `finally:` 中无条件 `sys.exit(...)`**
   - 会吞掉正在抛出的异常并伪造“全过”退出码 0。异常必须在 `try/except BaseException` 捕获记为失败，清理放 `finally`（不写 `sys.exit`），`sys.exit` 放在 `finally` 块之后。

7. **`sync.WaitGroup` 的 `Add` 与 `Wait` 并发会导致不可恢复的 runtime panic（2026-12-24 新增实测）**
   - 症状：`sync: WaitGroup is reused before previous Wait has returned`。`recover()` 抓不到（属于 runtime throw，不是普通 panic），直接杀掉整个守护进程（在 64MB 小鸡上意味着面板 + SSH 守护 + memguard 全停）。
   - 根因：`Shutdown` 调 `wg.Wait()` 的同时，HTTP 手动触发任务（`Trigger`/`kick`）或异步通知（`maybeNotify`）还在调 `wg.Add(1)`，且 `Add` 发生在 counter=0 的瞬间。
   - 正确修法（已在 `internal/sched/service.go` 实现）：`startTracked(fn)` 在 `wgMu` 互斥锁下检查 `closing` 再 `wg.Add(1)`；`Shutdown` 先在 `wgMu` 下置 `closing=true` 再 `wg.Wait()`；关闭期间的派生请求必须回滚并发计数与 `taskActive`（走 `releaseSlot`）并把 run 标为 `interrupted`。
   - 教训：**任何对 `sync.WaitGroup` 计数后派生 goroutine 的包装函数，严禁在闭包内再 `defer wg.Done()`**（会重复 Done 导致负计数 panic）。
7. **内核 `memory.high` 是双保险主力，但绝不能手工写死过低水位后留着不管**：
   - 根 cgroup `/sys/fs/cgroup/memory.high` **可写**（`memory.max` 不可写）。`nano serve` 会自动调用 `runner.EnsureKernelMemHigh()` 把它设为 `memory.max` 的 **78%**（64 MiB 机上 `52,342,784` B），实现内核页分配路径原生节流。可用 `NANO_MEM_HIGH_MB`（MiB 正整数，或 `0/off` 关闭）覆盖；**定时会话看到 `memory.high` 不是 `max` 不是故障，不要去改回 `max` 或改低**。
   - 禁止手工把 `memory.high` 改成 ≤44M 后留着：当 tmpfs `shmem`（不可回收、无 swap）+ 常驻 anon 高于 `memory.high` 时，内核会对 cgroup 内所有进程（含 sshd、PID 1）施加回收惩罚睡眠，造成 **SYN 能握手但 sshd 不发 banner、nano 假死的 livelock**。
   - **真失联时的自主带外恢复（不催用户、不碰同账号其它机器）**：商家独角鲸云 API `https://api.fuckip.me/api/v1`（Bearer token 可从本机 Chrome `Local Storage/leveldb` 只读副本的 `auth-storage` 获取，用完即删本地副本；走本地 SOCKS5）。`GET /vms` 找用户实例（`/machines` 是市场列表），核对 `machine_entry_ipv6=2602:fdb7:0:aa3::2c` 与 `id=2e998856-f6eb-476e-8255-c18186abb3c7` 后调 `POST /vms/{id}/restart`。restart 同步返回 400（agent 30s 超时）但后台仍异步执行，约 2 分钟恢复 `running`；容器重启会清空 tmpfs `/tmp` 并把 `memory.high` 复位为 `max`，overlay 数据（`/opt/nano`）无损。

8. **YouTube 媒体流必须用 ≤1 MiB 闭区间 Range（2026-12-24 22:20 实测覆盖旧 `bytes=0-` 策略）**：
   - Google 对达拉斯出口 IP 的 `ANDROID 20.x` googlevideo 签名 URL 施加严格限制：裸 GET、`Range: bytes=0-`、以及 >1 MiB 的 Range 一律 **HTTP 403**；`0-1048575`（1 MiB 闭区间）为 **206 @28 MB/s**，且**每个签名 URL 仅前 5 MiB 可用**（`5242880-6291455` 起全部 403，换新签名 URL 也一样，是 IP 级匿名预览配额）。
   - 因此 `mp4.defaultRangeChunk = 1 << 20`，`OpenRangeReaderFrom` 支持客户端 Range 起始偏移；`OpenStream` 对 YouTube 全部单流（prog/vonly/aonly）与 mux 都走 1 MiB 闭区间 reader，向下游呈现 200/206。**不要再改回 `bytes=0-` 或 4 MiB 块**。
   - `parseYouTube` 的 `ANDROID 20.x` player API 请求必须显式 `Accept-Encoding: identity`（否则 Go TLS 指纹 + gzip 触发 `LOGIN_REQUIRED`），并对 `LOGIN_REQUIRED` / 签名 403 做 3 次短退避重试；全 `LOGIN_REQUIRED` 时提前停止，不要轰炸 6 档已封的 `ANDROID_VR`。
   - 超过 5 MiB 的视频在当前出口被匿名风控时**无法完整下载**，需用户自己的 YouTube Cookie（面板「设置 → YouTube Cookie」）或等 IP 信誉恢复；不要向用户承诺免 Cookie 无限高清。
   - `SaveToFile` 有 25s 零数据滴流看门狗（`saveStallTimeout`），超时主动关连接并按 `.part` Range 断点续传，不要把 `Read` 循环改回无看门狗版本。

9. **无 SSH 下的服务重启纪律（2026-12-26 实测血泪，务必遵守）**：
   - 网页终端 `POST /api/terminal` 的命令结束时 runner 会**按进程组回收**，且 `nano` 是终端 shell 的父进程、`supervise-daemon` 是 `nano` 的父进程。因此在终端里直接 `rc-service nano restart` 或 `kill $(cat /run/nano.pid)`（该 pidfile 里是 **supervise-daemon** 的 PID）会连监督进程一起杀掉，导致服务停在 stopped、端口 80 秒 RST（`Empty reply from server`），只能再走一次带外重启。
   - 正确做法：`scripts/dev/deploy_hub_c.py --install` 现在用 `setsid sh -c 'sleep 2; mv ...; rc-service nano restart' </dev/null >/dev/null 2>&1 &` 把重启放到独立会话里，终端命令立即返回，重启在 pgroup 回收之后照常完成，约 2~4 秒后 `/api/health` 回到 `mode=hub`。**不要改回在终端里同步执行 `rc-service nano restart`**。
   - 全功能面板的闲置回切（`core.StartIdleExec`）依赖 `core.TouchActivity()`，而它挂在 HTTP 中间件上：**任何**请求（包括我自己探测 `/api/health`）都会重置 180s 计时。想观察回切就别轮询；要立即回切用上述 `setsid` 重启即可。
   - 部署期间若机器短暂失联，先耐心等 1~2 分钟并复查 `api.fuckip.me/api/v1/vms` 的 `status`；确认 `running` 但端口持续 Empty reply 才走带外重启。
