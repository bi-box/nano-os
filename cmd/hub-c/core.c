/* NanoEngine C Core Runtime ("Nano Core C"):
 * Shared zero-dependency static musl HTTP, auth, 24x7 zero-copy services
 * (/s/, /site/, /status, Nano Wake), idle auto-return, and execve switcher
 * powering both the always-on Hub and all ~65 KiB C micro-panels.
 */
#define _GNU_SOURCE
#include "core.h"
#include "crypto.h"

#include <arpa/inet.h>
#include <ctype.h>
#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <netinet/tcp.h>
#include <poll.h>
#include <signal.h>
#include <stdarg.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/sendfile.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/types.h>
#include <sys/uio.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

#define SESSION_TTL (7 * 24 * 3600)
#define AUTH_ITER 60000
#define RATE_WINDOW 300
#define RATE_LIMIT 8
#define RATE_SLOTS 64

typedef struct {
    uint8_t salt[16], hash[32], secret[32];
    int iter;
} auth_t;

typedef struct {
    char ip[64];
    int64_t times[RATE_LIMIT];
    int64_t last_seen;
    int n;
} attempts_t;

const char *g_data = "/opt/nano/data";
const char *g_addr = ":80";
const char *g_bin_dir = "/opt/nano";
const char *g_idle_exec = "";
int64_t g_idle_sec = 180;
const char *g_role = "hub";

static time_t g_started;
static time_t g_last_activity;
static auth_t g_auth;
static attempts_t g_attempts[RATE_SLOTS];
static int g_attempts_n;
static pid_t g_wake_pid = -1;
static time_t g_last_wake = 0;
static int64_t g_wake_runs = 0;

void nano_log(const char *fmt, ...) {
    char buf[512];
    int n = snprintf(buf, sizeof buf, "[nano-c:%s] ", g_role);
    va_list ap;
    va_start(ap, fmt);
    int m = vsnprintf(buf + n, sizeof buf - (size_t)n - 2, fmt, ap);
    va_end(ap);
    if (m < 0) m = 0;
    size_t len = (size_t)n + (size_t)m;
    if (len >= sizeof buf - 1) len = sizeof buf - 2;
    buf[len++] = '\n';
    (void)write(2, buf, len);
}

static void rand_bytes(uint8_t *out, size_t n) {
    int fd = open("/dev/urandom", O_RDONLY | O_CLOEXEC);
    if (fd >= 0) {
        size_t got = 0;
        while (got < n) {
            ssize_t r = read(fd, out + got, n - got);
            if (r < 0 && errno == EINTR) continue;
            if (r <= 0) break;
            got += (size_t)r;
        }
        close(fd);
    }
    if (n) out[0] ^= (uint8_t)((uintptr_t)&fd ^ (uintptr_t)time(NULL));
}

int read_file(const char *path, char *buf, size_t cap) {
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) return -1;
    ssize_t n = read(fd, buf, cap - 1);
    close(fd);
    if (n < 0) return -1;
    buf[n] = '\0';
    return (int)n;
}

int64_t read_long_file(const char *path) {
    char b[64];
    if (read_file(path, b, sizeof b) < 0) return 0;
    return strtoll(b, NULL, 10);
}

static int64_t parse_meminfo_bytes(const char *buf, const char *key) {
    size_t klen = strlen(key);
    const char *p = buf;
    while (*p) {
        if (strncmp(p, key, klen) == 0 && p[klen] == ':') {
            p += klen + 1;
            while (*p == ' ' || *p == '\t') p++;
            return strtoll(p, NULL, 10) * 1024LL;
        }
        p = strchr(p, '\n');
        if (!p) break;
        p++;
    }
    return 0;
}

static int path_exists(const char *p) {
    struct stat st;
    return stat(p, &st) == 0;
}

static int parse_self_cgroup_v2_rel(char out[512]) {
    char cgbuf[1024];
    out[0] = '/';
    out[1] = '\0';
    if (read_file("/proc/self/cgroup", cgbuf, sizeof cgbuf) <= 0) return 0;
    const char *line = cgbuf;
    while (*line) {
        if (strncmp(line, "0::", 3) == 0) {
            const char *p = line + 3;
            const char *nl = strpbrk(p, "\r\n");
            size_t len = nl ? (size_t)(nl - p) : strlen(p);
            if (len > 0 && p[0] == '/' && len < 511) {
                memcpy(out, p, len);
                out[len] = '\0';
                while (len > 1 && out[len - 1] == '/') out[--len] = '\0';
                return 1;
            }
            return 0;
        }
        const char *nl = strchr(line, '\n');
        if (!nl) break;
        line = nl + 1;
    }
    return 0;
}

/* Resolve the process's own cgroup v2 directory (systemd slice or container root). */
int resolve_cgroup_v2_dir(char out[512]) {
    char rel[512], cand[640], check[680];
    if (parse_self_cgroup_v2_rel(rel)) {
        if (strcmp(rel, "/") == 0) snprintf(cand, sizeof cand, "/sys/fs/cgroup");
        else snprintf(cand, sizeof cand, "/sys/fs/cgroup%s", rel);
        snprintf(check, sizeof check, "%s/memory.stat", cand);
        if (path_exists(check) && strlen(cand) < 512) {
            strcpy(out, cand);
            return 1;
        }
    }
    if (path_exists("/sys/fs/cgroup/memory.stat")) {
        strcpy(out, "/sys/fs/cgroup");
        return 1;
    }
    out[0] = '\0';
    return 0;
}

/* Walk from /proc/self/cgroup (0::/...) up to "/" and pick the tightest finite memory.max. */
int resolve_cgroup_v2_mem_limit(char out[512], int64_t *cur_out, int64_t *max_out) {
    char rel[512];
    (void)parse_self_cgroup_v2_rel(rel);
    char best_dir[512] = "";
    int64_t best_cur = 0, best_max = 0, best_free = (1LL << 62);
    int found = 0;

    char p[512];
    snprintf(p, sizeof p, "%s", rel);
    for (int depth = 0; depth < 32; depth++) {
        char dir[640], fpath[680];
        if (strcmp(p, "/") == 0) snprintf(dir, sizeof dir, "/sys/fs/cgroup");
        else snprintf(dir, sizeof dir, "/sys/fs/cgroup%s", p);
        snprintf(fpath, sizeof fpath, "%s/memory.max", dir);
        int64_t mv = read_long_file(fpath);
        if (mv > 0 && mv < (1LL << 46)) {
            snprintf(fpath, sizeof fpath, "%s/memory.current", dir);
            char cbuf[64];
            if (read_file(fpath, cbuf, sizeof cbuf) > 0) {
                int64_t cv = strtoll(cbuf, NULL, 10);
                if (cv >= 0) {
                    int64_t free_b = mv - cv;
                    if (!found || free_b < best_free) {
                        best_free = free_b;
                        best_cur = cv;
                        best_max = mv;
                        snprintf(best_dir, sizeof best_dir, "%s", dir);
                        found = 1;
                    }
                }
            }
        }
        if (strcmp(p, "/") == 0 || p[0] == '\0') break;
        char *slash = strrchr(p, '/');
        if (!slash || slash == p) strcpy(p, "/");
        else *slash = '\0';
    }
    if (found) {
        if (out) snprintf(out, 512, "%s", best_dir);
        if (cur_out) *cur_out = best_cur;
        if (max_out) *max_out = best_max;
        return 1;
    }
    return 0;
}

int64_t read_mem_limit_mb(void) {
    const char *lim_env = getenv("NANO_MEM_LIMIT_MB");
    if (!lim_env || !*lim_env) return 0;
    int64_t mb = strtoll(lim_env, NULL, 10);
    return mb > 0 ? mb : 0;
}

/* Read effective memory usage & limit:
 *   1) cgroup v2 self -> ancestor walk for tightest finite memory.max
 *   2) cgroup v2 root fallback (when /proc/self/cgroup is missing)
 *   3) cgroup v1 (/sys/fs/cgroup/memory/memory.{usage,limit}_in_bytes) when finite
 *   4) /proc/meminfo (MemTotal - MemAvailable) fallback for standard Debian/Ubuntu VMs
 */
void read_mem_overview(int64_t *cur_out, int64_t *max_out, int *is_cgroup_out) {
    int64_t cur = 0, max = 0;
    int is_cg = 0;

    if (resolve_cgroup_v2_mem_limit(NULL, &cur, &max)) {
        is_cg = 1;
    } else {
        int64_t rm = read_long_file("/sys/fs/cgroup/memory.max");
        if (rm > 0 && rm < (1LL << 46)) {
            char cbuf[64];
            if (read_file("/sys/fs/cgroup/memory.current", cbuf, sizeof cbuf) > 0) {
                cur = strtoll(cbuf, NULL, 10);
                max = rm;
                is_cg = 1;
            }
        }
    }

    if (!is_cg) {
        int64_t c1 = read_long_file("/sys/fs/cgroup/memory/memory.usage_in_bytes");
        int64_t m1 = read_long_file("/sys/fs/cgroup/memory/memory.limit_in_bytes");
        if (m1 > 0 && m1 < (1LL << 46) && c1 >= 0) {
            cur = c1;
            max = m1;
            is_cg = 1;
        }
    }

    if (!is_cg) {
        /* Fallback to host /proc/meminfo so standard Debian/Ubuntu VMs never show 0 B */
        cur = 0;
        max = 0;
        char mi[4096];
        if (read_file("/proc/meminfo", mi, sizeof mi) > 0) {
            int64_t total = parse_meminfo_bytes(mi, "MemTotal");
            int64_t avail = parse_meminfo_bytes(mi, "MemAvailable");
            if (avail <= 0) {
                avail = parse_meminfo_bytes(mi, "MemFree") + parse_meminfo_bytes(mi, "Buffers") + parse_meminfo_bytes(mi, "Cached");
            }
            if (total > 0) {
                max = total;
                cur = (avail >= 0 && avail <= total) ? (total - avail) : 0;
            }
        }
    }

    if (cur_out) *cur_out = cur;
    if (max_out) *max_out = max;
    if (is_cgroup_out) *is_cgroup_out = is_cg;
}

