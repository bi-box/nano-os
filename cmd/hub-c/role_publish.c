/* NanoEngine C Micro-Panel: 24x7 Shortlinks + Zero-Go Static Blog + Dev Swiss Army Knife (~68 KiB ELF, ~140 KiB RSS). */
#define _GNU_SOURCE
#include "core.h"

#include <ctype.h>
#include <dirent.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

static int valid_slug_or_code(const char *s, size_t max_len) {
    size_t n = strlen(s);
    if (n == 0 || n > max_len) return 0;
    for (size_t i = 0; i < n; i++) {
        unsigned char c = (unsigned char)s[i];
        if (!(isalnum(c) || c == '-' || c == '_')) return 0;
    }
    return 1;
}

static void handle_pub_sl_list(int fd) {
    char path[512];
    snprintf(path, sizeof path, "%s/shortlinks.tsv", g_data);
    char *raw = malloc(65536);
    char *out = malloc(131072);
    if (!raw || !out) { free(raw); free(out); send_err(fd, 500, "oom"); return; }
    int n = read_file(path, raw, 65536);
    size_t pos = (size_t)snprintf(out, 131072, "{\"self_rss\":%lld,\"links\":[", (long long)self_rss_bytes());
    int first = 1;
    if (n > 0) {
        char *p = raw;
        while (*p) {
            char *nl = strchr(p, '\n');
            if (nl) *nl = '\0';
            char *t1 = strchr(p, '\t');
            if (t1) {
                *t1 = '\0';
                char *url = t1 + 1;
                char *t2 = strchr(url, '\t');
                int64_t exp = 0;
                if (t2) { *t2 = '\0'; exp = strtoll(t2 + 1, NULL, 10); }
                char *cr = strchr(url, '\r'); if (cr) *cr = '\0';
                char uesc[2200];
                json_escape(url, uesc, sizeof uesc);
                if (pos + 2400 < 131072) {
                    pos += (size_t)snprintf(out + pos, 131072 - pos,
                        "%s{\"code\":\"%s\",\"url\":\"%s\",\"expire_at\":%lld}",
                        first ? "" : ",", p, uesc, (long long)exp);
                    first = 0;
                }
            }
            if (!nl) break;
            p = nl + 1;
        }
    }
    pos += (size_t)snprintf(out + pos, 131072 - pos, "]}");
    send_reply(fd, 200, "application/json; charset=utf-8", NULL, out, pos);
    free(raw);
    free(out);
}

static void handle_pub_sl_upsert(int fd, const req_t *r) {
    char code[64] = "", url[2048] = "";
    (void)json_field(r->body, "code", code, sizeof code);
    if (json_field(r->body, "url", url, sizeof url) <= 0) { send_err(fd, 400, L("缺少目标 URL", "Missing target URL")); return; }
    if ((strncmp(url, "http://", 7) != 0 && strncmp(url, "https://", 8) != 0) || strpbrk(url, "\r\n\t") != NULL) {
        send_err(fd, 400, L("URL 必须以 http(s):// 开头且不含控制字符", "URL must start with http(s):// and contain no control characters"));
        return;
    }
    if (!code[0]) {
        static const char alpha[] = "abcdefghijkmnopqrstuvwxyz23456789";
        unsigned int seed = (unsigned int)time(NULL) ^ (unsigned int)getpid();
        for (int i = 0; i < 6; i++) { seed = seed * 1103515245u + 12345u; code[i] = alpha[(seed >> 16) % (sizeof(alpha) - 1)]; }
        code[6] = '\0';
    } else if (!valid_slug_or_code(code, 48)) {
        send_err(fd, 400, L("短码仅允许字母、数字、-、_", "Short code allows only letters, digits, '-', '_'"));
        return;
    }
    int ttl = json_int_field(r->body, "ttl_sec");
    int64_t exp = ttl > 0 ? ((int64_t)time(NULL) + ttl) : 0;

    char path[512], tmp[528];
    snprintf(path, sizeof path, "%s/shortlinks.tsv", g_data);
    snprintf(tmp, sizeof tmp, "%s.tmp", path);
    char *old = malloc(65536);
    int on = old ? read_file(path, old, 65536) : -1;

    int ofd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0600);
    if (ofd < 0) { free(old); send_err(fd, 500, L("写入失败", "Write failed")); return; }
    char line[2200];
    int ln = snprintf(line, sizeof line, "%s\t%s\t%lld\n", code, url, (long long)exp);
    (void)write_all(ofd, line, (size_t)ln);
    if (on > 0) {
        char *p = old;
        while (*p) {
            char *nl = strchr(p, '\n');
            if (nl) *nl = '\0';
            char *t1 = strchr(p, '\t');
            if (t1 && ((size_t)(t1 - p) != strlen(code) || strncmp(p, code, (size_t)(t1 - p)) != 0)) {
                (void)write_all(ofd, p, strlen(p));
                (void)write_all(ofd, "\n", 1);
            }
            if (!nl) break;
            p = nl + 1;
        }
    }
    (void)fdatasync(ofd);
    close(ofd);
    free(old);
    (void)rename(tmp, path);

    char resp[128];
    snprintf(resp, sizeof resp, "{\"ok\":true,\"code\":\"%s\"}", code);
    send_json(fd, 200, resp, NULL);
}

