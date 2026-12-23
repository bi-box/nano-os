# 真机实测基准（BENCHMARKS）

目标机规格（由宿主机面板 + 小鸡内实测双重确认）：
- **CPU**：1 vCPU（cgroup v2 `cpu.max = 100000 100000`）
- **内存**：64 MiB 硬顶（`/sys/fs/cgroup/memory.max = 67108864`），无可用 Swap，`memory.high = max`
- **磁盘**：overlay 根文件系统 1.0 GiB（可用约 1016 MiB）；`/tmp`、`/dev/shm` 为 **tmpfs（吃 cgroup 内存）**
- **系统**：Alpine Linux 3.24.4 x86_64，OpenRC 0.63.2（PID 1 = `/sbin/init`），`supervise-daemon` 位于 `/sbin/supervise-daemon`
- **容器运行时**：宿主机 Podman 管理的容器（内部 `/run/.containerenv`）；容器内无 `podman`、无 `/dev/fuse`、无 `/dev/net/tun`
- **Capabilities**：`CHOWN, DAC_OVERRIDE, FOWNER, FSETID, KILL, SETGID, SETUID, SETPCAP, NET_BIND_SERVICE, SYS_CHROOT, SETFCAP`；`Seccomp=2`
  - 无 `CAP_SYS_ADMIN`（不能 mount / 不能新建 cgroup 控制器）
  - 无 `CAP_SYS_RESOURCE`（写入更小的 `oom_score_adj` 被拒绝，实测 `OOM_ADJ_WRITE_FAIL`）
- **cgroup 委派测试**：`mkdir /sys/fs/cgroup/nano_probe` 成功，但写 `memory.max` 报 `Permission denied`（root cgroup 内含 PID 1/sshd，违反 no-internal-process 规则，`cgroup.subtree_control` 为空）→ 因此项目内置**用户态 `memory.high`（`memguard`）**。
- **网络**：双向出网畅通；IPv4 出口 SNAT（实测 `104.28.194.6`），IPv6 出口 SNAT 到 `2602:fdb7:0:aa3::2c`；带宽标称 1017 Mbps，流量配额 300 GB/月。

## 1. 外部网络入口实测

| 入口 | 实测结果 | 说明 |
| --- | --- | --- |
| `ssh root@23.188.240.197 -p 42821`（面板给出的 IPv4） | 拒绝/不通（直连 2.8s RST，经海外代理 EOF） | `23.188.240.197` 是母鸡宿主机；其 `:22` 是 Ubuntu `OpenSSH_8.9p1`，**不是小鸡** |
| `ssh root@2602:fdb7:0:aa3::2c -p 42821`（IPv6 入口 + 转发端口） | **通**，banner `SSH-2.0-OpenSSH_10.3` | **正确 SSH 入口**（宿主机 NAT 把外部端口 42821 DNAT 到小鸡 22） |
| `2602:fdb7:0:aa3::2c:22`（IPv6 入口默认 22 端口） | 关闭 | 22 端口走外部映射端口 42821，不是直接访问 IPv6 入口的 22 |
| `http://[2602:fdb7:0:aa3::2c]:8745/api/health` | **HTTP 200**（0.25s） | 映射 `TCP 8745 → 80`，NanoEngine 主入口 |
| `http://[2602:fdb7:0:aa3::2c]:14163/api/health` | **HTTP 200**（0.24s） | 映射 `TCP 14163 → 80`，备用入口 |
| `http://23.188.240.197:8745/api/health` | 不通 | 再次印证“IPv4 不能用作入口” |

## 2. 体积、内存与磁盘实测（M1 初版部署实测）

> 下表中的进程 RSS 为 Linux `/proc/<pid>/status` 的 `VmRSS`，容器内存为 `/sys/fs/cgroup/memory.current`（包含页缓存）。

| 指标 | 实测值 | 备注 |
| --- | --- | --- |
| 静态二进制体积（初版） | 8,380,542 bytes = **7.99 MiB** | `CGO_ENABLED=0 -trimpath -ldflags="-s -w -buildid="`，未 UPX |
| 静态二进制体积（含 memguard+SSHD守护+隧道+网页终端 v0.1 完整版） | 8,454,270 bytes = **8.06 MiB**（8.45 MB） | 新增 4 个子系统仅增加 ~74 KB |
| `/opt/nano` 磁盘总占用 | **8.0 MiB**（含二进制、初始 state/auth） | 1 GiB 盘仅占用 <1% |
| Web UI 传输体积 | 未压缩 56 KiB → **gzip 16.8 KiB**（17,224 bytes） | 预压缩一次驻留内存，响应零压缩 CPU |
| `nano serve` 刚启动 `VmRSS` / `VmHWM` | **3.67 MiB / 9.71 MiB** | `3756 kB / 9956 kB` |
| `nano serve` 正常登录、API 查询后 `VmRSS` | **~8.25–8.49 MiB** | 软内存目标设为 16 MiB（`debug.SetMemoryLimit`） |
| 容器总 `memory.current`（sshd + init + supervise-daemon + nano） | **~25.8–31.3 MiB / 64 MiB** | 其中 `supervise-daemon` RSS 仅 ~432 KiB |
| `/tmp` tmpfs 使用 | **0 字节**（目录完全为空） | 子进程 `TMPDIR=/opt/nano/data/tmp` 落在 overlay 磁盘 |