int64_t self_rss_bytes(void) {
    char b[2048];
    if (read_file("/proc/self/status", b, sizeof b) < 0) return 0;
    char *p = strstr(b, "VmRSS:");
    if (!p) return 0;
    return strtoll(p + 6, NULL, 10) * 1024;
}

int64_t hub_uptime_sec(void) { return (int64_t)(time(NULL) - g_started); }
int64_t wake_runs_count(void) { return g_wake_runs; }

static void set_memory_high(void) {
    const char *ov = getenv("NANO_MEM_HIGH_MB");
    if (ov && (strcmp(ov, "0") == 0 || strcasecmp(ov, "off") == 0)) return;
    char cgdir[512];
    int64_t cur = 0, max = 0;
    if (!resolve_cgroup_v2_mem_limit(cgdir, &cur, &max)) return;
    if (max <= 0 || max > (512LL << 20)) return;
    int64_t high = max * 78 / 100;
    if (ov && *ov) {
        int64_t mb = strtoll(ov, NULL, 10);
        if (mb >= 8 && (mb * 1024 * 1024) < (max * 80 / 100)) {
            high = mb * 1024 * 1024;
        }
    }
    char hpath[640], cur_h[64], b[48];
    snprintf(hpath, sizeof hpath, "%s/memory.high", cgdir);
    snprintf(b, sizeof b, "%lld", (long long)high);
    if (read_file(hpath, cur_h, sizeof cur_h) > 0) {
        char *nl = strpbrk(cur_h, "\r\n");
        if (nl) *nl = '\0';
        if (strcmp(cur_h, b) == 0) return;
    }
    int fd = open(hpath, O_WRONLY | O_CLOEXEC);
    if (fd >= 0) { (void)write(fd, b, strlen(b)); close(fd); }
}

void fadvise_path(const char *path) {
    int fd = open(path, O_RDONLY | O_CLOEXEC);
    if (fd < 0) return;
    (void)posix_fadvise(fd, 0, 0, POSIX_FADV_DONTNEED);
    close(fd);
}

static int64_t mono_ms(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) return (int64_t)time(NULL) * 1000;
    return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

static void drop_dir_page_cache(const char *dir) {
    DIR *d = opendir(dir);
    if (!d) return;
    struct dirent *de;
    char path[512];
    while ((de = readdir(d)) != NULL) {
        if (de->d_name[0] == '.') continue;
        snprintf(path, sizeof path, "%s/%s", dir, de->d_name);
        struct stat st;
        if (stat(path, &st) == 0 && S_ISREG(st.st_mode)) fadvise_path(path);
    }
    closedir(d);
}

void drop_binary_page_cache(void) {
    drop_dir_page_cache(g_bin_dir);
    drop_dir_page_cache(g_data);
    char logs[512];
    snprintf(logs, sizeof logs, "%s/logs", g_data);
    drop_dir_page_cache(logs);
}

static int64_t read_stat_key(const char *buf, const char *key) {
    size_t klen = strlen(key);
    const char *p = buf;
    while (*p) {
        if (strncmp(p, key, klen) == 0 && p[klen] == ' ') {
            return strtoll(p + klen + 1, NULL, 10);
        }
        p = strchr(p, '\n');
        if (!p) break;
        p++;
    }
    return 0;
}

/* Proactively reclaim cold cgroup file cache + orphan overlayfs inodes via Linux 5.19+ memory.reclaim (<5ms). */
static int reclaim_cgroup_cache(int aggressive) {
    char cgdir[512], path[640], statb[4096];
    if (!resolve_cgroup_v2_dir(cgdir)) return 0;
    snprintf(path, sizeof path, "%s/memory.stat", cgdir);
    if (read_file(path, statb, sizeof statb) <= 0) return 0;
    int64_t file_b = read_stat_key(statb, "file");
    int64_t mapped_b = read_stat_key(statb, "file_mapped");
    int64_t slab_r = read_stat_key(statb, "slab_reclaimable");
    int64_t unmapped = file_b > mapped_b ? (file_b - mapped_b) : 0;
    int64_t want = aggressive ? (file_b + slab_r / 2) : unmapped;
    if (want < (aggressive ? 262144LL : 1572864LL)) return 1;
    snprintf(path, sizeof path, "%s/memory.reclaim", cgdir);
    int fd = open(path, O_WRONLY | O_CLOEXEC);
    if (fd < 0) return 0;
    char num[32];
    int n = snprintf(num, sizeof num, "%lld", (long long)want);
    if (n > 0) (void)write(fd, num, (size_t)n);
    close(fd);
    return 1;
}

static int g_did_sys_cache_walk = 0;

static void drop_page_cache_deep(void) {
    drop_binary_page_cache();
    if (reclaim_cgroup_cache(1)) return;
    if (g_did_sys_cache_walk) return;
    int is_cg = 0;
    read_mem_overview(NULL, NULL, &is_cg);
    if (!is_cg) return;
    g_did_sys_cache_walk = 1;
    static const char *const sysdirs[] = {"/lib", "/usr/lib", "/bin", "/usr/bin", "/usr/sbin", "/etc", "/var/log"};
    for (size_t i = 0; i < sizeof sysdirs / sizeof sysdirs[0]; i++) {
        drop_dir_page_cache(sysdirs[i]);
    }
}

/* --- JSON & URL helpers --- */

static int hex_nibble(char c) {
    if (c >= '0' && c <= '9') return c - '0';
    if (c >= 'a' && c <= 'f') return c - 'a' + 10;
    if (c >= 'A' && c <= 'F') return c - 'A' + 10;
    return -1;
}

int json_field(const char *j, const char *key, char *out, size_t cap) {
    if (!j || !cap) return -1;
    out[0] = '\0';
    char needle[64];
    snprintf(needle, sizeof needle, "\"%s\"", key);
    const char *p = strstr(j, needle);
    if (!p) return -1;
    p = strchr(p + strlen(needle), ':');
    if (!p) return -1;
    p++;
    while (*p == ' ' || *p == '\t' || *p == '\r' || *p == '\n') p++;
    if (*p != '"') return -1;
    p++;
    size_t n = 0;
    while (*p && *p != '"' && n + 1 < cap) {
        if (*p == '\\' && p[1]) {
            p++;
            switch (*p) {
                case 'n': out[n++] = '\n'; break;
                case 'r': out[n++] = '\r'; break;
                case 't': out[n++] = '\t'; break;
                case 'u':
                    if (p[1] && p[2] && p[3] && p[4]) {
                        int a = hex_nibble(p[1]), b = hex_nibble(p[2]), c = hex_nibble(p[3]), d = hex_nibble(p[4]);
                        if (a == 0 && b == 0 && c >= 0 && d >= 0) {
                            out[n++] = (char)((c << 4) | d);
                            p += 4;
                            break;
                        }
                    }
                    out[n++] = 'u';
                    break;
                default:  out[n++] = *p; break;
            }
            p++;
            continue;
        }
        out[n++] = *p++;
    }
    out[n] = '\0';
    return (int)n;
}

int json_int_field(const char *j, const char *key) {
    if (!j) return 0;
    char needle[64], tmp[32];
    snprintf(needle, sizeof needle, "\"%s\"", key);
    const char *p = strstr(j, needle);
    if (!p) return 0;
    p = strchr(p + strlen(needle), ':');
    if (!p) return 0;
    p++;
    while (*p == ' ' || *p == '\t') p++;
    size_t n = 0;
    while (*p && n + 1 < sizeof tmp && (isdigit((unsigned char)*p) || *p == '-')) tmp[n++] = *p++;
    tmp[n] = '\0';
    return atoi(tmp);
}

size_t json_escape(const char *src, char *dst, size_t cap) {
    size_t o = 0;
    if (!cap) return 0;
    for (const unsigned char *p = (const unsigned char *)src; *p && o + 6 < cap; p++) {
        switch (*p) {
            case '"':  dst[o++] = '\\'; dst[o++] = '"'; break;
            case '\\': dst[o++] = '\\'; dst[o++] = '\\'; break;
            case '\n': dst[o++] = '\\'; dst[o++] = 'n'; break;
            case '\r': dst[o++] = '\\'; dst[o++] = 'r'; break;
            case '\t': dst[o++] = '\\'; dst[o++] = 't'; break;
            default:
                if (*p < 0x20) {
                    o += (size_t)snprintf(dst + o, cap - o, "\\u%04x", (unsigned)*p);
                } else {
                    dst[o++] = (char)*p;
                }
                break;
        }
    }
    dst[o] = '\0';
    return o;
}

int url_decode(const char *src, char *dst, size_t cap) {
    size_t o = 0;
    for (const char *p = src; *p && o + 1 < cap; p++) {
        if (*p == '%' && p[1] && p[2]) {
            int a = hex_nibble(p[1]), b = hex_nibble(p[2]);
            if (a >= 0 && b >= 0) {
                dst[o++] = (char)((a << 4) | b);
                p += 2;
                continue;
            }
        } else if (*p == '+') {
            dst[o++] = ' ';
            continue;
        }
        dst[o++] = *p;
    }
    dst[o] = '\0';
    return (int)o;
}

int query_param(const char *query, const char *key, char *out, size_t cap) {
    out[0] = '\0';
    if (!query || !*query) return -1;
    size_t klen = strlen(key);
    const char *p = query;
    while (*p) {
        const char *amp = strchr(p, '&');
        size_t seg = amp ? (size_t)(amp - p) : strlen(p);
        if (seg >= klen + 1 && strncmp(p, key, klen) == 0 && p[klen] == '=') {
            char raw[512];
            size_t vlen = seg - klen - 1;
            if (vlen >= sizeof raw) vlen = sizeof raw - 1;
            memcpy(raw, p + klen + 1, vlen);
            raw[vlen] = '\0';
            return url_decode(raw, out, cap);
        }
        if (!amp) break;
        p = amp + 1;
    }
    return -1;
}

