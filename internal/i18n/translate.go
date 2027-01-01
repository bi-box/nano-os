package i18n

import (
	"regexp"
	"strings"
)

// HasCJK reports whether s contains any CJK Unified Ideograph or full-width punctuation typically found in Chinese UI copy.
func HasCJK(s string) bool {
	for _, r := range s {
		if (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF) || (r >= 0x3000 && r <= 0x303F) || (r >= 0xFF00 && r <= 0xFFEF) {
			return true
		}
	}
	return false
}

// exactZH2EN covers all exact Chinese errors, status strings, labels, and notices emitted by Go packages.
var exactZH2EN = map[string]string{
	// auth
	"密码错误": "Incorrect password",

	// server & hub
	"未登录或会话已过期":                 "Not logged in or session expired",
	"请求格式错误":                   "Invalid request format",
	"请求体无效":                    "Invalid request body",
	"请求格式错误或内容过大":              "Invalid request format or payload too large",
	"请求格式错误或文章超过上限":            "Invalid request format or post exceeds size limit",
	"当前并非由总面板启动，无法原地回切":        "Not started from NanoOS Hub; cannot switch back in place",
	"当前并非由总面板启动，无法原地切换":        "Not started from NanoOS Hub; cannot switch in place",
	"当前并非由总面板启动，无法原地切换模块":      "Not started from NanoOS Hub; cannot switch module in place",
	"该模块未安装，请运行 nano-menu 添加":  "Module is not installed; run nano-menu to add it",
	"已有面板切换正在进行":               "Another panel switch is already in progress",
	"运行记录不存在":                  "Run record not found",
	"尝试次数过多":                   "Too many attempts",
	"尝试次数过多，请稍后再试":             "Too many attempts; please try again later",
	"密码错误尝试过多，请稍后再试":           "Too many failed password attempts; please try again later",
	"请先登录":                     "Please sign in first",
	"JSON 格式错误":                "Invalid JSON format",
	"URL 不能为空":                 "URL cannot be empty",
	"无效的 URL":                  "Invalid URL",
	"仅允许 http/https URL":       "Only http/https URLs are allowed",
	"无法读取响应体":                  "Failed to read response body",
	"磁盘空间不足":                   "Insufficient disk space",
	"端口必须在 1-65535 之间":         "Port must be between 1 and 65535",
	"主密码长度至少 8 位":              "Master password must be at least 8 characters",
	"保险库已锁定，请先解锁":              "Vault is locked; please unlock first",
	"该模块未安装，请先运行 nano-menu 添加": "Module is not installed; run nano-menu to add it",
	"已切换到英文":                   "Switched to English",
	"连接成功，收到回复":                "Connection successful, reply received",

	// tasks, envs, subs, files
	"命令或下载 URL 不能为空":                                    "Command or download URL cannot be empty",
	"S3 备份":                                             "S3 Backup",
	"S3 对象存储备份":                                         "S3 Object Storage Backup",
	"Cron 表达式在未来 4 年内没有任何触发时间（请检查日期是否合法）":                "Cron expression has no trigger time in the next 4 years (please verify the schedule)",
	"任务不存在":                                             "Task not found",
	"变量名不合法（仅允许字母、数字、下划线，且不能以数字开头）":                     "Invalid variable name (letters, digits, and underscores only; cannot start with a digit)",
	"变量名不合法":                                            "Invalid variable name",
	"变量不存在":                                             "Variable not found",
	"订阅 URL 不能为空":                                       "Subscription URL cannot be empty",
	"订阅不存在":                                             "Subscription not found",
	"文件不存在":                                             "File not found",
	"文件不存在或为目录":                                         "File not found or is a directory",
	"文件超过 2 MiB 编辑上限，请用脚本分块处理":                          "File exceeds the 2 MiB inline edit limit",
	"内容过大（上限 2 MiB）":                                    "Content too large (2 MiB limit)",
	"内容超过 2 MiB 上限":                                     "Content exceeds 2 MiB limit",
	"非法文件路径":                                            "Invalid file path",
	"非法路径":                                              "Invalid path",
	"非法文件名":                                             "Invalid filename",
	"该任务正在运行或排队中（64MB 内存保护：禁止同一任务并发叠加）":                  "Task is already running or queued (64 MiB memory guard prevents duplicate runs)",
	"同一任务/订阅正在运行或排队中":                                   "Task or subscription is already running or queued",
	"该运行不在运行中或排队中":                                      "Run is not currently running or queued",

	// tools & backup
	"已有测速正在进行，请稍候":                                      "A speed test is already running; please wait",
	"缺少 target 参数":                                      "Missing target parameter",
	"命令不能为空":                                            "Command cannot be empty",
	"当前为独立工具面板，网页终端需要切到「全功能面板」运行":                       "Standalone tools mode: switch to Full Workspace to use Web Terminal",
	"备份文件过大或读取失败":                                       "Backup file too large or unreadable",
	"请先配置 S3 备份目标（PUT /api/backup/target）":              "Please configure an S3 backup target first (PUT /api/backup/target)",
	"当前为独立工具面板，立即触发 S3 备份任务需要切到「全功能面板」":                 "Standalone tools mode: switch to Full Workspace to trigger S3 backup now",

	// media & push
	"媒体服务未初始化":                                          "Media service not initialized",
	"媒体解析服务未初始化":                                        "Media parser service not initialized",
	"当前面板模式未内置视频解析引擎，请切换到全功能或媒体面板":                      "Media parser is disabled in this panel mode; switch to Full or Media panel",
	"请提供要解析的视频或文件 URL":                                  "Please provide a video or file URL to parse",
	"缺少 url 参数":                                         "Missing url parameter",
	"缺少下载 URL":                                          "Missing download URL",
	"target 仅支持 webdav 或 s3":                            "target must be webdav or s3",
	"请先配置 WebDAV 目标地址（PUT /api/dl/webdav）":            "Please configure WebDAV endpoint first (PUT /api/dl/webdav)",
	"请先配置 S3/R2/B2 目标（PUT /api/backup/target）":         "Please configure S3/R2/B2 target first (PUT /api/backup/target)",
	"同时最多运行 2 个零盘搬运任务（64 MiB 内存保护）":                     "At most 2 concurrent zero-disk push jobs allowed (64 MiB memory guard)",
	"当前为独立媒体面板，后台落盘任务需要切到「全功能面板」（直接流式下载可正常使用）":           "Standalone media mode: background save-to-disk requires Full Workspace (direct streaming works normally)",
	"WebDAV endpoint 必须以 http:// 或 https:// 开头":         "WebDAV endpoint must start with http:// or https://",
	"HTTP 直链原样下载":                                       "Direct HTTP Download",
	"8K 超高清":                                            "8K Ultra HD",
	"4K 超清":                                             "4K UHD",
	"1080P 60帧":                                         "1080p 60fps",
	"1080P 高码率":                                         "1080p High Bitrate",
	"1080P 高清":                                          "1080p HD",
	"720P 60帧":                                          "720p 60fps",
	"720P 高清":                                           "720p HD",
	"480P 清晰":                                           "480p SD",
	"360P 流畅":                                           "360p Low",
	"未知":                                                "Unknown",
	"原画":                                                "Original",
	"免合并直拉单文件":                                          "Direct single file (no muxing)",
	"全平台兼容（Windows/手机直接播放）· 边下边封装":                     "Universal playback (Windows/mobile) · live mux",
	"全平台兼容 · 无需合并，进度条可直接拖动":                             "Universal playback · single file, instant seeking",
	"不含音轨（供剪辑/外部混流）":                                    "Video only, no audio (for editing/external muxing)",
	"HLS 流":                                             "HLS Stream",
	"无损流式 TS 录制/直传":                                     "Lossless streaming TS capture/passthrough",
	"HLS 点播流式拼接 (.ts)":                                  "HLS VOD stream concat (.ts)",
	"HLS 直播实时录制 (.ts，取消/停止即结束)":                         "HLS live capture (.ts; stops when cancelled)",
	"HLS 主流 (.ts)":                                      "HLS Main Stream (.ts)",
	"抖音图文无水印":                                           "Douyin gallery (no watermark)",
	"抖音无水印 MP4":                                         "Douyin no-watermark MP4",
	"抖音高清无水印直链 (自带声音)":                                  "Douyin HD no-watermark direct stream (with audio)",
	"720P 标准无水印 · 单文件 MP4":                              "720p Standard No-Watermark · Single MP4",
	"抖音无水印备用档位 (体积更小)":                                  "Douyin no-watermark fallback (smaller size)",
	"抖音无水印 MP4 (自带声音)":                                  "Douyin no-watermark MP4 (with audio)",
	"抖音背景原声":                                            "Douyin original soundtrack",
	"Instagram 高码率 DASH 音视频实时合并":                        "Instagram high-bitrate DASH live mux",
	"Instagram 高清原画 MP4 (原视频无音轨)":                       "Instagram HD original MP4 (video only)",
	"Instagram 单文件直链 (支持快进)":                            "Instagram single-file direct stream (seekable)",
	"Instagram 原图直链":                                    "Instagram original image direct link",
	"纯音频 · AAC (m4a)":                                   "Audio only · AAC (m4a)",
	"Instagram DASH 音轨":                                 "Instagram DASH audio track",
	"MP4 直链 (自带声音)":                                     "Direct MP4 (with audio)",
	"X 动图 MP4":                                          "X GIF MP4",
	"m3u8 实时拉流":                                         "Live m3u8 stream",
	"X 原图直链":                                            "X original image direct link",
	"Bilibili 未返回任何可下载流（可能需要大会员/登录 Cookie，或视频受地区版权限制）": "Bilibili returned no downloadable streams (login/VIP cookie may be required or video is region-locked)",
	"当前未配置 SESSDATA：B站未登录时 DASH 合并流最高 480P、单文件最高 720P。可在面板「设置」的「B 站 Cookie」里填写 SESSDATA 值或整段 Cookie 解锁 1080P+（4K/大会员清晰度另需对应权限）。": "SESSDATA not configured: guest Bilibili streams are capped at 480p DASH / 720p single-file. Add SESSDATA in Settings → Bilibili Cookie to unlock 1080p+.",
	"YouTube 返回了播放状态但没有可直连的 H.264/VP9/AV1 MP4 格式": "YouTube returned playable status but no direct H.264/VP9/AV1 MP4 formats",
	"当前视频/出口触发 Google 匿名 GVS 风控（未提供有效 PO Token 时后段流返回 403，通常仅前 ~60 秒或前 5 MiB 可预览，完整下载会中途中断）。请在面板「设置 → YouTube PO Token」填写有效的 GVS PO Token（或切换干净代理 IP）后重新解析下载。": "Google GVS anonymous throttle triggered (segments after ~60s / 5 MiB return HTTP 403 without a valid PO Token). Configure Settings → YouTube PO Token or use a clean proxy IP and retry.",
	"无法从抖音链接提取作品 ID，请粘贴抖音分享口令、v.douyin.com 短链或 douyin.com/video/链接": "Could not extract Douyin item ID; paste a share snippet, v.douyin.com short link, or douyin.com/video/ URL",
	"抖音返回空作品数据（可能已删除或设为私密）": "Douyin returned empty item data (deleted or private)",
	"抖音分享页未包含 _ROUTER_DATA": "Douyin share page missing _ROUTER_DATA",
	"抖音 _ROUTER_DATA 中 item_list 为空": "Douyin _ROUTER_DATA item_list is empty",
	"抖音 Web API 返回空 aweme_detail": "Douyin Web API returned empty aweme_detail",
	"无法从 Instagram 链接提取帖子/Reels 短码，请粘贴 /p/、/reel/、/reels/、/tv/ 或 /share/ 链接": "Could not extract Instagram shortcode; paste a /p/, /reel/, /reels/, /tv/, or /share/ URL",
	"该 Instagram 帖子为私密/仅关注可见内容，请在面板「设置 → Instagram Cookie」填写含 sessionid 的 Cookie 后重试": "This Instagram post is private/followers-only; add a cookie with sessionid in Settings → Instagram Cookie and retry",
	"Instagram 返回空媒体数据，请在「设置 → Instagram Cookie」填入有效 Cookie 后重试": "Instagram returned empty media data; add a valid cookie in Settings → Instagram Cookie and retry",
	"Instagram Stories 必须登录才能获取，请在面板「设置 → Instagram Cookie」填写含 sessionid 的 Cookie 后重试": "Instagram Stories require login; add a cookie with sessionid in Settings → Instagram Cookie and retry",
	"Instagram Highlight 链接缺少编号": "Instagram Highlight URL is missing its ID",
	"未找到可用的 Instagram Story（可能已过期或无权查看）": "No available Instagram Story found (expired or inaccessible)",
	"IG GraphQL 未返回媒体内容": "Instagram GraphQL returned no media",
	"无法从 X (Twitter) 链接提取推文 ID，请粘贴包含 /status/数字 的推文链接": "Could not extract tweet ID from X (Twitter) URL; paste a link containing /status/<id>",
	"该推文不包含可下载的视频或图片": "This post contains no downloadable video or image",
	"未在该推文中找到视频或图片（可能为纯文本推文、已删除或需登录查看）": "No video or image found in this post (text-only, deleted, or login required)",
	"X guest token 解析失败": "Failed to acquire X guest token",
	"X GraphQL 返回空数据": "X GraphQL returned empty data",
	"该 X 推文受年龄/敏感内容限制；请在面板「设置 → X (Twitter) Cookie」填入含 auth_token 与 ct0 的 Cookie 后重试": "This X post is age/sensitivity-restricted; add auth_token and ct0 in Settings → X (Twitter) Cookie and retry",
	"该 X 推文受年龄/敏感内容限制，当前 Cookie 权限不足或已过期": "This X post is age/sensitivity-restricted; current cookie lacks permission or expired",
	"该 X 推文来自受保护的私密账号，需关注该账号的登录 Cookie": "This X post belongs to a protected account; a logged-in follower cookie is required",
	"该 X 推文受年龄限制；请在面板「设置 → X (Twitter) Cookie」填入 auth_token 与 ct0 后重试": "This X post is age-restricted; add auth_token and ct0 in Settings → X (Twitter) Cookie and retry",

	// ddns
	"缺少阿里云 AccessKey 凭证": "Missing Aliyun AccessKey credentials",
	"未找到现有记录且未填写根域名(zone)，无法自动新增": "Existing record not found and root zone is empty; cannot auto-create",
	"缺少 Cloudflare API Token": "Missing Cloudflare API Token",
	"provider 仅支持 cloudflare 或 aliyun": "provider must be cloudflare or aliyun",
	"IPURL 仅支持 http:// 或 https:// 地址": "IP URL must start with http:// or https://",
	"请先选择 DNS 服务商（cloudflare 或 aliyun）": "Please select a DNS provider first (cloudflare or aliyun)",
	"Cloudflare 需要填写 API Token": "Cloudflare requires an API Token",
	"阿里云 DNS 需要填写 AccessKey ID 与 AccessKey Secret": "Aliyun DNS requires AccessKey ID and AccessKey Secret",
	"已有更新任务正在执行，请稍后再试": "A DDNS update is already running; please try again later",
	"尚未配置 DDNS 记录": "No DDNS records configured yet",
	"没有可用的公网 IP 探测地址": "No public IP probe URL available",

	// drop
	"请提供有效的 URL": "Please provide a valid URL",
	"仅支持 http/https 链接": "Only http/https URLs are supported",
	"该一次性链接已被下载使用。\n": "This one-time download link has already been used.\n",
	"分享不存在或已过期": "Share not found or expired",
	"分享不存在或已删除": "Share not found or deleted",
	"一次性链接已被下载使用": "One-time link has already been used",
	"分享已过期": "Share has expired",
	"文件已丢失": "File is missing",

	// hook
	"名称不能为空": "Name cannot be empty",
	"触发任务动作必须指定 task_id": "task_id is required for task trigger action",
	"Webhook 不存在": "Webhook not found",
	"(空载荷)": "(empty payload)",

	// img
	"img: 图片像素超过安全上限": "img: image pixel count exceeds safety limit",
	"无法推断输出格式，请用 --format jpeg|png 指定": "Cannot infer output format; specify --format jpeg|png",
	"尺寸参数不能为负数": "Dimension parameters cannot be negative",
	"--exact 需要同时指定 --width 与 --height": "--exact requires both --width and --height",
	"缺少输出路径": "Missing output path",
	"缺少输出目录 --out-dir": "Missing output directory --out-dir",
	"已有图片正在处理，请稍候（64 MiB 内存串行保护）": "Another image is currently being processed (64 MiB serial memory guard)",
	"请上传图片文件（单张上限 10 MiB）": "Please upload an image file (max 10 MiB per image)",
	"缺少 file 字段": "Missing file field",
	"读取图片失败": "Failed to read image",

	// monitor
	"监控地址不能为空且不能包含空白字符": "Monitor target URL cannot be empty or contain whitespace",
	"URL 仅支持 http:// 或 https:// 开头": "URL must start with http:// or https://",
	"告警 Webhook 仅支持 http(s):// 或 tgbot:// 格式": "Alert webhook must use http(s):// or tgbot://",
	"监控目标不存在": "Monitor target not found",
	"该目标正在检测中，请稍候": "Target check is already in progress; please wait",

	// netdiag & whois
	"kind 须为 trace / ports / whois": "kind must be trace, ports, or whois",
	"无效的目标主机": "Invalid target host",
	"目标主机包含非法字符": "Target host contains invalid characters",
	"端口须在 1..65535 之间": "Port must be between 1 and 65535",
	"DNS 无解析结果": "DNS returned no records",
	"无 CAP_NET_RAW，不读取 ICMP 中间跳 IP；仅显示逐跳 TCP 往返延迟/丢包，到达由握手成功或 RST 判定": "No CAP_NET_RAW: intermediate ICMP hop IPs are omitted; showing per-hop TCP RTT/loss, arrival detected via handshake or RST",
	"目标端口关闭 (RST)": "Target port closed (RST)",
	"无效域名（仅支持 ASCII 域名，如 example.com）": "Invalid domain (ASCII domains only, e.g. example.com)",
	"无效 WHOIS 服务器": "Invalid WHOIS server",
	"无效 WHOIS 服务器端口": "Invalid WHOIS server port",
	"IANA 未返回权威 WHOIS 服务器": "IANA returned no authoritative WHOIS server",
	"未在 WHOIS 文本中找到可识别的到期日期（部分 TLD 已迁至 RDAP）": "No recognizable expiry date found in WHOIS output (some TLDs migrated to RDAP)",

	// paste
	"便签内容不能为空": "Paste content cannot be empty",
	"访问密码错误": "Incorrect access password",
	"非法 ID": "Invalid ID",
	"便签不存在或已销毁": "Paste not found or already burned",

	// plugin
	"插件 JSON 格式错误": "Invalid plugin JSON format",
	"插件 ID 仅允许小写字母、数字、-、_（最长 32 字符）": "Plugin ID allows only lowercase letters, digits, '-', '_' (max 32 chars)",
	"插件执行命令不能为空": "Plugin command cannot be empty",
	"非法插件 ID": "Invalid plugin ID",
	"插件不存在": "Plugin not found",
	"插件清单无效": "Invalid plugin manifest",
	"系统深度体检": "System Health Snapshot",
	"一键输出内核、内存分布、磁盘与活跃端口快照": "Print kernel, memory breakdown, disk usage, and listening ports in one click",
	"HTTP 响应头透视": "HTTP Headers Inspector",
	"查看任意网址的 HTTP 状态、重定向链与响应头": "Inspect HTTP status, redirect chain, and response headers for any URL",
	"目标网址": "Target URL",

	// rss
	"订阅源响应超过 2 MiB 上限，已中止": "Feed response exceeded 2 MiB limit and was aborted",
	"重定向次数过多": "Too many redirects",
	"禁止重定向到非 HTTP(S) 地址": "Redirect to non-HTTP(S) URL blocked",
	"订阅源内容为空": "Feed content is empty",
	"订阅源 URL 为空": "Feed URL is empty",
	"仅支持 http/https 订阅源": "Only http/https feed URLs are supported",
	"URL 缺少主机名": "URL is missing hostname",
	"缺少订阅源 ID": "Missing feed ID",
	"缺少条目 ID": "Missing item ID",
	"NanoEngine 订阅摘要：暂无更新\n": "NanoEngine RSS Digest: no updates\n",

	// shortlink & site
	"目标链接必须以 http:// 或 https:// 开头": "Target URL must start with http:// or https://",
	"目标链接过长或包含非法字符": "Target URL is too long or contains invalid characters",
	"短码仅允许字母、数字、-、_（最长 48 字符）": "Short code allows only letters, digits, '-', '_' (max 48 chars)",
	"短链不存在": "Shortlink not found",
	"运行在 64 MiB 极限机器上的零拷贝静态站点": "Zero-copy static blog running on a 64 MiB machine",
	"文章 slug 仅允许字母、数字、-、_（最长 64 字符）": "Post slug allows only letters, digits, '-', '_' (max 64 chars)",
	"单篇文章上限 512 KiB": "Single post exceeds 512 KiB limit",
	"非法 slug": "Invalid slug",

	// tgbot
	"启用 Telegram Bot 前必须填写 Bot Token 和 Chat ID": "Bot Token and Chat ID are required before enabling Telegram Bot",
	"Token 或 Chat ID 格式无效": "Invalid Token or Chat ID format",
	"请先保存 Bot Token": "Please save Bot Token first",
	"Token 格式无效": "Invalid token format",
	"当前面板模式未启用调度器，请切换到全功能面板": "Scheduler is disabled in this panel mode; switch to Full Workspace",
	"当前面板模式未启用调度器": "Scheduler is disabled in this panel mode",

	// tunnel
	"custom SSH target 格式不安全或非法（应为 user@主机IP或域名，不能包含空格或参数前缀）": "Invalid or unsafe custom SSH target (expected user@host without spaces or flag prefixes)",
	"custom SSH host 不合法": "Invalid custom SSH host",
	"tunnel mode 必须是 srv.us、localhost.run 或 custom": "Tunnel mode must be srv.us, localhost.run, or custom",
	"local_port 超出范围": "local_port out of range",
	"remote 端口映射格式非法（示例：8080:127.0.0.1:80 或 80:80）": "Invalid remote port mapping (e.g. 8080:127.0.0.1:80 or 80:80)",
	"本机未找到 ssh 客户端（可在终端执行 apk add openssh-client 安装）": "ssh client not found on this machine (install openssh-client)",

	// vault & totp
	"TOTP 密钥为空": "TOTP secret is empty",
	"TOTP digits 仅支持 6–8 位": "TOTP digits must be 6–8",
	"TOTP period 需在 10–600 秒之间": "TOTP period must be between 10 and 600 seconds",
	"TOTP base32 密钥无效或过短（至少 16 个 base32 字符）": "TOTP base32 secret is invalid or too short (minimum 16 base32 chars)",
	"base32 为空": "base32 input is empty",
	"base32 包含非法字符": "base32 contains invalid characters",
	"保险库已存在（如需改主密码请使用改密功能，拒绝覆盖现有数据）": "Vault already exists (use change-password instead of overwriting)",
	"保险库尚未初始化": "Vault is not initialized",
	"保险库文件异常过大": "Vault file is unexpectedly large",
	"保险库文件格式损坏": "Vault file format is corrupted",
	"保险库 salt 损坏": "Vault salt is corrupted",
	"保险库 nonce 损坏": "Vault nonce is corrupted",
	"保险库密文编码损坏": "Vault ciphertext encoding is corrupted",
	"主密码错误或保险库数据已损坏": "Incorrect master password or corrupted vault data",
	"保险库内部数据损坏": "Corrupted vault inner data",
	"保险库已锁定": "Vault is locked",
	"保险库未解锁或已闲置锁定，请先输入主密码解锁": "Vault is locked (or auto-locked on idle); please unlock with your master password",
	"标题不能为空": "Title cannot be empty",
	"字段长度超出限制": "Field length exceeds limit",
	"该条目未配置 TOTP 密钥": "No TOTP secret configured for this entry",
	"条目不存在": "Entry not found",
}

