# 架构设计 — NanoEngine（纳米工程）

## 设计哲学

在 64MB 内存、1GB 磁盘上，“轻”不是把功能砍光，而是**换一套计算与数据流范式**：

1. **能流式的绝不经磁盘，更不能碰 tmpfs**
   - 传统 yt-dlp + ffmpeg：先把几百 MB～几 GB 的 video.m4s / audio.m4s 落到磁盘，再调 ffmpeg 合并。1GB 磁盘 + tmpfs `/tmp` 下必死。
   - NanoEngine：两端各自一条 HTTP 流（Range 顺序读取），在内存里按顶层 box 切出 `moof+mdat` 片段，按解码时间戳（`tfdt`/duration）实时交织写进一条 HTTP 响应。内存占用与视频大小**无关**，只与 `moof` 头大小和 32KB copy buffer 有关。
2. **守护进程做小，易碎的活交给一次性子进程**
   - 守护进程（`nano serve`）常驻只做调度与状态管理。
   - 第三方 shell 脚本、后台落盘下载全部以独立子进程运行，配 `Setpgid` + `Pdeathsig` + `RLIMIT_FSIZE` + `RLIMIT_CPU` + `/proc` 进程组 RSS 看门狗。子进程退出，Linux 内核直接回收它的全部内存（不像常驻 Go/Python 进程那样堆内存留在进程里）。
3. **存储做减法**
   - 元数据（任务、环境变量、订阅、运行索引、设置）走原子替换的 JSON 快照（写 `.tmp` → `fsync` → `rename`）。
   - 日志不进数据库，直接写 `<data>/logs/<runID>.log`，单文件字节数硬封顶（默认 2MB），旧运行记录删除时联动删日志文件，启动时清理孤儿日志与 `<data>/tmp` 残留。
4. **零外部依赖的供应链安全**
   - 只用 Go 标准库（`net/http` 自带 HTTP/1.1 + TLS HTTP/2、`crypto/tls`、`archive/zip`、`encoding/json`、`compress/gzip`）。
   - 产物是一个静态 ELF，拷进 Alpine（musl）直接跑，不需要 `apk add` 任何东西。

## 模块拓扑

```
cmd/nano/main.go                 CLI 入口 / 子命令路由 / __run 沙箱入口
  ├── internal/core              版本、GOMAXPROCS/GC/MemoryLimit 调优、通用工具
  ├── internal/store             原子快照状态存储 + 限额日志文件 + 目录初始化/孤儿清理
  ├── internal/cron              5段(标准)、6段(青龙秒级)、@every/@daily/@reboot 解析
  ├── internal/runner            跨平台任务执行器（Linux 沙箱 rlimit + pgid RSS 看门狗；其他系统降级）
  ├── internal/sched             队列(默认并发1)、Cron 调度循环、运行生命周期、通知冷却、订阅拉库
  ├── internal/mp4               fMP4 顶层 box 解析、tfhd/tfdt 处理、mvhd 时长、双流实时合并器
  ├── internal/dl                B站(WBI/buvid3/SESSDATA/b23短链) + YouTube(Android_VR 直链/多客户端回退) + 通用 HTTP
  ├── internal/notify            Telegram / 企业微信 / 钉钉 Webhook 推送（5 分钟失败冷却防轰炸）
  ├── internal/tunnel            公网 HTTPS 隧道管理器（localhost.run / 自有 VPS ssh -R，子进程守护与重启退避）
  ├── internal/sysmon            sshd 端口自愈守护（5s 探测，掉了拉起 /usr/sbin/sshd，脱离 nano 会话）
  ├── internal/tools             原生测速、HTTP/TCP/TLS 证书到期探测、DNS 解析
  └── internal/web               REST API、PBKDF2-HMAC-SHA256 口令哈希、HMAC 会话 Cookie、登录限流、内嵌 SPA
```

## 实时 MP4 合并的正确性要点（`internal/mp4`）

输入：两路独立的 fragmented MP4（视频 m4s / DASH mp4，音频 m4s / DASH m4a），各自结构为 `ftyp` + `moov`（含 `mvex`）+ 若干可选 `sidx`/`styp` + 重复 `[moof + mdat]`。