int safe_rel_path(const char *rel) {
    if (!rel) return 0;
    if (rel[0] == '/' || strstr(rel, "..") != NULL || strstr(rel, "//") != NULL) return 0;
    for (const char *p = rel; *p; p++) {
        unsigned char c = (unsigned char)*p;
        if (c < 0x20 || c == '\\' || c == 0x7f) return 0;
    }
    return 1;
}

/* --- auth.json --- */

static void auth_save(void) {
    char s[40], h[72], sec[72], buf[512];
    hex_encode(g_auth.salt, 16, s);
    hex_encode(g_auth.hash, 32, h);
    hex_encode(g_auth.secret, 32, sec);
    snprintf(buf, sizeof buf, "{\"salt\":\"%s\",\"hash\":\"%s\",\"secret\":\"%s\",\"iter\":%d}\n",
             s, h, sec, g_auth.iter);
    char path[512], tmp[528];
    snprintf(path, sizeof path, "%s/auth.json", g_data);
    snprintf(tmp, sizeof tmp, "%s.tmp", path);
    int fd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0600);
    if (fd < 0) return;
    (void)write(fd, buf, strlen(buf));
    (void)fsync(fd);
    close(fd);
    (void)rename(tmp, path);
}

static void auth_init(void) {
    char path[512], j[1024];
    snprintf(path, sizeof path, "%s/auth.json", g_data);
    g_auth.iter = AUTH_ITER;
    int ok = read_file(path, j, sizeof j) >= 0;
    char s[96], h[96], sec[96];
    if (ok && json_field(j, "salt", s, sizeof s) == 32 &&
        json_field(j, "hash", h, sizeof h) == 64 &&
        json_field(j, "secret", sec, sizeof sec) == 64) {
        ok = hex_decode(s, g_auth.salt, 16) == 16 &&
             hex_decode(h, g_auth.hash, 32) == 32 &&
             hex_decode(sec, g_auth.secret, 32) == 32;
        int it = json_int_field(j, "iter");
        if (it >= 10000) g_auth.iter = it;
    }
    if (!ok) {
        rand_bytes(g_auth.salt, 16);
        rand_bytes(g_auth.secret, 32);
    }
    const char *env = getenv("NANO_ADMIN_PASSWORD");
    int need_save = !ok;
    if (env && *env) {
        uint8_t ph[32];
        pbkdf2_sha256((const uint8_t *)env, strlen(env), g_auth.salt, 16, g_auth.iter, 32, ph);
        if (!ok || !ct_equal(ph, g_auth.hash, 32)) {
            memcpy(g_auth.hash, ph, 32);
            need_save = 1;
        }
    } else if (!ok) {
        static const char alpha[] = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789";
        const size_t alen = sizeof(alpha) - 1;
        const unsigned limit = (unsigned)(256 - (256 % alen));
        char pw[21];
        int got = 0;
        while (got < 20) {
            uint8_t r[32];
            rand_bytes(r, sizeof r);
            for (size_t i = 0; i < sizeof r && got < 20; i++) {
                if (r[i] < limit) pw[got++] = alpha[r[i] % alen];
            }
        }
        pw[20] = '\0';
        pbkdf2_sha256((const uint8_t *)pw, 20, g_auth.salt, 16, g_auth.iter, 32, g_auth.hash);
        nano_log("INITIAL ADMIN PASSWORD (save it now): %s", pw);
    }
    if (need_save) auth_save();
}

static void make_token(char out[128]) {
    int64_t exp = (int64_t)time(NULL) + SESSION_TTL;
    char expstr[32], msg[48];
    snprintf(expstr, sizeof expstr, "%lld", (long long)exp);
    snprintf(msg, sizeof msg, "sess:%s", expstr);
    uint8_t sig[32];
    hmac_sha256(g_auth.secret, 32, (const uint8_t *)msg, strlen(msg), sig);
    char hex[65];
    hex_encode(sig, 32, hex);
    snprintf(out, 128, "%s.%s", expstr, hex);
}

static int valid_token(const char *tok) {
    if (!tok) return 0;
    const char *dot = strchr(tok, '.');
    if (!dot || dot == tok || !dot[1]) return 0;
    size_t elen = (size_t)(dot - tok);
    if (elen > 20 || strlen(dot + 1) != 64) return 0;
    char expstr[24], msg[48];
    memcpy(expstr, tok, elen);
    expstr[elen] = '\0';
    int64_t exp = strtoll(expstr, NULL, 10);
    int64_t now = (int64_t)time(NULL);
    if (exp <= 0 || now > exp || exp > now + SESSION_TTL + 3600) return 0;
    snprintf(msg, sizeof msg, "sess:%s", expstr);
    uint8_t sig[32], want[32];
    hmac_sha256(g_auth.secret, 32, (const uint8_t *)msg, strlen(msg), sig);
    if (hex_decode(dot + 1, want, 32) != 32) return 0;
    return ct_equal(sig, want, 32);
}

static int allow_attempt(const char *ip) {
    int64_t now = (int64_t)time(NULL);
    attempts_t *a = NULL;
    int oldest_idx = 0;
    for (int i = 0; i < g_attempts_n; i++) {
        int m = 0;
        for (int j = 0; j < g_attempts[i].n; j++) {
            if (now - g_attempts[i].times[j] < RATE_WINDOW) {
                g_attempts[i].times[m++] = g_attempts[i].times[j];
            }
        }
        g_attempts[i].n = m;
        if (strcmp(g_attempts[i].ip, ip) == 0) a = &g_attempts[i];
        if (g_attempts[i].n == 0 || g_attempts[i].last_seen < g_attempts[oldest_idx].last_seen) {
            if (g_attempts[oldest_idx].n != 0 || g_attempts[i].last_seen < g_attempts[oldest_idx].last_seen) {
                oldest_idx = i;
            }
        }
    }
    if (!a) {
        a = (g_attempts_n < RATE_SLOTS) ? &g_attempts[g_attempts_n++] : &g_attempts[oldest_idx];
        memset(a, 0, sizeof *a);
        snprintf(a->ip, sizeof a->ip, "%s", ip);
    }
    a->last_seen = now;
    if (a->n >= RATE_LIMIT) return 0;
    a->times[a->n++] = now;
    return 1;
}

static void clear_attempts(const char *ip) {
    for (int i = 0; i < g_attempts_n; i++) {
        if (strcmp(g_attempts[i].ip, ip) == 0) { g_attempts[i].n = 0; return; }
    }
}

/* --- HTTP I/O --- */

int write_all(int fd, const void *buf, size_t n) {
    const char *p = buf;
    while (n) {
        ssize_t w = write(fd, p, n);
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) return -1;
        p += w; n -= (size_t)w;
    }
    return 0;
}

static const char *status_line(int code) {
    switch (code) {
        case 200: return "200 OK";
        case 301: return "301 Moved Permanently";
        case 302: return "302 Found";
        case 400: return "400 Bad Request";
        case 401: return "401 Unauthorized";
        case 403: return "403 Forbidden";
        case 404: return "404 Not Found";
        case 405: return "405 Method Not Allowed";
        case 409: return "409 Conflict";
        case 410: return "410 Gone";
        case 413: return "413 Payload Too Large";
        case 429: return "429 Too Many Requests";
        default:  return "500 Internal Server Error";
    }
}

static int writev_all(int fd, const void *h, size_t hn, const void *b, size_t bn) {
    struct iovec iov[2];
    int cnt = 0;
    if (hn && h) { iov[cnt].iov_base = (void *)h; iov[cnt].iov_len = hn; cnt++; }
    if (bn && b) { iov[cnt].iov_base = (void *)b; iov[cnt].iov_len = bn; cnt++; }
    int idx = 0;
    while (idx < cnt) {
        ssize_t w = writev(fd, iov + idx, cnt - idx);
        if (w < 0 && errno == EINTR) continue;
        if (w <= 0) return -1;
        size_t rem = (size_t)w;
        while (idx < cnt && rem >= iov[idx].iov_len) {
            rem -= iov[idx].iov_len;
            idx++;
        }
        if (idx < cnt && rem > 0) {
            iov[idx].iov_base = (char *)iov[idx].iov_base + rem;
            iov[idx].iov_len -= rem;
        }
    }
    return 0;
}

static int g_cur_ka = 0;

void send_reply_ex(int fd, int code, const char *ctype, const char *extra,
                   const char *csp, const void *body, size_t n) {
    const char *sl = status_line(code);
    const char *conn = g_cur_ka ? "keep-alive\r\nKeep-Alive: timeout=15, max=64" : "close";
    char head[1280];
    int hn = snprintf(head, sizeof head,
        "HTTP/1.1 %s\r\n"
        "X-Content-Type-Options: nosniff\r\n"
        "X-Frame-Options: DENY\r\n"
        "Referrer-Policy: no-referrer\r\n"
        "%s"
        "Content-Type: %s\r\n"
        "Content-Length: %zu\r\n"
        "Connection: %s\r\n%s\r\n",
        sl,
        csp ? csp : "Content-Security-Policy: default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'; media-src 'self' blob:\r\nCache-Control: no-store\r\n",
        ctype, n, conn, extra ? extra : "");
    if (hn > 0 && (size_t)hn < sizeof head) {
        if (writev_all(fd, head, (size_t)hn, (n && body) ? body : NULL, (n && body) ? n : 0) < 0)
            g_cur_ka = 0;
    }
}

void send_reply(int fd, int code, const char *ctype, const char *extra,
                const void *body, size_t n) {
    send_reply_ex(fd, code, ctype, extra, NULL, body, n);
}

void send_json(int fd, int code, const char *json, const char *extra) {
    send_reply(fd, code, "application/json; charset=utf-8", extra, json, strlen(json));
}

void send_err(int fd, int code, const char *msg) {
    char esc[220], b[280];
    json_escape(msg, esc, sizeof esc);
    snprintf(b, sizeof b, "{\"error\":\"%s\"}", esc);
    send_json(fd, code, b, NULL);
}