type prefixRule struct {
	zh string
	en string
}

var prefixRules = []prefixRule{
	{"请求体无效: ", "Invalid request body: "},
	{"无效时区: ", "Invalid timezone: "},
	{"C 微核二进制不存在: ", "C micro-core binary not found: "},
	{"模块二进制不存在: ", "Module binary not found: "},
	{"未知模块: ", "Unknown module: "},
	{"订阅 Cron 无效: ", "Invalid subscription Cron: "},
	{"Cron 表达式无效: ", "Invalid Cron expression: "},
	{"目录不存在或不可读: ", "Directory does not exist or is unreadable: "},
	{"删除失败（仅支持删除文件或空目录）: ", "Delete failed (only files or empty directories supported): "},
	{"读取备份目标失败: ", "Failed to read backup target: "},
	{"拉取远程文件失败: ", "Failed to fetch remote file: "},
	{"远程返回 HTTP ", "Remote returned HTTP "},
	{"读取 Bot 配置失败: ", "Failed to read Bot config: "},
	{"无法连接 Telegram（检查网络/代理）: ", "Cannot connect to Telegram (check network/proxy): "},
	{"Telegram 返回错误：", "Telegram API error: "},
	{"获取公网 IP 失败: ", "Failed to detect public IP: "},
	{"已更新为 ", "Updated to "},
	{"已是最新 ", "Up to date "},
	{"记录已是最新 ", "Record up to date "},
	{"cloudflare 响应解析失败: ", "Failed to parse Cloudflare response: "},
	{"响应不是合法 IP: ", "Response is not a valid IP: "},
	{"写入失败: ", "Write failed: "},
	{"读取失败: ", "Read failed: "},
	{"解析失败: ", "Parse failed: "},
	{"创建失败: ", "Create failed: "},
	{"保存失败: ", "Save failed: "},
	{"删除失败: ", "Delete failed: "},
	{"连接失败: ", "Connection failed: "},
	{"启动失败: ", "Start failed: "},
	{"更新失败: ", "Update failed: "},
	{"DNS 解析失败: ", "DNS lookup failed: "},
	{"IANA WHOIS 查询失败: ", "IANA WHOIS query failed: "},
	{"启动 ssh 失败: ", "Failed to start ssh: "},
	{"生成隧道密钥失败（需要 openssh-client 的 ssh-keygen）: ", "Failed to generate tunnel key (requires ssh-keygen from openssh-client): "},
	{"otpauth URI 解析失败: ", "Failed to parse otpauth URI: "},
	{"加密便签 ", "Encrypted Paste "},
	{"构造请求失败: ", "Failed to build request: "},
	{"请求失败: ", "Request failed: "},
	{"XML 解析失败: ", "XML parse failed: "},
	{"读取 rss.json 失败: ", "Failed to read rss.json: "},
	{"rss.json 损坏: ", "rss.json is corrupted: "},
	{"创建数据目录失败: ", "Failed to create data directory: "},
	{"写入 rss.json 失败: ", "Failed to write rss.json: "},
	{"替换 rss.json 失败: ", "Failed to replace rss.json: "},
	{"URL 无效: ", "Invalid URL: "},
	{"编码失败: ", "Encode failed: "},
	{"同步失败: ", "Sync failed: "},
	{"关闭失败: ", "Close failed: "},
	{"输出校验失败: ", "Output validation failed: "},
	{"输入目录无效: ", "Invalid input directory: "},
	{"创建临时输出失败: ", "Failed to create temp output: "},
	{"X (Twitter) 解析失败: ", "X (Twitter) parse failed: "},
	{"X 推文不可用: ", "X post unavailable: "},
	{"X 推文 ", "X Post "},
	{"抖音分享页 HTTP ", "Douyin share page HTTP "},
	{"解析抖音 _ROUTER_DATA 失败: ", "Failed to parse Douyin _ROUTER_DATA: "},
	{"抖音 Web API HTTP ", "Douyin Web API HTTP "},
	{"抖音作品 ", "Douyin Post "},
	{"清晰度 ", "Quality "},
	{"[订阅] ", "[Sub] "},
	{"下载: ", "Download: "},
	{"网页终端: ", "Web Terminal: "},
}