## 3. 视频解析与下载链路实测（从目标机出网实测）

### B 站（未登录 Cookie，仅 `buvid3` + 浏览器 UA + Referer + WBI 签名）
- `popular` 榜单接口：`code=0`（HTTP 200，0.36s）。
- `/x/web-interface/view` WBI 签名：`code=0`（测试视频 `BV1sFUtzoErg`，时长 197s，标题“一口气跳完2026年热门舞蹈！”）。
- `/x/player/playurl?fnval=16`：`code=0`，`quality=64`（720P），`accept_quality=[120,116,80,64,32,16]`，DASH 返回 4 路视频 + 3 路音频（含 `avc1.64001F` H.264 与 `mp4a` AAC）。
- `fnval=1`：返回 1 路 `durl` 单文件。
- CDN Range 拉取实测：
  - DASH 视频流拉 1 MiB（`Range: bytes=0-1048575`）：**HTTP 206，6.30 MB/s**。
  - 另一请求：**HTTP 206，9.96 MB/s**（`durl`）。
  - 另一 `durl` 请求：**HTTP 206，2.18 MB/s**。
- 风控注意：不带 Cookie/UA 裸请求 `/x/web-interface/view` 会返回 HTML“出错啦”页；带 `buvid3` Cookie + UA + WBI 签名后正常 JSON。示例 `BV1GJ411x7h7` 返回 `-404 啥都木有` 是该老视频本身已下架，非风控。

### YouTube（从 Dallas 目标机请求）
- 网页 `watch` HTML（1.47 MB）返回 `playabilityStatus.status = OK`，`INNERTUBE_CLIENT_VERSION=2.20261222.00.00`。HTML 内 `adaptiveFormats` 大多不带直链（转向 SABR / `signatureCipher`）；`WEB` / `MWEB` / `TVHTML5` 裸上下文 Innertube 请求返回 `UNPLAYABLE: The page needs to be reloaded.`。
- **`ANDROID_VR` `clientVersion=1.60.19, androidSdkVersion=30`（关键突破）**：
  - `status=OK`，返回 **27 个格式全部带明文 `url`（`signatureCipher` 为 0）**，不需要下载 `base.js` 做 JS 解密！
  - 编码齐全：`itag 18`（360P 单文件 MP4 avc1+mp4a），DASH H.264 视频 `itag 160(144p)/133(240p)/134(360p)/135(480p)/136(720p)/137(1080p)` 全部 `avc1` 且带精确 `initRange`/`indexRange`；音频 `itag 139`（HE-AAC）/`140`（AAC-LC 3.45 MB）。
  - 速度实测：
    - `Range 0-1048575`（1 MiB）：**27.0 MB/s（HTTP 206）**
    - `Range 5242880-6291455`（非首段 1 MiB）：**25.9 MB/s（HTTP 206）** —— 未触发 `n` 参数限速！
  - 注意 `ANDROID_VR 1.65.10` 抽样拉流返回了 403（同一脚本其他测试 URL 均 206），因此默认主客户端锁定 `1.60.19`（SDK 30），`SDK 32` 作备选。

## 4. 沙箱防护实测（`scripts/dev/smoke_remote.py`）

| 测试项 | 结果 | 实测数据 |
| --- | --- | --- |
| 子进程 `TMPDIR` 落盘与密码不泄漏 | ✅ PASS | 子进程内 `TMPDIR=/opt/nano/data/tmp`；`NANO_ADMIN_PASSWORD` 为空（`SECRET_CHECK=EMPTY`） |
| 日志增量 offset 轮询 | ✅ PASS | 第一次 offset=305，第二次 `?offset=305` 增量长度 0，不重复推送 |
| 24MB 内存超额 RSS 看门狗 | ✅ PASS | 失控 `awk` 数组增长在峰值 **24.47 MiB** 被整组杀停（状态 `oom_killed`），**内核 `oom_kill` 增量 = 0**，面板与 SSH 正常 |
| 超时整组回收 | ✅ PASS | `sleep 30`（限额 4s）按时杀掉，状态 `timeout`，`ps` 无残留 `sleep` |
| 手动停止运行中任务 | ✅ PASS | `sleep 300` 手动停止后状态 `stopped`，`ps` 无残留 |
| `EnvAllow` 最小环境变量授权 | ✅ PASS | `inherit_env=false, env_allow=["SMOKE_PUBLIC"]` 下输出 `PUB=public-ok SEC=`（全局秘密变量不可见） |
| OpenRC 重启防孤儿与状态恢复 | ✅ PASS | 带正在跑的 `sleep 300` 执行 `rc-service nano restart`：重启后面板健康、`sleep 300` 残留为空，运行状态收敛为 `stopped`，重启后整机 `memory.current` 仅 **25.77 MiB**，`/tmp` 为空 |