static void header_value(const char *head, const char *name, char *out, size_t cap) {
    out[0] = '\0';
    char key[64];
    snprintf(key, sizeof key, "\r\n%s:", name);
    const char *p = strcasestr(head, key);
    if (!p) return;
    p += strlen(key);
    while (*p == ' ' || *p == '\t') p++;
    const char *end = strstr(p, "\r\n");
    size_t n = end ? (size_t)(end - p) : strlen(p);
    if (n >= cap) n = cap - 1;
    memcpy(out, p, n);
    out[n] = '\0';
}

static int parse_req_head(int fd, char *head, size_t got, req_t *r,
                          int (*is_stream_upload)(const char *, const char *)) {
    memset(r, 0, sizeof *r);
    if (!head || got == 0) return -1;
    char *sep = strstr(head, "\r\n\r\n");
    if (!sep) return -1;

    const char *p = head;
    size_t i = 0;
    while (*p && *p != ' ' && *p != '\r' && *p != '\n' && i + 1 < sizeof r->method) r->method[i++] = *p++;
    r->method[i] = '\0';
    if (*p != ' ' || i == 0) return -1;
    while (*p == ' ') p++;
    i = 0;
    while (*p && *p != ' ' && *p != '?' && *p != '\r' && *p != '\n' && i + 1 < sizeof r->path) r->path[i++] = *p++;
    r->path[i] = '\0';
    if (*p == '?') {
        p++;
        size_t qi = 0;
        while (*p && *p != ' ' && *p != '\r' && *p != '\n' && qi + 1 < sizeof r->query) r->query[qi++] = *p++;
        r->query[qi] = '\0';
    }
    while (*p && *p != ' ' && *p != '\r' && *p != '\n') p++;
    if (*p != ' ' || r->path[0] != '/') return -1;

    header_value(head, "Host", r->host, sizeof r->host);
    header_value(head, "Origin", r->origin, sizeof r->origin);
    header_value(head, "Cookie", r->cookie, sizeof r->cookie);
    header_value(head, "Accept-Language", r->accept_lang, sizeof r->accept_lang);
    header_value(head, "X-Nano-Lang", r->req_lang, sizeof r->req_lang);
    header_value(head, "If-None-Match", r->if_none_match, sizeof r->if_none_match);
    char ae[128], conn[64];
    header_value(head, "Accept-Encoding", ae, sizeof ae);
    r->accept_gzip = (strcasestr(ae, "gzip") != NULL);
    header_value(head, "Connection", conn, sizeof conn);
    r->keep_alive = (strcasestr(conn, "close") == NULL) && (strstr(head, "HTTP/1.1") != NULL);
    char clen[32];
    header_value(head, "Content-Length", clen, sizeof clen);
    int64_t len = 0;
    if (clen[0]) {
        len = strtoll(clen, NULL, 10);
        if (len < 0) return -1;
    }
    r->content_length = len;

    char *body_start = sep + 4;
    size_t in_head = got - (size_t)(body_start - head);

    /* Streaming upload fast path: keep pre-read tail only, never malloc entire body. */
    if (is_stream_upload && is_stream_upload(r->method, r->path)) {
        r->keep_alive = 0;
        if (in_head > 0) {
            r->pre_body = malloc(in_head);
            if (!r->pre_body) return -1;
            memcpy(r->pre_body, body_start, in_head);
            r->pre_len = in_head;
        }
        return 0;
    }

    if (len > MAX_BODY) return -2;
    if (in_head > (size_t)len) r->keep_alive = 0;
    r->body = malloc((size_t)len + 1);
    if (!r->body) return -1;
    size_t have = in_head < (size_t)len ? in_head : (size_t)len;
    if (have) memcpy(r->body, body_start, have);
    while (have < (size_t)len) {
        ssize_t n = read(fd, r->body + have, (size_t)len - have);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) { r->keep_alive = 0; break; }
        have += (size_t)n;
    }
    if (have < (size_t)len) r->keep_alive = 0;
    r->body[have] = '\0';
    r->body_len = have;
    return 0;
}

static const char *cookie_val(const char *cookie, const char *name) {
    if (!cookie || !*cookie) return NULL;
    static char out[256];
    out[0] = '\0';
    size_t nlen = strlen(name);
    const char *p = cookie;
    while (*p) {
        while (*p == ' ' || *p == ';') p++;
        const char *semi = strchr(p, ';');
        size_t seg = semi ? (size_t)(semi - p) : strlen(p);
        if (seg > nlen && strncmp(p, name, nlen) == 0 && p[nlen] == '=') {
            size_t vlen = seg - nlen - 1;
            if (vlen >= sizeof out) vlen = sizeof out - 1;
            memcpy(out, p + nlen + 1, vlen);
            out[vlen] = '\0';
            return out[0] ? out : NULL;
        }
        if (!semi) break;
        p = semi + 1;
    }
    return NULL;
}

static int csrf_ok(const req_t *r) {
    if (strcmp(r->method, "GET") == 0 || strcmp(r->method, "HEAD") == 0 ||
        strcmp(r->method, "OPTIONS") == 0) return 1;
    if (!r->origin[0]) return 1;
    const char *p = strstr(r->origin, "://");
    if (!p) return 0;
    p += 3;
    const char *slash = strchr(p, '/');
    char oh[256];
    size_t n = slash ? (size_t)(slash - p) : strlen(p);
    if (n >= sizeof oh) n = sizeof oh - 1;
    memcpy(oh, p, n);
    oh[n] = '\0';
    return strcasecmp(oh, r->host) == 0;
}

/* --- 24x7 Zero-Copy Services --- */

static const char *mime_for_path(const char *p) {
    const char *dot = strrchr(p, '.');
    if (!dot) return "application/octet-stream";
    if (strcasecmp(dot, ".html") == 0 || strcasecmp(dot, ".htm") == 0) return "text/html; charset=utf-8";
    if (strcasecmp(dot, ".css") == 0) return "text/css; charset=utf-8";
    if (strcasecmp(dot, ".js") == 0 || strcasecmp(dot, ".mjs") == 0) return "application/javascript; charset=utf-8";
    if (strcasecmp(dot, ".json") == 0) return "application/json; charset=utf-8";
    if (strcasecmp(dot, ".svg") == 0) return "image/svg+xml";
    if (strcasecmp(dot, ".png") == 0) return "image/png";
    if (strcasecmp(dot, ".jpg") == 0 || strcasecmp(dot, ".jpeg") == 0) return "image/jpeg";
    if (strcasecmp(dot, ".gif") == 0) return "image/gif";
    if (strcasecmp(dot, ".webp") == 0) return "image/webp";
    if (strcasecmp(dot, ".ico") == 0) return "image/x-icon";
    if (strcasecmp(dot, ".xml") == 0 || strcasecmp(dot, ".rss") == 0) return "application/xml; charset=utf-8";
    if (strcasecmp(dot, ".txt") == 0 || strcasecmp(dot, ".md") == 0 || strcasecmp(dot, ".sh") == 0 || strcasecmp(dot, ".log") == 0) return "text/plain; charset=utf-8";
    if (strcasecmp(dot, ".mp4") == 0) return "video/mp4";
    if (strcasecmp(dot, ".woff2") == 0) return "font/woff2";
    return "application/octet-stream";
}