1. **init 段合并**
   - 提取两路 `moov`，重写音频轨道的所有 `track_ID` 为 `2`、视频轨道的 `track_ID` 为 `1`（原输入两路 track_ID 常常都是 1，不改会冲突！），涉及位置：
     - `trak/tkhd`：`version==1` 时 payload `[20:24]`，否则 `[12:16]`
     - `moov/mvex/trex`：payload `[4:8]`
   - 输出单个 `ftyp` + 合并后的 `moov`（两个 `trak`，更新 `mvex`，`mvhd` 的 `next_track_ID` 设为 3，若已知时长则回填 `mvhd.duration`）。
2. **片段读取与边界精确性（绝不扫描 mdat 找字节魔数）**
   - 直接从顶层 HTTP body 顺序按 8 字节 box header（兼容 64-bit largesize）精确跳读：跳过 `sidx`/`styp`/`free`，遇到 `moof` 后把后续非 `mdat` 的小 box 也收进头部缓冲，直到读到 `mdat` header。
   - 头部缓冲（主要是 `moof`）通常只有几百到两三千字节，限制最大 8MB 防止异常流撑爆内存。
   - **mdat 负载留在流里不读入内存**：片段句柄只携带 `head []byte` + `mdatHeader []byte` + `payloadLen int64`。
3. **原子“读下一个头”握手（无并发读同一流、零 mdat 缓存）**
   - 每个轨道一个 goroutine 循环：读到下一个片段头部后，把片段句柄发给 channel，然后**阻塞在 `ack` 上**。
   - 主合并器比较两路当前头部片段的解码时间（优先 `tfdt` 折算成秒，缺失时用 `trun`/`tfhd` 的默认样本时长累加），决定先写哪一路：写 `head` + `mdatHeader`，然后 `io.CopyN(w, trackBody, payloadLen)` 直接从该轨 HTTP body 流式拷贝负载，拷完发 `ack` 放行该轨 goroutine 去读下一个头。
   - happens-before 由 channel 保证，同一 `body` 永远单线程顺序访问，同时又能自由按时间交织两路片段。任一端慢/断开客户端，`ctx` 取消立即终止所有上游请求。
4. **`moof` 内部字段归一化**
   - `mfhd.sequence_number` 改写为全局递增序号（1, 2, 3...），符合 ISO BMFF 对 fragment sequence 的要求。
   - `tfhd.track_ID` 改写为本轨道新 ID。
   - `base-data-offset` 处理：若 `tfhd` 带 `base-data-offset-present`（`0x1`），重建 `tfhd` 去掉这 4 字节并改设 `default-base-is-moof`（`0x020000`），重建 `traf` 和 `moof` 更新 size；长度变化量 `delta` 精确加到 `trun` 的 `data-offset`（若存在）上。这样片段可以放在输出文件任何位置都不偏移，且不受 4GB uint32 限制。

## 任务隔离与 OOM 防线（64MB 共享池保护）

1. `cmd` 启动参数：`SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}`（守护进程异常死亡时内核自动杀子进程，不留孤儿吃内存）。
2. 实际业务命令通过 `/proc/self/exe __run ... -- cmd` 启动，`__run` 在 `execve` 前设置：
   - `RLIMIT_FSIZE`（单文件字节上限，默认 512MB）→ 防写满 1GB 盘
   - `RLIMIT_CPU`（CPU 秒数软/硬限制）→ 防死循环烧满 1 vCPU
   - `RLIMIT_CORE = 0`（禁 core dump 吃盘）
   - `RLIMIT_NOFILE`（默认 1024）→ 防文件描述符泄漏
   - 随后 `syscall.Exec` 替换进程映像（释放 `__run` 的 Go runtime 内存）。
3. 父进程每 300ms 扫描 `/proc/[pid]/stat` 的 `pgrp` 和 `ppid` 收集目标进程组 + 后代 PID 集合，读取 `VmRSS` 求和；超过 `mem_limit_mb`（默认 24MB）立即对整个 pgid + 收集到的所有 PID 发 `SIGKILL`，运行状态标记 `oom_killed`。
4. 所有子进程环境变量强制 `TMPDIR/TMP/TEMP=<data>/tmp`（overlay 磁盘），同时注入 `PATH` 包含 `/opt/nano`，方便脚本直接调用 `nano` 自带工具。