static void handle_pub_sl_del(int fd, const req_t *r) {
    char code[64] = "";
    (void)query_param(r->query, "code", code, sizeof code);
    if (!valid_slug_or_code(code, 48)) { send_err(fd, 400, L("无效短码", "Invalid short code")); return; }
    char path[512], tmp[528];
    snprintf(path, sizeof path, "%s/shortlinks.tsv", g_data);
    snprintf(tmp, sizeof tmp, "%s.tmp", path);
    char *old = malloc(65536);
    if (!old) { send_err(fd, 500, "oom"); return; }
    int on = read_file(path, old, 65536);
    int ofd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, 0600);
    if (ofd < 0) { free(old); send_err(fd, 500, "write err"); return; }
    if (on > 0) {
        char *p = old;
        while (*p) {
            char *nl = strchr(p, '\n');
            if (nl) *nl = '\0';
            char *t1 = strchr(p, '\t');
            if (t1 && ((size_t)(t1 - p) != strlen(code) || strncmp(p, code, (size_t)(t1 - p)) != 0)) {
                (void)write_all(ofd, p, strlen(p));
                (void)write_all(ofd, "\n", 1);
            }
            if (!nl) break;
            p = nl + 1;
        }
    }
    close(ofd);
    free(old);
    (void)rename(tmp, path);
    send_json(fd, 200, "{\"ok\":true}", NULL);
}

static void handle_pub_site_list(int fd) {
    char sdir[512];
    snprintf(sdir, sizeof sdir, "%s/site_src", g_data);
    (void)mkdir(sdir, 0700);
    DIR *d = opendir(sdir);
    char out[32768];
    size_t pos = (size_t)snprintf(out, sizeof out, "{\"site_ready\":%s,\"posts\":[", site_is_ready() ? "true" : "false");
    int first = 1;
    if (d) {
        struct dirent *de;
        while ((de = readdir(d)) != NULL) {
            size_t l = strlen(de->d_name);
            if (l <= 3 || strcmp(de->d_name + l - 3, ".md") != 0) continue;
            char slug[80];
            size_t sl = l - 3;
            if (sl >= sizeof slug) continue;
            memcpy(slug, de->d_name, sl);
            slug[sl] = '\0';
            if (!valid_slug_or_code(slug, 64)) continue;
            char fp[600];
            snprintf(fp, sizeof fp, "%s/%s", sdir, de->d_name);
            struct stat st;
            if (stat(fp, &st) != 0) continue;
            if (pos + 256 >= sizeof out) break;
            pos += (size_t)snprintf(out + pos, sizeof out - pos,
                "%s{\"slug\":\"%s\",\"size\":%lld,\"mtime\":%lld}",
                first ? "" : ",", slug, (long long)st.st_size, (long long)st.st_mtime);
            first = 0;
        }
        closedir(d);
    }
    pos += (size_t)snprintf(out + pos, sizeof out - pos, "]}");
    send_reply(fd, 200, "application/json; charset=utf-8", NULL, out, pos);
}