## 5. 事故复盘（Postmortem）：脏页洪峰引发的连锁 OOM（2026-12-23 23:49 CST）

### 现象
在旧版（只有 `VmRSS` 看门狗 + `RLIMIT_FSIZE`，尚无 `memguard`）上执行 `RLIMIT_FSIZE` 测试：`dd if=/dev/zero of=... bs=1M count=64`（当时因 `deploy.go` 把 `NANO_DATA_DIR` 错配成 `/opt/nano` 而非 `/opt/nano/data`，目标目录不存在，但写测试仍然引发了容器内存压力；在排障过程中容器对外 IPv6 端口 22/80 持续表现为 TCP RST/EOF）。
- 商家面板持续显示实例“运行中”。
- SSH `42821`、HTTP `8745` 与 `14163` 外部连接建立后立即被关闭（EOF / `WinError 10054`）。

### 根因分析（高置信推断，待容器重启后核对 `memory.events` 的 `oom`/`oom_kill` 累计值）
1. **面板显示“运行中”只代表 PID 1（OpenRC init）活着**：它不代表容器内 sshd 或 nano 进程活着。只要 PID 1 没死，宿主机就不会标记实例停止。
2. **`RLIMIT_FSIZE` 只限单文件磁盘字节数，管不住页缓存/tmpfs 对 cgroup 内存的冲击**；且 `dd` 自身的 `VmRSS` 只有几百 KB，基于 `VmRSS` 的看门狗看不到这类内存占用，250ms 周期也追不上 `dd` 毫秒级写盘速度。在小内存 Podman/userns 容器中脏页回收/写回受限时容易直接顶穿 `memory.max`，引发内核 cgroup OOM 连锁选择进程。
3. OpenRC 的 `sshd` 默认**不在 `supervise-daemon` 下托管**，进程被杀后 OpenRC 不会自动拉起它；而我们给 `nano` 写的 `supervise-daemon` 配置手写了 `respawn_max=5`（封顶重试次数），在反复压力下重试耗尽或 supervisor 一并被杀，导致 `nano` 也不再监听 80 端口 → NAT 转发到容器内部关闭端口 → 外部表现为**秒 RST/EOF**（这也解释了为什么不是超时）。
4. 排障沟通教训：在未排除本地代理出口路由/临时卡顿时，不要过早断言“容器挂了”并反复要求用户去面板重启。**容器在面板显示运行中时，必须区分“整机停止”与“内部服务进程死亡”两种情况**。

### 修复与加固（均已编码并本地测试通过）
1. **`memguard`（用户态 `memory.high`）**：50ms 采样紧约束祖先 cgroup 的 `memory.current`（含页缓存和 tmpfs）。70% 水位对所有受管任务 `SIGSTOP` + 异步 `sync()` 刷脏页，62% 滞回 `SIGCONT` 恢复；80% 紧急水位立刻杀掉全部受管任务组并标记 `oom_killed`；暂停 >4s 仍高于水位（tmpfs 刷不动）则定点杀掉该任务。目标：让 `memory.events` 的 `oom` / `oom_kill` 增量**保持为 0**。
2. **OpenRC `respawn_max` 改为 `0`（无限重试）**：与 OpenRC 原生默认一致，不再人为设置 5 次上限。
3. **SSHD 自愈看门狗（`internal/sysmon`）**：每 5s 探测 `127.0.0.1:22`（20s 冷却限频），不通则以脱离会话方式拉起 `/usr/sbin/sshd`（不带 `Pdeathsig`，允许 sshd 在 nano 重启后继续存活）。可用 `NANO_SSHD_GUARD=0` 关闭。
4. **网页终端（`POST /api/terminal`）**：无需 SSH 与 IPv6，在浏览器面板内直接执行沙箱命令（带 `cwd` 保持与退出码解析），用于无 SSH 时自救。
5. **公网 HTTPS 隧道（`internal/tunnel`）**：面向家庭无 IPv6 用户，一键通过系统 `ssh -R` 建立 `localhost.run` HTTPS 隧道或自有 VPS 私有隧道，让纯 IPv4 浏览器直接访问面板。
6. **部署脚本修复**：`scripts/deploy.go` 的 `NANO_DATA_DIR` 修正为 `<安装目录>/data`（`<安装目录>/data/tmp` 由其子目录正确创建）。

### 待容器重启后的回归测试（一键执行顺序）
容器重启后（`sshd` 与 `nano` 均在 default runlevel 自启）：
```bash
# 1. 刷入含 memguard / sshd 自愈 / 无限重试 / 隧道 / 网页终端的加固版（保留密码与数据）
go run scripts/deploy.go

# 2. 重新跑完整沙箱 + 脏页洪峰 + /tmp tmpfs 炸弹存活套件
python scripts/dev/smoke_remote.py
```
重启后应额外核对 `cat /sys/fs/cgroup/memory.events` 里的历史 `oom` / `oom_kill` 数值，验证上述根因推断（如果 `oom` 或 `oom_kill` 非零即证明 23:49 确实发生了 cgroup OOM 杀进程），并补记到本节下方。