int serve_file_zerocopy(int client_fd, const char *fullpath, int head_only,
                        const char *cache_hdr, const char *download_name) {
    g_cur_ka = 0;
    int ffd = open(fullpath, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (ffd < 0) return -1;
    struct stat st;
    if (fstat(ffd, &st) < 0 || !S_ISREG(st.st_mode)) {
        close(ffd);
        return -1;
    }
    const char *ctype = mime_for_path(fullpath);
    char disp[320] = "";
    if (download_name && *download_name) {
        char safe[200];
        size_t o = 0;
        for (const char *p = download_name; *p && o + 1 < sizeof safe; p++) {
            char c = *p;
            if (c == '"' || c == '\\' || c == '\r' || c == '\n') c = '_';
            safe[o++] = c;
        }
        safe[o] = '\0';
        snprintf(disp, sizeof disp, "Content-Disposition: attachment; filename=\"%s\"\r\n", safe);
    }
    char head[1024];
    int hn = snprintf(head, sizeof head,
        "HTTP/1.1 200 OK\r\n"
        "X-Content-Type-Options: nosniff\r\n"
        "Referrer-Policy: no-referrer\r\n"
        "Cache-Control: %s\r\n"
        "%s"
        "Content-Type: %s\r\n"
        "Content-Length: %lld\r\n"
        "Connection: close\r\n\r\n",
        cache_hdr ? cache_hdr : "public, max-age=60", disp, ctype, (long long)st.st_size);
    if (hn > 0 && (size_t)hn < sizeof head) (void)write_all(client_fd, head, (size_t)hn);
    if (!head_only && st.st_size > 0) {
        struct timeval stv = {30, 0};
        setsockopt(client_fd, SOL_SOCKET, SO_SNDTIMEO, &stv, sizeof stv);
        off_t off = 0;
        size_t rem = (size_t)st.st_size;
        while (rem > 0) {
            ssize_t sent = sendfile(client_fd, ffd, &off, rem);
            if (sent < 0 && errno == EINTR) continue;
            if (sent <= 0) break;
            rem -= (size_t)sent;
        }
    }
    (void)posix_fadvise(ffd, 0, 0, POSIX_FADV_DONTNEED);
    close(ffd);
    return 0;
}

static void handle_site(int fd, const req_t *r, int head_only) {
    if (strcmp(r->path, "/site") == 0) {
        send_reply_ex(fd, 301, "text/plain", "Location: /site/\r\n", "Cache-Control: no-store\r\n", "", 0);
        return;
    }
    const char *sub = r->path + 6;
    if (!safe_rel_path(sub)) { send_err(fd, 400, "invalid path"); return; }
    char full[512];
    if (*sub == '\0' || sub[strlen(sub) - 1] == '/') {
        snprintf(full, sizeof full, "%s/site/%sindex.html", g_data, sub);
    } else {
        snprintf(full, sizeof full, "%s/site/%s", g_data, sub);
    }
    if (serve_file_zerocopy(fd, full, head_only, "public, max-age=120", NULL) == 0) return;
    if (*sub && sub[strlen(sub) - 1] != '/') {
        snprintf(full, sizeof full, "%s/site/%s/index.html", g_data, sub);
        if (serve_file_zerocopy(fd, full, head_only, "public, max-age=120", NULL) == 0) return;
    }
    send_reply_ex(fd, 404, "text/plain; charset=utf-8", NULL, "Cache-Control: no-store\r\n", "404 page not found\n", 19);
}

static void record_shortlink_hit(const char *code) {
    char path[512], line[128];
    snprintf(path, sizeof path, "%s/shortlinks.hits", g_data);
    int fd = open(path, O_WRONLY | O_CREAT | O_APPEND | O_CLOEXEC, 0600);
    if (fd < 0) return;
    int n = snprintf(line, sizeof line, "%s\t%lld\n", code, (long long)time(NULL));
    if (n > 0) (void)write(fd, line, (size_t)n);
    close(fd);
}

static void handle_shortlink(int fd, const req_t *r) {
    const char *code = r->path + 3;
    size_t clen = strlen(code);
    if (clen == 0 || clen > 48) { send_err(fd, 404, "not found"); return; }
    for (size_t i = 0; i < clen; i++) {
        unsigned char c = (unsigned char)code[i];
        if (!(isalnum(c) || c == '-' || c == '_')) { send_err(fd, 404, "not found"); return; }
    }
    char path[512];
    snprintf(path, sizeof path, "%s/shortlinks.tsv", g_data);
    int tfd = open(path, O_RDONLY | O_CLOEXEC);
    if (tfd < 0) { send_err(fd, 404, "not found"); return; }

    char chunk[4096], line[2304], target[2048] = "";
    size_t lpos = 0;
    int found = 0, expired = 0;
    int64_t now = (int64_t)time(NULL);
    ssize_t nr;
    while (!found && !expired && (nr = read(tfd, chunk, sizeof chunk)) > 0) {
        for (ssize_t i = 0; i < nr; i++) {
            char ch = chunk[i];
            if (ch == '\n' || lpos + 1 >= sizeof line) {
                line[lpos] = '\0';
                lpos = 0;
                char *t1 = strchr(line, '\t');
                if (t1) {
                    *t1 = '\0';
                    if (strcmp(line, code) == 0) {
                        char *url = t1 + 1;
                        char *t2 = strchr(url, '\t');
                        int64_t exp = 0;
                        if (t2) { *t2 = '\0'; exp = strtoll(t2 + 1, NULL, 10); }
                        if (exp > 0 && now > exp) expired = 1;
                        else if ((strncmp(url, "http://", 7) == 0 || strncmp(url, "https://", 8) == 0) &&
                                 strpbrk(url, "\r\n") == NULL) {
                            snprintf(target, sizeof target, "%s", url);
                            found = 1;
                        }
                        break;
                    }
                }
            } else if (ch != '\r') line[lpos++] = ch;
        }
    }
    if (!found && !expired && lpos > 0) {
        line[lpos] = '\0';
        char *t1 = strchr(line, '\t');
        if (t1) {
            *t1 = '\0';
            if (strcmp(line, code) == 0) {
                char *url = t1 + 1;
                char *t2 = strchr(url, '\t');
                int64_t exp = 0;
                if (t2) { *t2 = '\0'; exp = strtoll(t2 + 1, NULL, 10); }
                if (exp > 0 && now > exp) expired = 1;
                else if ((strncmp(url, "http://", 7) == 0 || strncmp(url, "https://", 8) == 0) &&
                         strpbrk(url, "\r\n") == NULL) {
                    snprintf(target, sizeof target, "%s", url);
                    found = 1;
                }
            }
        }
    }
    (void)posix_fadvise(tfd, 0, 0, POSIX_FADV_DONTNEED);
    close(tfd);

    if (expired) {
        send_reply_ex(fd, 410, "text/plain; charset=utf-8", NULL, "Cache-Control: no-store\r\n", "link expired\n", 13);
        return;
    }
    if (!found) {
        send_reply_ex(fd, 404, "text/plain; charset=utf-8", NULL, "Cache-Control: no-store\r\n", "shortlink not found\n", 20);
        return;
    }
    record_shortlink_hit(code);
    char extra[2100];
    snprintf(extra, sizeof extra, "Location: %s\r\n", target);
    send_reply_ex(fd, 302, "text/plain; charset=utf-8", extra, "Cache-Control: no-store\r\n", "Redirecting...\n", 15);
}

int count_shortlinks(void) {
    char path[512];
    snprintf(path, sizeof path, "%s/shortlinks.tsv", g_data);
    int tfd = open(path, O_RDONLY | O_CLOEXEC);
    if (tfd < 0) return 0;
    char buf[4096];
    int cnt = 0, has_tab = 0;
    ssize_t nr;
    while ((nr = read(tfd, buf, sizeof buf)) > 0) {
        for (ssize_t i = 0; i < nr; i++) {
            if (buf[i] == '\t') has_tab = 1;
            else if (buf[i] == '\n') { if (has_tab) cnt++; has_tab = 0; }
        }
    }
    if (has_tab) cnt++;
    close(tfd);
    return cnt;
}

int site_is_ready(void) {
    char path[512];
    struct stat st;
    snprintf(path, sizeof path, "%s/site/index.html", g_data);
    return stat(path, &st) == 0 && S_ISREG(st.st_mode);
}

/* --- Nano Wake --- */

int64_t read_next_wake(void) {
    char path[512];
    snprintf(path, sizeof path, "%s/next_wake", g_data);
    return read_long_file(path);
}

static void reap_wake_child(void) {
    if (g_wake_pid <= 0) return;
    int status = 0;
    pid_t r = waitpid(g_wake_pid, &status, WNOHANG);
    if (r == g_wake_pid || (r < 0 && errno == ECHILD)) {
        g_wake_pid = -1;
        drop_binary_page_cache();
    }
}

static void maybe_spawn_wake(void) {
    reap_wake_child();
    if (g_wake_pid > 0) return;
    int64_t due = read_next_wake();
    time_t now = time(NULL);
    if (due <= 0 || now < due || now - g_last_wake < 10) return;
    char bin[512];
    snprintf(bin, sizeof bin, "%s/nano-full", g_bin_dir);
    struct stat st;
    if (stat(bin, &st) != 0 || !S_ISREG(st.st_mode)) return;
    g_last_wake = now;
    pid_t pid = fork();
    if (pid == 0) {
        int dn = open("/dev/null", O_RDONLY);
        if (dn >= 0) { dup2(dn, 0); if (dn > 2) close(dn); }
        char *argv[] = {bin, "wake", "--data", (char *)g_data, NULL};
        execve(bin, argv, environ);
        _exit(127);
    } else if (pid > 0) {
        g_wake_pid = pid;
        g_wake_runs++;
        nano_log("wake spawned pid=%d (due=%lld)", (int)pid, (long long)due);
    }
}

/* --- Module enablement & switching via single-process execve --- */

const char *enabled_modules_str(void) {
    const char *m = getenv("NANO_MODULES");
    if (!m || !*m) return "all";
    return m;
}

int module_enabled(const char *key) {
    if (!key || !*key || strcmp(key, "hub") == 0) return 1;
    const char *m = enabled_modules_str();
    if (strcmp(m, "all") == 0) return 1;
    size_t klen = strlen(key);
    const char *p = m;
    while (*p) {
        while (*p == ',' || *p == ' ' || *p == '\t') p++;
        const char *q = p;
        while (*q && *q != ',' && *q != ' ' && *q != '\t') q++;
        size_t len = (size_t)(q - p);
        if ((len == 3 && strncmp(p, "all", 3) == 0) ||
            (len == klen && strncmp(p, key, klen) == 0)) {
            return 1;
        }
        p = q;
    }
    return 0;
}

static int is_go_mode(const char *key) {
    return strcmp(key, "tasks") == 0 || strcmp(key, "media") == 0 ||
           strcmp(key, "vault") == 0 || strcmp(key, "ops") == 0 ||
           strcmp(key, "studio") == 0 || strcmp(key, "tools") == 0 ||
           strcmp(key, "full") == 0;
}

static const char *resolve_module_bin(const char *key, int *pass_mode) {
    *pass_mode = 0;
    static char path[512];
    struct stat st;
    if (strcmp(key, "hub") == 0 || strcmp(key, "sys") == 0 ||
        strcmp(key, "files") == 0 || strcmp(key, "publish") == 0 ||
        strcmp(key, "shell") == 0 || strcmp(key, "net") == 0) {
        snprintf(path, sizeof path, "%s/nano", g_bin_dir);
        return (stat(path, &st) == 0 && S_ISREG(st.st_mode)) ? path : NULL;
    }
    if (is_go_mode(key)) {
        snprintf(path, sizeof path, "%s/nano-full", g_bin_dir);
        if (stat(path, &st) == 0 && S_ISREG(st.st_mode)) {
            *pass_mode = 1;
            return path;
        }
        snprintf(path, sizeof path, "%s/nano-mod-%s", g_bin_dir, key);
        if (stat(path, &st) == 0 && S_ISREG(st.st_mode)) return path;
    }
    return NULL;
}

static const char *hub_exec_path(char buf[512]) {
    if (g_idle_exec && *g_idle_exec) return g_idle_exec;
    snprintf(buf, 512, "%s/nano", g_bin_dir);
    struct stat st;
    if (stat(buf, &st) == 0 && S_ISREG(st.st_mode)) return buf;
    ssize_t sl = readlink("/proc/self/exe", buf, 511);
    if (sl < 0) sl = 0;
    buf[sl] = '\0';
    return buf;
}

static int g_listen_fd = -1;

static int prepare_exec_listen_fd(void) {
    if (g_listen_fd < 3) return 0;
    int flags = fcntl(g_listen_fd, F_GETFD);
    if (flags < 0) return 0;
    if (fcntl(g_listen_fd, F_SETFD, flags & ~FD_CLOEXEC) < 0) return 0;
    char buf[32];
    snprintf(buf, sizeof buf, "%d", g_listen_fd);
    setenv("NANO_LISTEN_FD", buf, 1);
    return 1;
}

static void restore_exec_listen_fd(void) {
    unsetenv("NANO_LISTEN_FD");
    if (g_listen_fd >= 3) {
        int flags = fcntl(g_listen_fd, F_GETFD);
        if (flags >= 0) (void)fcntl(g_listen_fd, F_SETFD, flags | FD_CLOEXEC);
    }
}

int g_req_en = 0;

static int parse_lang_code(const char *s) {
    if (!s || !*s) return -1;
    while (*s == ' ' || *s == '\t' || *s == '\r' || *s == '\n') s++;
    if (strncasecmp(s, "en", 2) == 0 && (s[2] == '\0' || s[2] == '-' || s[2] == '_' || s[2] == ';' || s[2] == ',' || s[2] == '\n' || s[2] == '\r')) return 1;
    if (strncasecmp(s, "zh", 2) == 0 && (s[2] == '\0' || s[2] == '-' || s[2] == '_' || s[2] == ';' || s[2] == ',' || s[2] == '\n' || s[2] == '\r')) return 0;
    return -1;
}

static int accept_lang_pref(const char *hdr) {
    if (!hdr || !*hdr) return -1;
    while (*hdr == ' ' || *hdr == '\t') hdr++;
    if (!*hdr || *hdr == '*') return -1;
    if (strncasecmp(hdr, "zh", 2) == 0) return 0;
    return 1;
}

static int read_server_lang_pref(char out[16]) {
    if (out) out[0] = '\0';
    char p[512], buf[32] = "";
    snprintf(p, sizeof p, "%s/lang", g_data);
    if (read_file(p, buf, sizeof buf) > 0) {
        int v = parse_lang_code(buf);
        if (v >= 0) {
            if (out) snprintf(out, 16, "%s", v ? "en" : "zh");
            return v;
        }
    }
    const char *env = getenv("NANO_LANG");
    int v = parse_lang_code(env);
    if (v >= 0) {
        if (out) snprintf(out, 16, "%s", v ? "en" : "zh");
        return v;
    }
    return -1;
}

static void save_server_lang(const char *val) {
    char p[512], tmp[528];
    snprintf(p, sizeof p, "%s/lang", g_data);
    int v = parse_lang_code(val);
    if (v < 0) {
        unlink(p);
        return;
    }
    snprintf(tmp, sizeof tmp, "%s.tmp", p);
    int ofd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0644);
    if (ofd < 0) return;
    const char *txt = v ? "en\n" : "zh\n";
    (void)write_all(ofd, txt, 3);
    close(ofd);
    (void)rename(tmp, p);
}