type regexRule struct {
	re   *regexp.Regexp
	repl string
}

var regexRules = []regexRule{
	{regexp.MustCompile(`^文件过大（单文件上限 (\d+) MiB）$`), "File too large (max $1 MiB per file)"},
	{regexp.MustCompile(`^尝试次数过多，请 (\d+) 秒后重试$`), "Too many attempts; please retry in $1 seconds"},
	{regexp.MustCompile(`^不支持的任务类型 (.+)$`), "Unsupported task kind $1"},
	{regexp.MustCompile(`^环境变量 (\S+) 已存在（可直接编辑或批量导入覆盖）$`), "Environment variable $1 already exists (edit or use bulk import to overwrite)"},
	{regexp.MustCompile(`^变量名 (\S+) 已被占用$`), "Variable name $1 is already in use"},
	{regexp.MustCompile(`^记录 (\S+) 不属于根域名 (\S+)$`), "Record $1 does not belong to zone $2"},
	{regexp.MustCompile(`^Cloudflare 账号下找不到 (\S+) 所属的 Zone（请检查域名或填写根域名）$`), "Could not find Cloudflare zone for $1 (check domain or specify root zone)"},
	{regexp.MustCompile(`^已更新 (\S+) (\S+): (.+) → (.+)$`), "Updated $1 $2: $3 -> $4"},
	{regexp.MustCompile(`^已新增 (\S+) (\S+) → (.+)$`), "Created $1 $2 -> $3"},
	{regexp.MustCompile(`^记录数超过上限 (\d+)$`), "Record count exceeds limit ($1)"},
	{regexp.MustCompile(`^记录 (.+) 类型仅支持 A 或 AAAA$`), "Record $1 type must be A or AAAA"},
	{regexp.MustCompile(`^记录名 (.+) 不是合法域名$`), "Record name $1 is not a valid domain"},
	{regexp.MustCompile(`^根域名 (.+) 不合法$`), "Invalid root zone $1"},
	{regexp.MustCompile(`^重复记录 (\S+) (\S+)$`), "Duplicate record $1 $2"},
	{regexp.MustCompile(`^不支持的服务商 (.+)$`), "Unsupported provider $1"},
	{regexp.MustCompile(`^返回地址 (\S+) 不是公网 (\S+) 地址$`), "Returned address $1 is not a public $2 address"},
	{regexp.MustCompile(`^磁盘可用空间不足（剩余 ([^，]+)，安全水位 (\d+) MiB）$`), "Insufficient free disk space ($1 free; minimum reserve is $2 MiB)"},
	{regexp.MustCompile(`^文件超过大小或磁盘余量限制（上限 ([^）]+)）$`), "File exceeds size or free disk limit (max $1)"},
	{regexp.MustCompile(`^不支持的动作类型 (.+)$`), "Unsupported action type $1"},
	{regexp.MustCompile(`^Webhook 数量已达上限 (\d+)$`), "Webhook limit reached ($1)"},
	{regexp.MustCompile(`^监控目标已达上限 (\d+) 个$`), "Monitor target limit reached ($1)"},
	{regexp.MustCompile(`^主机数量须为 1\.\.(\d+)$`), "Host count must be 1..$1"},
	{regexp.MustCompile(`^端口数量须为 1\.\.(\d+)$`), "Port count must be 1..$1"},
	{regexp.MustCompile(`^无效主机: (.+)$`), "Invalid host: $1"},
	{regexp.MustCompile(`^连接 (\S+) 失败: (.+)$`), "Failed to connect to $1: $2"},
	{regexp.MustCompile(`^便签内容超过 (\d+) KiB 上限$`), "Paste content exceeds $1 KiB limit"},
	{regexp.MustCompile(`^便签数量已达上限 (\d+)，请先清理$`), "Paste limit reached ($1); please clean up old pastes"},
	{regexp.MustCompile(`^参数名 (.+) 不合法（仅允许字母开头\+字母数字下划线）$`), "Invalid field key $1 (must start with a letter and use letters, digits, or underscores)"},
	{regexp.MustCompile(`^不是有效的 RSS/Atom 订阅源（根元素 <([^>]+)>）$`), "Not a valid RSS/Atom feed (root element <$1>)"},
	{regexp.MustCompile(`^不支持的 XML 字符集 (.+)（请使用 UTF-8 订阅源）$`), "Unsupported XML charset $1 (please use UTF-8 feeds)"},
	{regexp.MustCompile(`^rss\.json 版本 (\d+) 高于当前支持的 (\d+)$`), "rss.json version $1 is newer than supported version $2"},
	{regexp.MustCompile(`^订阅源数量已达上限 (\d+)$`), "Feed limit reached ($1)"},
	{regexp.MustCompile(`^匹配到 (\d+) 个订阅源，请使用更长的 ID 前缀$`), "Matched $1 feeds; please use a longer ID prefix"},
	{regexp.MustCompile(`^未找到订阅源 (.+)$`), "Feed $1 not found"},
	{regexp.MustCompile(`^未找到条目 (.+)$`), "Item $1 not found"},
	{regexp.MustCompile(`^匹配到 (\d+) 条，请使用更长的 ID 前缀$`), "Matched $1 items; please use a longer ID prefix"},
	{regexp.MustCompile(`^短链数量已达上限 (\d+)$`), "Shortlink limit reached ($1)"},
	{regexp.MustCompile(`^不支持的 TOTP 哈希算法 (\S+)（支持 SHA1/SHA256）$`), "Unsupported TOTP hash algorithm $1 (supported: SHA1/SHA256)"},
	{regexp.MustCompile(`^主密码长度至少 (\d+) 个字符$`), "Master password must be at least $1 characters"},
	{regexp.MustCompile(`^新主密码长度至少 (\d+) 个字符$`), "New master password must be at least $1 characters"},
	{regexp.MustCompile(`^图片 (\S+) (\d+x\d+)（([^）]+)）超过安全上限 ([^（]+)（64 MiB 机器解码内存限制；可用 --max-pixels 调高，硬上限 JPEG 16 MP / PNG 8 MP）$`), "Image $1 ($2, $3) exceeds safety limit $4 (64 MiB memory guard; adjust with --max-pixels, hard cap JPEG 16 MP / PNG 8 MP)"},
	{regexp.MustCompile(`^无法识别图片格式 ([^:]+): (.+)$`), "Unrecognized image format $1: $2"},
	{regexp.MustCompile(`^--max-pixels (\d+) 超过 (\S+) 硬上限 (\d+)（64 MiB 机器安全线）$`), "--max-pixels $1 exceeds $2 hard cap $3 (64 MiB memory guard)"},
	{regexp.MustCompile(`^不支持的输出格式 (.+)（仅支持 jpeg/png）$`), "Unsupported output format $1 (only jpeg/png supported)"},
	{regexp.MustCompile(`^尺寸参数 (\d+) 过大（上限 (\d+)）$`), "Dimension $1 is too large (max $2)"},
	{regexp.MustCompile(`^quality 必须在 1\.\.100 之间（当前 (\d+)）$`), "quality must be between 1 and 100 (got $1)"},
	{regexp.MustCompile(`^输出尺寸 (\d+x\d+)（([^）]+)）超过安全上限 ([^，]+)，请降低 --width/--height/--max$`), "Output dimensions $1 ($2) exceed safety limit $3; reduce --width/--height/--max"},
	{regexp.MustCompile(`^解码失败 ([^:]+): (.+)$`), "Decode failed for $1: $2"},
	{regexp.MustCompile(`^重命名到 (\S+) 失败: (.+)$`), "Failed to rename to $1: $2"},
	{regexp.MustCompile(`^输入 (\S+) 不是目录$`), "Input $1 is not a directory"},
	{regexp.MustCompile(`^Bilibili view API code=(-?\d+) message=(.*) \(可能视频已删除、地区限制或风控\)$`), "Bilibili view API code=$1 message=$2 (video may be deleted, region-locked, or rate-limited)"},
	{regexp.MustCompile(`^全平台兼容 · 视频流\+([^音]+)音轨\((\d+)\) 无转码合并$`), "Universal · Video + $1 audio ($2) remux"},
	{regexp.MustCompile(`^高阶编码 ([^（]+)（浏览器预览可看；Windows 自带播放器可能需 VLC/扩展）$`), "Advanced codec $1 (previewable in browser; VLC/codec pack recommended locally)"},
	{regexp.MustCompile(`^高阶编码 ([^（]+)（浏览器预览可看；Windows 自带播放器缺解码器会黑屏仅音频，请用 VLC/PotPlayer 或装扩展）$`), "Advanced codec $1 (previewable in browser; use VLC/PotPlayer or system codec pack locally)"},
	{regexp.MustCompile(`^(.+) · ([^+]+)\+AAC MP4 实时合并$`), "$1 · $2+AAC MP4 Live Mux"},
	{regexp.MustCompile(`^(.+) · 单文件 ([A-Z0-9]+) \(自带声音\)$`), "$1 · Single $2 (with audio)"},
	{regexp.MustCompile(`^纯音频 · AAC (\d+) kbps \(m4a\)$`), "Audio only · AAC $1 kbps (m4a)"},
	{regexp.MustCompile(`^(.+) · 纯视频流 (\S+) \(无声\)$`), "$1 · Video only $2 (muted)"},
	{regexp.MustCompile(`^抖音解析失败: (.+)（作品可能已删除、设为私密或需在设置填入抖音 Cookie）$`), "Douyin parse failed: $1 (post may be deleted, private, or require Douyin Cookie in Settings)"},
	{regexp.MustCompile(`^(.+) 的抖音作品$`), "$1's Douyin Post"},
	{regexp.MustCompile(`^\[图 (\d+)\] 高清无水印原图(.*)$`), "[Photo $1] Original HD (no watermark)$2"},
	{regexp.MustCompile(`^抖音无水印 MP4 · (\d+) kbps$`), "Douyin no-watermark MP4 · $1 kbps"},
	{regexp.MustCompile(`^(.+) 无水印 · 单文件 MP4$`), "$1 No-Watermark · Single MP4"},
	{regexp.MustCompile(`^纯音频 · 原声音乐 \(([^)]+)\)$`), "Audio only · Original Soundtrack ($1)"},
	{regexp.MustCompile(`^Instagram 解析失败: (.+)（若服务器 IP 被 Meta 限流或帖子需登录，请在「设置 → Instagram Cookie」填入 sessionid Cookie 或切换下载代理）$`), "Instagram parse failed: $1 (add sessionid in Settings → Instagram Cookie or use a proxy if rate-limited)"},
	{regexp.MustCompile(`^无法获取 Instagram 用户 @(\S+) 编号（Cookie 可能已失效）$`), "Failed to resolve Instagram user @$1 (cookie may have expired)"},
	{regexp.MustCompile(`^该 Instagram 内容受限制 \(([^)]+)\)；请在面板「设置 → Instagram Cookie」填写含 sessionid 的 Cookie 后重试$`), "Instagram content restricted ($1); add sessionid in Settings → Instagram Cookie and retry"},
	{regexp.MustCompile(`^Instagram 高清 DASH · (\d+) kbps$`), "Instagram HD DASH · $1 kbps"},
	{regexp.MustCompile(`^Instagram 高清原画 MP4 \(无音轨\) · (\d+) kbps$`), "Instagram HD original MP4 (no audio) · $1 kbps"},
	{regexp.MustCompile(`^(.+) 的推文$`), "$1's Post"},
	{regexp.MustCompile(`^该 X 推文不可用 \(([^)]+)\)$`), "This X post is unavailable ($1)"},
	{regexp.MustCompile(`^YouTube 暂时被 Google 风控（当前出口 IP 触发 bot 校验或签名 403），通常 1–2 分钟后自动恢复，请稍后重试；也可在设置中填写 YouTube PO Token / Cookie 或配置干净代理: (.+)$`), "YouTube temporarily rate-limited by Google (bot check or 403 signature); retry in 1–2 min or configure YouTube PO Token / Cookie / proxy in Settings: $1"},
	{regexp.MustCompile(`^Google GVS 风控在 ([\d.]+) MiB 处阻断匿名拉取（HTTP 403，刷新直链后仍被拒）；请在面板「设置 → YouTube PO Token」填写有效 PO Token 或切换干净代理 IP 后重试: (.+)$`), "Google GVS blocked anonymous fetch at $1 MiB (HTTP 403 after URL refresh); set a valid YouTube PO Token or clean proxy IP in Settings: $2"},
	{regexp.MustCompile(`^NanoEngine 订阅摘要（共 (\d+) 条，自 ([^起]+) 起）`), "NanoEngine RSS Digest ($1 items, since $2)"},
	{regexp.MustCompile(`^NanoEngine 订阅摘要（共 (\d+) 条）`), "NanoEngine RSS Digest ($1 items)"},
}