static void handle_pub_site_read(int fd, const req_t *r) {
    char slug[80] = "";
    (void)query_param(r->query, "slug", slug, sizeof slug);
    if (!valid_slug_or_code(slug, 64)) { send_err(fd, 400, L("无效 slug", "Invalid slug")); return; }
    char p[512];
    snprintf(p, sizeof p, "%s/site_src/%s.md", g_data, slug);
    char *raw = malloc(131072), *esc = malloc(262144);
    if (!raw || !esc) { free(raw); free(esc); send_err(fd, 500, "oom"); return; }
    int n = read_file(p, raw, 131072);
    if (n < 0) { free(raw); free(esc); send_err(fd, 404, L("文章不存在", "Post not found")); return; }
    size_t el = json_escape(raw, esc, 262144);
    char *out = malloc(el + 128);
    if (out) {
        snprintf(out, el + 128, "{\"slug\":\"%s\",\"body\":\"%s\"}", slug, esc);
        send_json(fd, 200, out, NULL);
        free(out);
    }
    free(raw);
    free(esc);
}

static void write_atomic_str(const char *path, const char *data, size_t len, mode_t mode) {
    char tmp[540];
    snprintf(tmp, sizeof tmp, "%s.tmp", path);
    int fd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_CLOEXEC, mode);
    if (fd < 0) return;
    (void)write_all(fd, data, len);
    (void)fdatasync(fd);
    close(fd);
    (void)rename(tmp, path);
}

static void handle_pub_site_publish(int fd, const req_t *r) {
    char slug[80] = "";
    if (json_field(r->body, "slug", slug, sizeof slug) <= 0 || !valid_slug_or_code(slug, 64)) {
        send_err(fd, 400, L("slug 仅允许字母、数字、-、_", "Slug allows only letters, digits, '-', '_'"));
        return;
    }
    char *md = malloc(MAX_BODY);
    char *page_html = malloc(MAX_BODY);
    char *idx_html = malloc(MAX_BODY);
    if (!md || !page_html || !idx_html) { free(md); free(page_html); free(idx_html); send_err(fd, 500, "oom"); return; }
    int md_n = json_field(r->body, "md", md, MAX_BODY);
    int h_n = json_field(r->body, "html", page_html, MAX_BODY);
    int i_n = json_field(r->body, "index_html", idx_html, MAX_BODY);

    char sdir[512], odir[512], p[560];
    snprintf(sdir, sizeof sdir, "%s/site_src", g_data);
    snprintf(odir, sizeof odir, "%s/site", g_data);
    (void)mkdir(sdir, 0700);
    (void)mkdir(odir, 0755);

    if (md_n >= 0) {
        snprintf(p, sizeof p, "%s/%s.md", sdir, slug);
        write_atomic_str(p, md, (size_t)md_n, 0644);
    }
    if (h_n > 0) {
        snprintf(p, sizeof p, "%s/%s.html", odir, slug);
        write_atomic_str(p, page_html, (size_t)h_n, 0644);
    }
    if (i_n > 0) {
        snprintf(p, sizeof p, "%s/index.html", odir);
        write_atomic_str(p, idx_html, (size_t)i_n, 0644);
    }
    free(md); free(page_html); free(idx_html);
    send_json(fd, 200, "{\"ok\":true}", NULL);
}

static void handle_pub_site_rm(int fd, const req_t *r) {
    char slug[80] = "";
    (void)query_param(r->query, "slug", slug, sizeof slug);
    if (!valid_slug_or_code(slug, 64)) { send_err(fd, 400, L("无效 slug", "Invalid slug")); return; }
    char p[512];
    snprintf(p, sizeof p, "%s/site_src/%s.md", g_data, slug);
    unlink(p);
    snprintf(p, sizeof p, "%s/site/%s.html", g_data, slug);
    unlink(p);
    send_json(fd, 200, "{\"ok\":true}", NULL);
}

int mod_publish_handler(int fd, const req_t *r) {
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/pub/shortlinks") == 0) { handle_pub_sl_list(fd); return 1; }
    if (strcmp(r->method, "POST") == 0 && strcmp(r->path, "/api/pub/shortlinks") == 0) { handle_pub_sl_upsert(fd, r); return 1; }
    if (strcmp(r->method, "DELETE") == 0 && strcmp(r->path, "/api/pub/shortlinks") == 0) { handle_pub_sl_del(fd, r); return 1; }
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/pub/site") == 0) { handle_pub_site_list(fd); return 1; }
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/pub/site/read") == 0) { handle_pub_site_read(fd, r); return 1; }
    if (strcmp(r->method, "POST") == 0 && strcmp(r->path, "/api/pub/site/publish") == 0) { handle_pub_site_publish(fd, r); return 1; }
    if (strcmp(r->method, "DELETE") == 0 && strcmp(r->path, "/api/pub/site/rm") == 0) { handle_pub_site_rm(fd, r); return 1; }
    return 0;
}