static int resolve_req_en(const req_t *r) {
    char q[16] = "";
    if (query_param(r->query, "lang", q, sizeof q) > 0) {
        int v = parse_lang_code(q);
        if (v >= 0) return v;
    }
    int v = parse_lang_code(r->req_lang);
    if (v >= 0) return v;
    v = parse_lang_code(cookie_val(r->cookie, "nano_lang"));
    if (v >= 0) return v;
    v = read_server_lang_pref(NULL);
    if (v >= 0) return v;
    v = accept_lang_pref(r->accept_lang);
    if (v >= 0) return v;
    return 0;
}

void exec_module(int fd, const char *key) {
    if (!key || !*key) { send_err(fd, 400, L("未知模块", "Unknown module")); return; }
    if (strcmp(key, "hub") != 0 && !module_enabled(key)) {
        send_err(fd, 403, L("该模块未安装，请运行 nano-menu 添加", "Module not installed; run nano-menu to add it"));
        return;
    }
    if (strcmp(g_role, "hub") == 0 &&
        (strcmp(key, "sys") == 0 || strcmp(key, "files") == 0 ||
         strcmp(key, "publish") == 0 || strcmp(key, "shell") == 0 || strcmp(key, "net") == 0)) {
        char resp[128];
        snprintf(resp, sizeof resp, "{\"ok\":true,\"module\":\"%s\",\"redirect\":\"/#%s\"}", key, key);
        send_json(fd, 200, resp, NULL);
        return;
    }
    int pass_mode = 0;
    const char *bin = resolve_module_bin(key, &pass_mode);
    if (!bin) {
        char emsg[200];
        snprintf(emsg, sizeof emsg,
            L("未找到扩展引擎 %s/nano-full，请运行 nos menu 安装 Go 模块",
              "Extension engine %s/nano-full not found; run nos menu to install Go modules"),
            g_bin_dir);
        send_err(fd, 404, emsg);
        return;
    }
    char hub_path[512];
    const char *hub_bin = hub_exec_path(hub_path);
    char idle[32];
    snprintf(idle, sizeof idle, "%lld", (long long)g_idle_sec);

    char resp[128];
    snprintf(resp, sizeof resp, "{\"ok\":true,\"module\":\"%s\"}", key);
    g_cur_ka = 0;
    send_json(fd, 200, resp, NULL);
    (void)shutdown(fd, SHUT_WR);
    reap_wake_child();
    /* Do NOT evict nano-full from page cache right before execve; C core RSS is ~150 KiB. */
    usleep(15000);
    (void)prepare_exec_listen_fd();

    if (strcmp(key, "hub") == 0) {
        char *argv[] = {(char *)bin, "hub", "--addr", (char *)g_addr, "--data", (char *)g_data,
                        "--idle-sec", idle, NULL};
        execve(bin, argv, environ);
    } else if (pass_mode) {
        char *argv[] = {(char *)bin, "serve", "--mode", (char *)key, "--addr", (char *)g_addr,
                        "--data", (char *)g_data, "--idle-exec", (char *)hub_bin, "--idle-sec", idle, NULL};
        execve(bin, argv, environ);
    } else {
        char *argv[] = {(char *)bin, "serve", "--addr", (char *)g_addr, "--data", (char *)g_data,
                        "--idle-exec", (char *)hub_bin, "--idle-sec", idle, NULL};
        execve(bin, argv, environ);
    }
    restore_exec_listen_fd();
    nano_log("exec %s failed: %s", bin, strerror(errno));
}

void exec_return_hub(int fd) {
    exec_module(fd, "hub");
}

static void maybe_idle_return(void) {
    if (!g_idle_exec || !*g_idle_exec || strcmp(g_role, "hub") == 0) return;
    if (time(NULL) - g_last_activity < g_idle_sec) return;
    nano_log("idle %llds reached -> exec back to %s", (long long)g_idle_sec, g_idle_exec);
    char idle[32];
    snprintf(idle, sizeof idle, "%lld", (long long)g_idle_sec);
    (void)prepare_exec_listen_fd();
    char *argv[] = {(char *)g_idle_exec, "hub", "--addr", (char *)g_addr, "--data", (char *)g_data,
                    "--idle-sec", idle, NULL};
    execve(g_idle_exec, argv, environ);
    restore_exec_listen_fd();
    g_last_activity = time(NULL);
}

static int take_inherited_listen_fd(void) {
    const char *env = getenv("NANO_LISTEN_FD");
    if (!env || !*env) return -1;
    int fd = (int)strtol(env, NULL, 10);
    unsetenv("NANO_LISTEN_FD");
    if (fd < 3) return -1;
    int flags = fcntl(fd, F_GETFD);
    if (flags < 0) return -1;
    (void)fcntl(fd, F_SETFD, flags | FD_CLOEXEC);
    int acc = 0;
    socklen_t alen = sizeof acc;
    if (getsockopt(fd, SOL_SOCKET, SO_ACCEPTCONN, &acc, &alen) == 0 && acc == 1) {
        nano_log("inherited listening socket fd=%d", fd);
        return fd;
    }
    close(fd);
    return -1;
}

static int listen_socket(const char *addr) {
    int inh = take_inherited_listen_fd();
    if (inh >= 3) return inh;
    uint16_t port = 80;
    const char *colon = strrchr(addr, ':');
    if (colon) port = (uint16_t)atoi(colon + 1);
    int want_v4_only = (colon && colon > addr && addr[0] != '[');
    if (!want_v4_only) {
        int lfd = socket(AF_INET6, SOCK_STREAM | SOCK_CLOEXEC, 0);
        if (lfd >= 0) {
            int one = 1, zero = 0;
            setsockopt(lfd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof one);
            setsockopt(lfd, IPPROTO_IPV6, IPV6_V6ONLY, &zero, sizeof zero);
            struct sockaddr_in6 sa6;
            memset(&sa6, 0, sizeof sa6);
            sa6.sin6_family = AF_INET6;
            sa6.sin6_addr = in6addr_any;
            sa6.sin6_port = htons(port);
            if (bind(lfd, (struct sockaddr *)&sa6, sizeof sa6) == 0 && listen(lfd, 128) == 0) return lfd;
            close(lfd);
        }
    }
    int lfd = socket(AF_INET, SOCK_STREAM | SOCK_CLOEXEC, 0);
    if (lfd < 0) return -1;
    int one = 1;
    setsockopt(lfd, SOL_SOCKET, SO_REUSEADDR, &one, sizeof one);
    struct sockaddr_in sa;
    memset(&sa, 0, sizeof sa);
    sa.sin_family = AF_INET;
    sa.sin_addr.s_addr = htonl(INADDR_ANY);
    if (want_v4_only) {
        char host[64];
        size_t hlen = (size_t)(colon - addr);
        if (hlen < sizeof host) {
            memcpy(host, addr, hlen);
            host[hlen] = '\0';
            (void)inet_pton(AF_INET, host, &sa.sin_addr);
        }
    }
    sa.sin_port = htons(port);
    if (bind(lfd, (struct sockaddr *)&sa, sizeof sa) < 0 || listen(lfd, 128) < 0) {
        close(lfd);
        return -1;
    }
    return lfd;
}

static void format_peer_ip(const struct sockaddr_storage *ss, char out[64]) {
    out[0] = '\0';
    if (ss->ss_family == AF_INET) {
        inet_ntop(AF_INET, &((const struct sockaddr_in *)ss)->sin_addr, out, 64);
    } else if (ss->ss_family == AF_INET6) {
        inet_ntop(AF_INET6, &((const struct sockaddr_in6 *)ss)->sin6_addr, out, 64);
        if (strncmp(out, "::ffff:", 7) == 0) memmove(out, out + 7, strlen(out + 7) + 1);
    }
}

