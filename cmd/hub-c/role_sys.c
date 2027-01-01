/* NanoEngine C Micro-Panel: Real-time System Monitor, Process Manager & Log Viewer (~65 KiB ELF, ~140 KiB RSS). */
#define _GNU_SOURCE
#include "core.h"

#include <ctype.h>
#include <dirent.h>
#include <fcntl.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <unistd.h>

static uint64_t g_prev_idle = 0, g_prev_total = 0;

static int read_cpu_pct_x10(void) {
    char b[512];
    if (read_file("/proc/stat", b, sizeof b) < 0) return 0;
    if (strncmp(b, "cpu ", 4) != 0) return 0;
    const char *p = b + 4;
    uint64_t vals[8] = {0};
    for (int i = 0; i < 8; i++) {
        while (*p == ' ') p++;
        if (!isdigit((unsigned char)*p)) break;
        vals[i] = strtoull(p, (char **)&p, 10);
    }
    uint64_t idle = vals[3] + vals[4];
    uint64_t total = 0;
    for (int i = 0; i < 8; i++) total += vals[i];
    int pct = 0;
    if (g_prev_total > 0 && total > g_prev_total) {
        uint64_t dt = total - g_prev_total;
        uint64_t di = idle >= g_prev_idle ? (idle - g_prev_idle) : 0;
        if (dt > 0) pct = (int)(((dt - di) * 1000) / dt);
    }
    g_prev_idle = idle;
    g_prev_total = total;
    return pct;
}

static int64_t parse_kv_line(const char *buf, const char *key) {
    size_t klen = strlen(key);
    const char *p = buf;
    while (*p) {
        if (strncmp(p, key, klen) == 0 && (p[klen] == ' ' || p[klen] == '\t')) {
            return strtoll(p + klen + 1, NULL, 10);
        }
        const char *nl = strchr(p, '\n');
        if (!nl) break;
        p = nl + 1;
    }
    return 0;
}

static void read_net_totals(uint64_t *rx, uint64_t *tx) {
    *rx = 0; *tx = 0;
    char b[4096];
    if (read_file("/proc/net/dev", b, sizeof b) < 0) return;
    const char *p = b;
    while (*p) {
        const char *nl = strchr(p, '\n');
        const char *colon = strchr(p, ':');
        if (colon && (!nl || colon < nl)) {
            const char *name = p;
            while (*name == ' ') name++;
            if (strncmp(name, "lo:", 3) != 0) {
                const char *q = colon + 1;
                uint64_t nums[10] = {0};
                for (int i = 0; i < 10; i++) {
                    while (*q == ' ' || *q == '\t') q++;
                    if (!isdigit((unsigned char)*q)) break;
                    nums[i] = strtoull(q, (char **)&q, 10);
                }
                *rx += nums[0];
                *tx += nums[8];
            }
        }
        if (!nl) break;
        p = nl + 1;
    }
}