var fragmentReplacer = strings.NewReplacer(
	"[受限: Google 匿名 GVS 仅放行前段，完整下载需 PO Token]", "[Limited: Google GVS allows preview only; PO Token required for full download]",
	"(前段可用但后段 403/GVS 限流)", "(preview OK, later segments 403/GVS throttled)",
	"(OK 但媒体直链 403，需换签名)", "(OK, media URL 403, signature refresh needed)",
	", 可用直链", ", usable streams=",
	"[项 ", "[Item ",
	"[视频 ", "[Video ",
	"[图片 ", "[Photo ",
	"动图 ", "GIF ",
	"标准单文件", "Standard",
	"高清 · ", "HD · ",
	"高清原画 · 单文件 MP4", "Original HD · Single MP4",
	" · 单文件 MP4 (自带声音)", " · Single MP4 (with audio)",
	"高清原图", "Original HD Photo",
	"HLS 流式视频 (.ts)", "HLS Stream Video (.ts)",
	"8K 超高清", "8K UHD",
	"4K 超清", "4K UHD",
	"1080P 60帧", "1080p 60fps",
	"1080P 高码率", "1080p High Bitrate",
	"1080P 高清", "1080p HD",
	"720P 60帧", "720p 60fps",
	"720P 高清", "720p HD",
	"480P 清晰", "480p SD",
	"360P 流畅", "360p Low",
	"（仅显示最新 ", " (showing latest ",
	" 条）", " items)",
	"，并已向 Chat ID 发送测试消息（请去 Telegram 查收）", ", and sent a test message to your Chat ID (check Telegram)",
	"Token 有效，Bot 是 @", "Token valid, Bot is @",
)

// Translate translates a Chinese server message to English when lang is "en".
// Pure ASCII strings or Chinese mode return immediately with zero allocations.
func Translate(lang, s string) string {
	if !IsEN(lang) || s == "" || !HasCJK(s) {
		return s
	}
	if en, ok := exactZH2EN[s]; ok {
		return en
	}
	for _, pr := range prefixRules {
		if strings.HasPrefix(s, pr.zh) {
			rest := s[len(pr.zh):]
			return pr.en + Translate(lang, rest)
		}
	}
	out := s
	for _, rr := range regexRules {
		if rr.re.MatchString(out) {
			out = rr.re.ReplaceAllString(out, rr.repl)
		}
	}
	if HasCJK(out) {
		out = fragmentReplacer.Replace(out)
	}
	// If nested sub-expressions remain (e.g. wrapped Go errors), re-run regex pass once.
	if out != s && HasCJK(out) {
		if en, ok := exactZH2EN[out]; ok {
			return en
		}
		for _, rr := range regexRules {
			if rr.re.MatchString(out) {
				out = rr.re.ReplaceAllString(out, rr.repl)
			}
		}
	}
	return out
}