static void parse_args(int argc, char **argv) {
    const char *a = getenv("NANO_LISTEN");
    const char *d = getenv("NANO_DATA_DIR");
    const char *idle = getenv("NANO_HUB_IDLE_SEC");
    if (a && *a) g_addr = a;
    if (d && *d) g_data = d;
    if (idle && *idle) g_idle_sec = strtoll(idle, NULL, 10);
    if (g_idle_sec < 30) g_idle_sec = 30;
    for (int i = 1; i < argc; i++) {
        if (strcmp(argv[i], "--addr") == 0 && i + 1 < argc) g_addr = argv[++i];
        else if (strcmp(argv[i], "--data") == 0 && i + 1 < argc) g_data = argv[++i];
        else if (strcmp(argv[i], "--idle-exec") == 0 && i + 1 < argc) g_idle_exec = argv[++i];
        else if (strcmp(argv[i], "--idle-sec") == 0 && i + 1 < argc) g_idle_sec = strtoll(argv[++i], NULL, 10);
    }
    const char *bdir = getenv("NANO_BIN_DIR");
    if (bdir && *bdir) { g_bin_dir = bdir; return; }
    static char dir[512];
    ssize_t sl = readlink("/proc/self/exe", dir, sizeof dir - 1);
    if (sl > 0) {
        dir[sl] = '\0';
        char *slash = strrchr(dir, '/');
        if (slash && slash > dir) {
            *slash = '\0';
            g_bin_dir = dir;
            return;
        }
    }
    snprintf(dir, sizeof dir, "%s", g_data);
    size_t n = strlen(dir);
    while (n > 1 && dir[n - 1] == '/') dir[--n] = '\0';
    char *slash = strrchr(dir, '/');
    if (slash && slash > dir) *slash = '\0';
    g_bin_dir = dir;
}

static int compute_poll_timeout_ms(int burst_left) {
    if (burst_left > 0) return 450;
    int timeout = 15000;
    if (g_wake_pid > 0) return 500;
    int64_t due = read_next_wake();
    if (due > 0) {
        int64_t diff = due - (int64_t)time(NULL);
        if (diff <= 0) return 200;
        if (diff < 15) timeout = (int)(diff * 1000) + 100;
    }
    return timeout;
}

static const char C_FALLBACK_HTML[] =
    "<!doctype html><html lang=\"en\"><head><meta charset=\"utf-8\"><title>NanoOS C Core</title></head>"
    "<body style=\"background:#07070a;color:#f5f5f7;font:14px sans-serif;padding:32px\">"
    "<h2>NanoOS C Core " NANO_VERSION "</h2><p>Please open in a modern browser (Accept-Encoding: gzip) or login via POST /api/login.</p>"
    "<!-- loginWrap --></body></html>";

#define MAX_PENDING 16
#define IDLE_FIRST_BYTE_MS 1500
#define KEEPALIVE_IDLE_MS  15000
#define MAX_HEAD_WAIT_MS   4500

typedef struct {
    int fd;
    struct sockaddr_storage ca;
    char *head;
    size_t got;
    int64_t accept_ms;
    int ka_reuse;
} pending_conn_t;

static void close_pending(pending_conn_t *c) {
    if (c->fd >= 0) { close(c->fd); c->fd = -1; }
    free(c->head);
    c->head = NULL;
    c->got = 0;
    c->ka_reuse = 0;
}

/* Returns 1 if fd should be kept alive in the poll pool, 0 if closed. */
static int handle_client_req(int fd, const struct sockaddr_storage *ca,
                             char *head, size_t got,
                             const unsigned char *ui_gz, size_t ui_gz_len,
                             const char *ui_etag,
                             int (*is_stream_upload)(const char *, const char *),
                             role_handler_fn role_handler) {
    int fl = fcntl(fd, F_GETFL, 0);
    if (fl >= 0 && (fl & O_NONBLOCK)) (void)fcntl(fd, F_SETFL, fl & ~O_NONBLOCK);
    struct timeval tv = {5, 0};
    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof tv);
    setsockopt(fd, SOL_SOCKET, SO_SNDTIMEO, &tv, sizeof tv);

    req_t r;
    int prc = parse_req_head(fd, head, got, &r, is_stream_upload);
    free(head);
    g_cur_ka = (prc == 0 && r.keep_alive) ? 1 : 0;
    if (prc == 0) {
        g_last_activity = time(NULL);
        g_req_en = resolve_req_en(&r);
        format_peer_ip(ca, r.ip);
        int is_get = strcmp(r.method, "GET") == 0;
        int is_head = strcmp(r.method, "HEAD") == 0;

        /* 24x7 public routes */
        if ((is_get || is_head) && (strcmp(r.path, "/") == 0 || strcmp(r.path, "/index.html") == 0)) {
            if (r.accept_gzip && ui_gz && ui_gz_len > 0) {
                if (ui_etag && r.if_none_match[0] && strstr(r.if_none_match, ui_etag) != NULL) {
                    char nm[320];
                    int n = snprintf(nm, sizeof nm,
                        "HTTP/1.1 304 Not Modified\r\n"
                        "ETag: %s\r\n"
                        "Cache-Control: no-cache\r\n"
                        "Vary: Accept-Encoding\r\n"
                        "Connection: %s\r\n\r\n",
                        ui_etag, g_cur_ka ? "keep-alive\r\nKeep-Alive: timeout=15, max=64" : "close");
                    if (n > 0 && write_all(fd, nm, (size_t)n) < 0) g_cur_ka = 0;
                } else {
                    char extra[160];
                    snprintf(extra, sizeof extra, "Content-Encoding: gzip\r\nVary: Accept-Encoding\r\nETag: %s\r\n", ui_etag ? ui_etag : "\"c\"");
                    send_reply_ex(fd, 200, "text/html; charset=utf-8", extra,
                        "Content-Security-Policy: default-src 'self'; script-src 'self' 'unsafe-inline'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; connect-src 'self'; media-src 'self' blob:\r\nCache-Control: no-cache\r\n",
                        is_head ? NULL : ui_gz, ui_gz_len);
                }
            } else {
                send_reply(fd, 200, "text/html; charset=utf-8", NULL, is_head ? NULL : C_FALLBACK_HTML, sizeof(C_FALLBACK_HTML) - 1);
            }
        } else if ((is_get || is_head) && strncmp(r.path, "/s/", 3) == 0) {
            handle_shortlink(fd, &r);
        } else if ((is_get || is_head) && (strcmp(r.path, "/site") == 0 || strncmp(r.path, "/site/", 6) == 0)) {
            handle_site(fd, &r, is_head);
        } else if ((is_get || is_head) && strcmp(r.path, "/status") == 0) {
            char stpath[512];
            snprintf(stpath, sizeof stpath, "%s/status.html", g_data);
            if (serve_file_zerocopy(fd, stpath, is_head, "no-cache", NULL) != 0)
                send_reply_ex(fd, 404, "text/plain; charset=utf-8", NULL, "Cache-Control: no-store\r\n", "status page not generated yet\n", 30);
        } else {
            int pub_api = strcmp(r.path, "/api/health") == 0 ||
                          strcmp(r.path, "/api/login") == 0 ||
                          strcmp(r.path, "/api/logout") == 0 ||
                          strcmp(r.path, "/api/lang") == 0;
            if (!pub_api && !valid_token(cookie_val(r.cookie, "nano_sess"))) {
                send_err(fd, 401, L("未登录或会话已过期", "Not logged in or session expired"));
            } else if (!csrf_ok(&r)) {
                send_err(fd, 403, "cross-origin request rejected");
            } else if (is_get && strcmp(r.path, "/api/health") == 0) {
                char hb[160];
                snprintf(hb, sizeof hb, "{\"mode\":\"%s\",\"engine\":\"nano-c\",\"ok\":true,\"version\":\"" NANO_VERSION "\"}", g_role);
                send_json(fd, 200, hb, NULL);
            } else if (is_get && strcmp(r.path, "/api/lang") == 0) {
                char setting[16] = "";
                (void)read_server_lang_pref(setting);
                char lb[128];
                snprintf(lb, sizeof lb, "{\"ok\":true,\"lang\":\"%s\",\"setting\":\"%s\"}", g_req_en ? "en" : "zh", setting);
                send_json(fd, 200, lb, NULL);
            } else if (strcmp(r.method, "POST") == 0 && strcmp(r.path, "/api/lang") == 0) {
                char lv[16] = "";
                (void)json_field(r.body, "lang", lv, sizeof lv);
                int v = parse_lang_code(lv);
                char extra[160];
                if (v >= 0) {
                    snprintf(extra, sizeof extra, "Set-Cookie: nano_lang=%s; Path=/; Max-Age=31536000; SameSite=Lax\r\n", v ? "en" : "zh");
                    g_req_en = v;
                } else {
                    snprintf(extra, sizeof extra, "Set-Cookie: nano_lang=; Path=/; Max-Age=-1; SameSite=Lax\r\n");
                }
                if (valid_token(cookie_val(r.cookie, "nano_sess"))) {
                    save_server_lang(lv);
                }
                char lb[128];
                snprintf(lb, sizeof lb, "{\"ok\":true,\"lang\":\"%s\",\"setting\":\"%s\"}",
                    g_req_en ? "en" : "zh", v >= 0 ? (v ? "en" : "zh") : "");
                send_json(fd, 200, lb, extra);
            } else if (strcmp(r.method, "POST") == 0 && strcmp(r.path, "/api/login") == 0) {
                if (!allow_attempt(r.ip)) {
                    send_err(fd, 429, L("尝试次数过多", "Too many attempts"));
                } else {
                    char pw[257] = "";
                    (void)json_field(r.body, "password", pw, sizeof pw);
                    uint8_t h[32];
                    pbkdf2_sha256((const uint8_t *)pw, strlen(pw), g_auth.salt, 16, g_auth.iter, 32, h);
                    memset(pw, 0, sizeof pw);
                    if (!ct_equal(h, g_auth.hash, 32)) {
                        send_err(fd, 401, L("密码错误", "Incorrect password"));
                    } else {
                        clear_attempts(r.ip);
                        char tok[128], extra[256];
                        make_token(tok);
                        snprintf(extra, sizeof extra, "Set-Cookie: nano_sess=%s; Path=/; Max-Age=604800; HttpOnly; SameSite=Lax\r\n", tok);
                        send_json(fd, 200, "{\"ok\":true}", extra);
                    }
                }
            } else if (strcmp(r.method, "POST") == 0 && strcmp(r.path, "/api/logout") == 0) {
                send_json(fd, 200, "{\"ok\":true}", "Set-Cookie: nano_sess=; Path=/; Max-Age=-1; HttpOnly; SameSite=Lax\r\n");
            } else if (strcmp(r.method, "POST") == 0 && (strcmp(r.path, "/api/hub/start") == 0 || strcmp(r.path, "/api/hub/switch") == 0)) {
                char key[64] = "";
                (void)json_field(r.body, "module", key, sizeof key);
                exec_module(fd, key);
            } else if (strcmp(r.method, "POST") == 0 && strcmp(r.path, "/api/hub/return") == 0) {
                exec_return_hub(fd);
            } else if (!role_handler || !role_handler(fd, &r)) {
                send_err(fd, 404, "not found");
            }
        }
    } else if (prc == -2) {
        g_cur_ka = 0;
        send_err(fd, 413, "request too large");
    } else {
        g_cur_ka = 0;
        send_err(fd, 400, "bad request");
    }
    free(r.body);
    free(r.pre_body);
    if (g_cur_ka) {
        int fl2 = fcntl(fd, F_GETFL, 0);
        if (fl2 >= 0 && fcntl(fd, F_SETFL, fl2 | O_NONBLOCK) == 0) {
            g_cur_ka = 0;
            return 1;
        }
    }
    g_cur_ka = 0;
    close(fd);
    return 0;
}