static void handle_metrics(int fd) {
    int64_t cur = 0, max = 0, high = 0;
    int is_cg = 0;
    read_mem_overview(&cur, &max, &is_cg);
    char cgdir[512] = "", fpath[640], mstat[4096] = "", mev[512] = "", load[128] = "", up[64] = "";
    int has_cg = resolve_cgroup_v2_mem_limit(cgdir, NULL, NULL);
    if (!has_cg) has_cg = resolve_cgroup_v2_dir(cgdir);
    if (has_cg) {
        snprintf(fpath, sizeof fpath, "%s/memory.high", cgdir);
        high = read_long_file(fpath);
        snprintf(fpath, sizeof fpath, "%s/memory.stat", cgdir);
        (void)read_file(fpath, mstat, sizeof mstat);
        snprintf(fpath, sizeof fpath, "%s/memory.events", cgdir);
        (void)read_file(fpath, mev, sizeof mev);
    }
    (void)read_file("/proc/loadavg", load, sizeof load);
    (void)read_file("/proc/uptime", up, sizeof up);
    char *nl = strpbrk(load, "\r\n"); if (nl) *nl = '\0';
    int64_t sys_up = strtoll(up, NULL, 10);

    struct statvfs sv;
    uint64_t disk_total = 0, disk_free = 0;
    if (statvfs(g_data, &sv) == 0) {
        disk_total = (uint64_t)sv.f_blocks * (uint64_t)sv.f_frsize;
        disk_free = (uint64_t)sv.f_bavail * (uint64_t)sv.f_frsize;
    }
    uint64_t rx = 0, tx = 0;
    read_net_totals(&rx, &tx);

    char load_esc[160], em_esc[256];
    json_escape(load, load_esc, sizeof load_esc);
    json_escape(enabled_modules_str(), em_esc, sizeof em_esc);
    char out[2560];
    snprintf(out, sizeof out,
        "{\"role\":\"sys\",\"version\":\"" NANO_VERSION "\",\"lang\":\"%s\",\"enabled_modules\":\"%s\",\"shortlink_count\":%d,\"site_ready\":%s,"
        "\"mem_scope\":\"%s\",\"mem_limit_mb\":%lld,\"self_rss\":%lld,\"cpu_x10\":%d,"
        "\"cgroup_cur\":%lld,\"cgroup_max\":%lld,\"cgroup_high\":%lld,"
        "\"anon\":%lld,\"file\":%lld,\"dirty\":%lld,\"shmem\":%lld,\"slab\":%lld,"
        "\"ev_high\":%lld,\"ev_max\":%lld,\"ev_oom\":%lld,\"ev_oom_kill\":%lld,"
        "\"disk_total\":%llu,\"disk_free\":%llu,\"net_rx\":%llu,\"net_tx\":%llu,"
        "\"load\":\"%s\",\"sys_uptime\":%lld,\"panel_uptime\":%lld,\"self_pid\":%d}",
        g_req_en ? "en" : "zh",
        em_esc, count_shortlinks(), site_is_ready() ? "true" : "false",
        is_cg ? "cgroup" : "system", (long long)read_mem_limit_mb(),
        (long long)self_rss_bytes(), read_cpu_pct_x10(),
        (long long)cur, (long long)max, (long long)high,
        (long long)parse_kv_line(mstat, "anon"),
        (long long)parse_kv_line(mstat, "file"),
        (long long)parse_kv_line(mstat, "file_dirty"),
        (long long)parse_kv_line(mstat, "shmem"),
        (long long)parse_kv_line(mstat, "slab"),
        (long long)parse_kv_line(mev, "high"),
        (long long)parse_kv_line(mev, "max"),
        (long long)parse_kv_line(mev, "oom"),
        (long long)parse_kv_line(mev, "oom_kill"),
        (unsigned long long)disk_total, (unsigned long long)disk_free,
        (unsigned long long)rx, (unsigned long long)tx,
        load_esc, (long long)sys_up, (long long)hub_uptime_sec(), (int)getpid());
    send_json(fd, 200, out, NULL);
}

static void handle_procs(int fd) {
    DIR *dir = opendir("/proc");
    if (!dir) { send_err(fd, 500, "cannot open /proc"); return; }
    size_t cap = 32768;
    char *buf = malloc(cap);
    if (!buf) { closedir(dir); send_err(fd, 500, "oom"); return; }
    size_t pos = (size_t)snprintf(buf, cap, "{\"procs\":[");
    int first = 1, count = 0;
    long page_sz = sysconf(_SC_PAGESIZE);
    if (page_sz <= 0) page_sz = 4096;

    struct dirent *de;
    while ((de = readdir(dir)) != NULL && count < 96) {
        if (!isdigit((unsigned char)de->d_name[0])) continue;
        int pid = atoi(de->d_name);
        if (pid <= 0) continue;
        char spath[64], sbuf[1024];
        snprintf(spath, sizeof spath, "/proc/%d/stat", pid);
        if (read_file(spath, sbuf, sizeof sbuf) <= 0) continue;
        char *lp = strchr(sbuf, '(');
        char *rp = strrchr(sbuf, ')');
        if (!lp || !rp || rp <= lp) continue;
        char comm[64];
        size_t clen = (size_t)(rp - lp - 1);
        if (clen >= sizeof comm) clen = sizeof comm - 1;
        memcpy(comm, lp + 1, clen);
        comm[clen] = '\0';

        /* Fields after ') ': 1=state, 2=ppid, ..., 22=rss(pages) */
        const char *p = rp + 2;
        char state = *p ? *p : '?';
        int ppid = 0;
        long rss_pages = 0;
        int field = 1;
        while (*p) {
            while (*p == ' ') p++;
            if (!*p) break;
            if (field == 2) ppid = atoi(p);
            else if (field == 22) { rss_pages = strtol(p, NULL, 10); break; }
            while (*p && *p != ' ') p++;
            field++;
        }

        char cmd[128] = "";
        snprintf(spath, sizeof spath, "/proc/%d/cmdline", pid);
        int cfd = open(spath, O_RDONLY | O_CLOEXEC);
        if (cfd >= 0) {
            ssize_t cn = read(cfd, cmd, sizeof cmd - 1);
            close(cfd);
            if (cn > 0) {
                for (ssize_t i = 0; i < cn; i++) if (cmd[i] == '\0') cmd[i] = ' ';
                while (cn > 0 && cmd[cn - 1] == ' ') cn--;
                cmd[cn] = '\0';
            }
        }
        char cesc[128], cmdesc[256];
        json_escape(comm, cesc, sizeof cesc);
        json_escape(cmd[0] ? cmd : comm, cmdesc, sizeof cmdesc);
        if (pos + 400 >= cap) break;
        pos += (size_t)snprintf(buf + pos, cap - pos,
            "%s{\"pid\":%d,\"ppid\":%d,\"state\":\"%c\",\"rss\":%lld,\"comm\":\"%s\",\"cmd\":\"%s\"}",
            first ? "" : ",", pid, ppid, state, (long long)rss_pages * (long long)page_sz, cesc, cmdesc);
        first = 0;
        count++;
    }
    closedir(dir);
    pos += (size_t)snprintf(buf + pos, cap - pos, "]}");
    send_reply(fd, 200, "application/json; charset=utf-8", NULL, buf, pos);
    free(buf);
}

