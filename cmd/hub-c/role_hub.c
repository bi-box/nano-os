/* NanoEngine All-in-One Always-on C Core (~80 KiB static musl ELF, ~120 KiB RSS, <1 MiB cgroup):
 * Unifies 6 instant zero-Go-RAM panels inside ONE process with 0ms client-side SPA transitions:
 *   1. Overview & Live Bento Telemetry (SVG sparklines + memory donut + 24x7 hub)
 *   2. Real-time System Monitor, /proc Process Manager & Live Logs
 *   3. Zero-copy sendfile() + 64K Streaming Upload File Manager & Editor
 *   4. 24x7 Shortlinks + Zero-Go Markdown Static Blog Publisher
 *   5. Native C Sandbox Web Shell (0 Go RAM)
 *   6. Native C Non-blocking TCP/DNS Probe & Dev Swiss Army Knife
 * Plus 1-click single-process execve launch into the shared on-demand Go engine (tasks/media/vault/ops/studio/full).
 */
#include "core.h"
#include "ui_html_gz.h"

#include <stdio.h>
#include <string.h>

static int guarded_files_upload(const char *method, const char *path) {
    return module_enabled("files") && mod_files_is_upload(method, path);
}

static int all_c_handler(int fd, const req_t *r) {
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/hub/state") == 0) {
        int64_t cur = 0, max = 0;
        int is_cg = 0;
        read_mem_overview(&cur, &max, &is_cg);
        char em_esc[256];
        json_escape(enabled_modules_str(), em_esc, sizeof em_esc);
        const char *mods_json = g_req_en
            ? "{\"key\":\"sys\",\"tier\":\"c\",\"name\":\"System Monitor\",\"desc\":\"Live CPU / cgroup telemetry / /proc processes / logs\"},"
              "{\"key\":\"files\",\"tier\":\"c\",\"name\":\"Zero-Copy Files\",\"desc\":\"sendfile download / 64K streaming upload / online editor\"},"
              "{\"key\":\"publish\",\"tier\":\"c\",\"name\":\"Shortlinks & Blog\",\"desc\":\"24×7 shortlinks / zero-Go static blog / dev utilities\"},"
              "{\"key\":\"shell\",\"tier\":\"c\",\"name\":\"Fast Terminal\",\"desc\":\"Native C sandbox shell · zero Go RAM instant response\"},"
              "{\"key\":\"net\",\"tier\":\"c\",\"name\":\"Network Probe\",\"desc\":\"Non-blocking TCP latency / DNS lookup / codec & password kit\"},"
              "{\"key\":\"tasks\",\"tier\":\"go\",\"name\":\"Task Scheduler\",\"desc\":\"5/6-field Cron / sandbox scripts / repo sync / env vars / logs\"},"
              "{\"key\":\"media\",\"tier\":\"go\",\"name\":\"Media Engine\",\"desc\":\"Bilibili / YouTube / HLS(AES-128) streaming & WebDAV / S3 push\"},"
              "{\"key\":\"vault\",\"tier\":\"go\",\"name\":\"Password Vault\",\"desc\":\"AES-256-GCM vault / zero-alloc TOTP / burn-after-read pastes\"},"
              "{\"key\":\"ops\",\"tier\":\"go\",\"name\":\"Ops & Network\",\"desc\":\"Uptime / DDNS / TCP trace & port matrix / speedtest / S3 / tunnel\"},"
              "{\"key\":\"studio\",\"tier\":\"go\",\"name\":\"Content & Plugins\",\"desc\":\"Streaming RSS / YCbCr image optimizer / Webhooks / plugins / TG Bot\"},"
              "{\"key\":\"full\",\"tier\":\"go\",\"name\":\"Full Workspace\",\"desc\":\"Single shared process · all 20+ modules in one screen\"}"
            : "{\"key\":\"sys\",\"tier\":\"c\",\"name\":\"系统监控\",\"desc\":\"实时 CPU / cgroup 波形 / /proc 进程查杀 / 服务日志\"},"
              "{\"key\":\"files\",\"tier\":\"c\",\"name\":\"零拷贝文件\",\"desc\":\"sendfile 下载 / 64K 流式上传 / 在线编辑器 / 目录管理\"},"
              "{\"key\":\"publish\",\"tier\":\"c\",\"name\":\"短链与博客\",\"desc\":\"24×7 短链跳转 / 零 Go 静态博客 / 浏览器极客工具箱\"},"
              "{\"key\":\"shell\",\"tier\":\"c\",\"name\":\"极速终端\",\"desc\":\"纯 C 沙箱直连 Shell · 零 Go 内存毫秒响应\"},"
              "{\"key\":\"net\",\"tier\":\"c\",\"name\":\"网络探针\",\"desc\":\"非阻塞 TCP 延迟 / DNS 解析 / 编解码与密码生成\"},"
              "{\"key\":\"tasks\",\"tier\":\"go\",\"name\":\"定时任务\",\"desc\":\"5/6 位 Cron / 沙箱脚本 / 订阅拉库 / 环境变量 / 日志\"},"
              "{\"key\":\"media\",\"tier\":\"go\",\"name\":\"媒体引擎\",\"desc\":\"B站 / YouTube / HLS(AES-128) 实时流与 WebDAV / S3 零盘搬运\"},"
              "{\"key\":\"vault\",\"tier\":\"go\",\"name\":\"密码保险柜\",\"desc\":\"AES-256-GCM 密码库 / 零分配 TOTP / 阅后即焚加密便签\"},"
              "{\"key\":\"ops\",\"tier\":\"go\",\"name\":\"运维网络\",\"desc\":\"Uptime / DDNS / TCP 路由与端口矩阵 / 测速 / S3 备份 / 隧道\"},"
              "{\"key\":\"studio\",\"tier\":\"go\",\"name\":\"内容与插件\",\"desc\":\"流式 RSS / YCbCr 图片工坊 / Webhook / CLI 插件 / TG Bot\"},"
              "{\"key\":\"full\",\"tier\":\"go\",\"name\":\"全功能工作台\",\"desc\":\"单进程全 20+ 模块同屏一站式运行\"}";
        char b[3072];
        snprintf(b, sizeof b,
            "{\"version\":\"" NANO_VERSION "\",\"engine\":\"nano-os-c\",\"lang\":\"%s\",\"enabled_modules\":\"%s\",\"mem_scope\":\"%s\",\"mem_limit_mb\":%lld,\"uptime_sec\":%lld,\"active\":\"\","
            "\"idle_sec\":%lld,\"hub_rss_bytes\":%lld,\"cgroup_current\":%lld,"
            "\"cgroup_max\":%lld,\"next_wake_unix\":%lld,\"wake_runs\":%lld,"
            "\"shortlink_count\":%d,\"site_ready\":%s,\"modules\":[%s]}",
            g_req_en ? "en" : "zh",
            em_esc, is_cg ? "cgroup" : "system", (long long)read_mem_limit_mb(),
            (long long)hub_uptime_sec(), (long long)g_idle_sec, (long long)self_rss_bytes(),
            (long long)cur, (long long)max, (long long)read_next_wake(), (long long)wake_runs_count(),
            count_shortlinks(), site_is_ready() ? "true" : "false", mods_json);
        send_json(fd, 200, b, NULL);
        return 1;
    }
    if (strcmp(r->path, "/api/sys/metrics") == 0) {
        if (mod_sys_handler(fd, r)) return 1;
    }
    if (strncmp(r->path, "/api/sys/", 9) == 0) {
        if (!module_enabled("sys")) { send_err(fd, 403, L("系统监控模块未安装", "System monitor module not installed")); return 1; }
        if (mod_sys_handler(fd, r)) return 1;
    }
    if (strncmp(r->path, "/api/fm/", 8) == 0) {
        if (!module_enabled("files")) { send_err(fd, 403, L("文件管理模块未安装", "File manager module not installed")); return 1; }
        if (mod_files_handler(fd, r)) return 1;
    }
    if (strncmp(r->path, "/api/pub/", 9) == 0) {
        if (!module_enabled("publish")) { send_err(fd, 403, L("短链博客模块未安装", "Shortlinks & blog module not installed")); return 1; }
        if (mod_publish_handler(fd, r)) return 1;
    }
    if (strcmp(r->path, "/api/c/exec") == 0) {
        if (!module_enabled("shell")) { send_err(fd, 403, L("终端模块未安装", "Terminal module not installed")); return 1; }
        if (mod_shell_net_handler(fd, r)) return 1;
    }
    if (strcmp(r->path, "/api/c/probe") == 0) {
        if (!module_enabled("net")) { send_err(fd, 403, L("网络探针模块未安装", "Network probe module not installed")); return 1; }
        if (mod_shell_net_handler(fd, r)) return 1;
    }
    return 0;
}

int main(int argc, char **argv) {
    mod_sys_init();
    return core_run_gz(argc, argv, "hub", ui_html_gz, ui_html_gz_len, guarded_files_upload, all_c_handler);
}