int core_run_gz(int argc, char **argv, const char *role,
                const unsigned char *ui_gz, size_t ui_gz_len,
                int (*is_stream_upload)(const char *method, const char *path),
                role_handler_fn role_handler) {
    g_role = role;
    parse_args(argc, argv);
    g_started = time(NULL);
    g_last_activity = g_started;
    signal(SIGPIPE, SIG_IGN);
    char tmpdir[512];
    snprintf(tmpdir, sizeof tmpdir, "%s/tmp", g_data);
    (void)mkdir(tmpdir, 0700);
    setenv("TMPDIR", tmpdir, 1);
    int lfd = listen_socket(g_addr);
    if (lfd < 0) { nano_log("listen failed: %s", strerror(errno)); return 1; }
    g_listen_fd = lfd;
    int lfl = fcntl(lfd, F_GETFL, 0);
    if (lfl >= 0) (void)fcntl(lfd, F_SETFL, lfl | O_NONBLOCK);
    int defer = 5;
    (void)setsockopt(lfd, IPPROTO_TCP, TCP_DEFER_ACCEPT, &defer, sizeof defer);
    auth_init();
    set_memory_high();
    /* Fast t=0s reclaim (<5ms) without blocking initial accept behind /usr/lib walks. */
    drop_binary_page_cache();
    (void)reclaim_cgroup_cache(1);
    nano_log("starting %s on %s, idle=%llds, data=%s", NANO_VERSION, g_addr, (long long)g_idle_sec, g_data);

    /* Distinct C-core ETag so browser reloads hit 304 (0 bytes) while Go<->C switches always refresh. */
    uint32_t ui_sig = 2166136261u;
    for (size_t k = 0; k < ui_gz_len; k++) ui_sig = (ui_sig ^ ui_gz[k]) * 16777619u;
    char ui_etag[64];
    snprintf(ui_etag, sizeof ui_etag, "\"c-" NANO_VERSION "-%zu-%08x\"", ui_gz_len, ui_sig);

    pending_conn_t pend[MAX_PENDING];
    for (int i = 0; i < MAX_PENDING; i++) {
        pend[i].fd = -1;
        pend[i].head = NULL;
        pend[i].got = 0;
        pend[i].accept_ms = 0;
        pend[i].ka_reuse = 0;
    }

    int64_t boot_ms = mono_ms();
    int64_t last_sweep_ms = boot_ms;
    for (;;) {
        maybe_spawn_wake();
        maybe_idle_return();
        int64_t now_ms = mono_ms();
        int in_burst = (now_ms - boot_ms) < 3200;

        struct pollfd pfds[1 + MAX_PENDING];
        pfds[0].fd = lfd;
        pfds[0].events = POLLIN;
        pfds[0].revents = 0;
        int nfds = 1;
        int has_fresh_idle = 0;
        for (int i = 0; i < MAX_PENDING; i++) {
            if (pend[i].fd >= 0) {
                pfds[nfds].fd = pend[i].fd;
                pfds[nfds].events = POLLIN;
                pfds[nfds].revents = 0;
                nfds++;
                if (!pend[i].ka_reuse) has_fresh_idle = 1;
            }
        }
        int timeout = compute_poll_timeout_ms(in_burst);
        if (has_fresh_idle && timeout > 200) timeout = 200;
        else if (nfds > 1 && timeout > 2000) timeout = 2000;

        int pr = poll(pfds, (nfds_t)nfds, timeout);
        if (pr < 0) { if (errno == EINTR) continue; break; }
        reap_wake_child();
        now_ms = mono_ms();
        if (in_burst && (now_ms - last_sweep_ms) >= 450) {
            drop_page_cache_deep();
            last_sweep_ms = now_ms;
        } else if (!in_burst && (now_ms - last_sweep_ms) >= 15000) {
            if (!reclaim_cgroup_cache(0)) drop_binary_page_cache();
            last_sweep_ms = now_ms;
        }

        /* Accept all queued incoming connections non-blockingly so speculative sockets never stall the server. */
        if (pfds[0].revents & POLLIN) {
            for (;;) {
                struct sockaddr_storage ca;
                socklen_t clen = sizeof ca;
                int cfd = accept4(lfd, (struct sockaddr *)&ca, &clen, SOCK_NONBLOCK | SOCK_CLOEXEC);
                if (cfd < 0) break;
                int one = 1;
                (void)setsockopt(cfd, IPPROTO_TCP, TCP_NODELAY, &one, sizeof one);
                int slot = -1;
                for (int i = 0; i < MAX_PENDING; i++) {
                    if (pend[i].fd < 0) { slot = i; break; }
                }
                if (slot < 0) {
                    int oldest = 0, oldest_idle = -1;
                    for (int i = 0; i < MAX_PENDING; i++) {
                        if (pend[i].accept_ms < pend[oldest].accept_ms) oldest = i;
                        if (pend[i].got == 0 && (oldest_idle < 0 || pend[i].accept_ms < pend[oldest_idle].accept_ms))
                            oldest_idle = i;
                    }
                    slot = oldest_idle >= 0 ? oldest_idle : oldest;
                    close_pending(&pend[slot]);
                }
                pend[slot].fd = cfd;
                pend[slot].ca = ca;
                pend[slot].head = NULL;
                pend[slot].got = 0;
                pend[slot].accept_ms = now_ms;
                pend[slot].ka_reuse = 0;
            }
        }

        /* Drain non-blocking request headers and immediately dispatch completed requests. */
        for (int i = 0; i < MAX_PENDING; i++) {
            if (pend[i].fd < 0) continue;
            int64_t idle_lim = pend[i].ka_reuse ? KEEPALIVE_IDLE_MS : IDLE_FIRST_BYTE_MS;
            if (!pend[i].head) {
                char tmp[2048];
                ssize_t n = read(pend[i].fd, tmp, sizeof tmp);
                if (n < 0) {
                    if (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK) {
                        if (now_ms - pend[i].accept_ms >= idle_lim) close_pending(&pend[i]);
                        continue;
                    }
                    close_pending(&pend[i]);
                    continue;
                }
                if (n == 0) { close_pending(&pend[i]); continue; }
                pend[i].head = malloc(MAX_HEAD + 1);
                if (!pend[i].head) { close_pending(&pend[i]); continue; }
                memcpy(pend[i].head, tmp, (size_t)n);
                pend[i].got = (size_t)n;
                pend[i].head[pend[i].got] = '\0';
                pend[i].accept_ms = now_ms;
            }
            int closed = 0;
            while (pend[i].got < MAX_HEAD && !strstr(pend[i].head, "\r\n\r\n")) {
                ssize_t n = read(pend[i].fd, pend[i].head + pend[i].got, MAX_HEAD - pend[i].got);
                if (n < 0) {
                    if (errno == EINTR) continue;
                    if (errno == EAGAIN || errno == EWOULDBLOCK) break;
                    closed = 1;
                    break;
                }
                if (n == 0) { closed = 1; break; }
                pend[i].got += (size_t)n;
                pend[i].head[pend[i].got] = '\0';
            }
            if (!strstr(pend[i].head, "\r\n\r\n")) {
                if (closed || pend[i].got >= MAX_HEAD || (now_ms - pend[i].accept_ms) >= MAX_HEAD_WAIT_MS) {
                    close_pending(&pend[i]);
                }
                continue;
            }
            int cfd = pend[i].fd;
            struct sockaddr_storage ca = pend[i].ca;
            char *head = pend[i].head;
            size_t got = pend[i].got;
            pend[i].fd = -1;
            pend[i].head = NULL;
            pend[i].got = 0;
            pend[i].ka_reuse = 0;
            int keep = handle_client_req(cfd, &ca, head, got, ui_gz, ui_gz_len, ui_etag, is_stream_upload, role_handler);
            now_ms = mono_ms();
            if (keep) {
                pend[i].fd = cfd;
                pend[i].ca = ca;
                pend[i].head = NULL;
                pend[i].got = 0;
                pend[i].accept_ms = now_ms;
                pend[i].ka_reuse = 1;
            }
        }
    }
    for (int i = 0; i < MAX_PENDING; i++) close_pending(&pend[i]);
    close(lfd);
    return 0;
}