static void handle_kill(int fd, const req_t *r) {
    int pid = json_int_field(r->body, "pid");
    int sig = json_int_field(r->body, "sig");
    if (sig != SIGKILL) sig = SIGTERM;
    if (pid <= 1 || pid == (int)getpid()) {
        send_err(fd, 400, L("拒绝终止 PID 1 或当前面板进程", "Refusing to terminate PID 1 or current panel process"));
        return;
    }
    if (kill((pid_t)pid, sig) != 0) {
        send_err(fd, 400, L("发送信号失败（进程可能已退出）", "Failed to send signal (process may have exited)"));
        return;
    }
    send_json(fd, 200, "{\"ok\":true}", NULL);
}

static void handle_log_tail(int fd, const req_t *r) {
    char which[64] = "";
    (void)query_param(r->query, "file", which, sizeof which);
    char path[512];
    if (which[0] == '\0' || strcmp(which, "nano") == 0) {
        snprintf(path, sizeof path, "/var/log/nano.log");
    } else if (safe_rel_path(which) && !strchr(which, '/')) {
        snprintf(path, sizeof path, "%s/logs/%s", g_data, which);
    } else {
        send_err(fd, 400, L("非法日志文件名", "Invalid log filename"));
        return;
    }
    int lfd = open(path, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (lfd < 0) { send_json(fd, 200, L("{\"text\":\"(日志文件不存在或为空)\"}", "{\"text\":\"(log file does not exist or is empty)\"}"), NULL); return; }
    struct stat st;
    if (fstat(lfd, &st) < 0 || !S_ISREG(st.st_mode)) { close(lfd); send_err(fd, 404, "not file"); return; }
    off_t want = 16384;
    if (st.st_size > want) (void)lseek(lfd, st.st_size - want, SEEK_SET);
    char *raw = malloc(16385);
    char *esc = malloc(49152);
    if (!raw || !esc) { free(raw); free(esc); close(lfd); send_err(fd, 500, "oom"); return; }
    ssize_t n = read(lfd, raw, 16384);
    (void)posix_fadvise(lfd, 0, 0, POSIX_FADV_DONTNEED);
    close(lfd);
    if (n < 0) n = 0;
    raw[n] = '\0';
    json_escape(raw, esc, 49000);
    size_t jcap = strlen(esc) + 64;
    char *out = malloc(jcap);
    if (out) {
        snprintf(out, jcap, "{\"size\":%lld,\"text\":\"%s\"}", (long long)st.st_size, esc);
        send_json(fd, 200, out, NULL);
        free(out);
    }
    free(raw);
    free(esc);
}

int mod_sys_handler(int fd, const req_t *r) {
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/sys/metrics") == 0) { handle_metrics(fd); return 1; }
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/sys/procs") == 0) { handle_procs(fd); return 1; }
    if (strcmp(r->method, "POST") == 0 && strcmp(r->path, "/api/sys/kill") == 0) { handle_kill(fd, r); return 1; }
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/sys/logs") == 0) { handle_log_tail(fd, r); return 1; }
    return 0;
}

void mod_sys_init(void) {
    (void)read_cpu_pct_x10();
}
