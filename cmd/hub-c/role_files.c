/* NanoEngine C Micro-Panel: Zero-Copy File Manager (~68 KiB ELF, ~150 KiB RSS).
 * - Sandboxed strictly inside <data>, blocks sensitive 0600 credential files
 * - Streaming upload in fixed 64 KiB chunks directly to disk (constant RAM even for 500 MiB files!)
 * - Zero-copy Linux sendfile() download + immediate POSIX_FADV_DONTNEED page-cache eviction
 * - Enforces 128 MiB minimum free-disk watermark before writing
 */
#define _GNU_SOURCE
#include "core.h"

#include <dirent.h>
#include <errno.h>
#include <fcntl.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/stat.h>
#include <sys/statvfs.h>
#include <sys/time.h>
#include <unistd.h>

#define MIN_FREE_BYTES (128ULL * 1024ULL * 1024ULL)

static int is_protected_secret(const char *rel) {
    if (!rel) return 1;
    while (*rel == '/') rel++;
    static const char *const blocked[] = {
        "auth.json", "vault.json", "paste.key", "rtun.key",
        "backup_target.json", "tgbot.json", "ddns.json", "webdav.json",
        "hooks.json", "tunnel_key", "tunnel.json"
    };
    for (size_t i = 0; i < sizeof blocked / sizeof blocked[0]; i++) {
        if (strcmp(rel, blocked[i]) == 0) return 1;
    }
    if (strncmp(rel, "pastes/", 7) == 0 || strcmp(rel, "pastes") == 0) return 1;
    return 0;
}

static int resolve_safe_path(const char *rel, char out[512]) {
    if (!rel) rel = "";
    while (*rel == '/') rel++;
    if (!safe_rel_path(rel)) return -1;
    if (rel[0] && is_protected_secret(rel)) return -2;
    if (rel[0] == '\0') {
        snprintf(out, 512, "%s", g_data);
    } else {
        snprintf(out, 512, "%s/%s", g_data, rel);
    }
    return 0;
}

static int is_fm_upload(const char *method, const char *path) {
    return strcmp(method, "POST") == 0 && strcmp(path, "/api/fm/upload") == 0;
}

static void handle_fm_list(int fd, const req_t *r) {
    char dir_rel[256] = "";
    (void)query_param(r->query, "dir", dir_rel, sizeof dir_rel);
    char full[512];
    if (resolve_safe_path(dir_rel, full) != 0) { send_err(fd, 400, L("非法路径", "Invalid path")); return; }

    DIR *d = opendir(full);
    if (!d) { send_err(fd, 404, L("目录不存在", "Directory not found")); return; }

    struct statvfs sv;
    uint64_t disk_total = 0, disk_free = 0;
    if (statvfs(g_data, &sv) == 0) {
        disk_total = (uint64_t)sv.f_blocks * (uint64_t)sv.f_frsize;
        disk_free = (uint64_t)sv.f_bavail * (uint64_t)sv.f_frsize;
    }

    size_t cap = 65536;
    char *buf = malloc(cap);
    if (!buf) { closedir(d); send_err(fd, 500, "oom"); return; }
    char desc[300];
    json_escape(dir_rel, desc, sizeof desc);
    size_t pos = (size_t)snprintf(buf, cap,
        "{\"dir\":\"%s\",\"self_rss\":%lld,\"disk_free\":%llu,\"disk_total\":%llu,\"items\":[",
        desc, (long long)self_rss_bytes(), (unsigned long long)disk_free, (unsigned long long)disk_total);

    struct dirent *de;
    int first = 1, count = 0;
    while ((de = readdir(d)) != NULL && count < 300) {
        if (strcmp(de->d_name, ".") == 0 || strcmp(de->d_name, "..") == 0) continue;
        char rel[320];
        if (dir_rel[0]) snprintf(rel, sizeof rel, "%s/%s", dir_rel, de->d_name);
        else snprintf(rel, sizeof rel, "%s", de->d_name);
        if (is_protected_secret(rel)) continue;

        char item_full[640];
        snprintf(item_full, sizeof item_full, "%s/%s", full, de->d_name);
        struct stat st;
        if (lstat(item_full, &st) != 0 || S_ISLNK(st.st_mode)) continue;

        char nesc[256], resc[384];
        json_escape(de->d_name, nesc, sizeof nesc);
        json_escape(rel, resc, sizeof resc);
        if (pos + 768 >= cap) break;
        pos += (size_t)snprintf(buf + pos, cap - pos,
            "%s{\"name\":\"%s\",\"path\":\"%s\",\"is_dir\":%s,\"size\":%lld,\"mtime\":%lld}",
            first ? "" : ",", nesc, resc, S_ISDIR(st.st_mode) ? "true" : "false",
            (long long)st.st_size, (long long)st.st_mtime);
        first = 0;
        count++;
    }
    closedir(d);
    pos += (size_t)snprintf(buf + pos, cap - pos, "]}");
    send_reply(fd, 200, "application/json; charset=utf-8", NULL, buf, pos);
    free(buf);
}

static void handle_fm_download(int fd, const req_t *r) {
    char rel[256] = "";
    (void)query_param(r->query, "path", rel, sizeof rel);
    char full[512];
    if (!rel[0] || resolve_safe_path(rel, full) != 0) { send_err(fd, 400, L("非法路径", "Invalid path")); return; }
    const char *base = strrchr(rel, '/');
    base = base ? base + 1 : rel;
    char inline_v[8] = "";
    (void)query_param(r->query, "inline", inline_v, sizeof inline_v);
    if (serve_file_zerocopy(fd, full, strcmp(r->method, "HEAD") == 0, "no-store",
                            strcmp(inline_v, "1") == 0 ? NULL : base) != 0) {
        send_err(fd, 404, L("文件不存在", "File not found"));
    }
}

static void handle_fm_upload(int fd, const req_t *r) {
    char rel[256] = "";
    (void)query_param(r->query, "path", rel, sizeof rel);
    char full[512];
    if (!rel[0] || resolve_safe_path(rel, full) != 0) { send_err(fd, 400, L("非法上传路径", "Invalid upload path")); return; }
    if (r->content_length <= 0) { send_err(fd, 400, L("缺少 Content-Length", "Missing Content-Length")); return; }

    struct statvfs sv;
    if (statvfs(g_data, &sv) == 0) {
        uint64_t avail = (uint64_t)sv.f_bavail * (uint64_t)sv.f_frsize;
        if (avail < MIN_FREE_BYTES + (uint64_t)r->content_length) {
            send_err(fd, 413, L("磁盘余量不足（须保留 128 MiB 安全水位）", "Insufficient disk space (128 MiB safety reserve required)"));
            return;
        }
    }
    /* Increase receive timeout for large uploads. */
    struct timeval tv = {30, 0};
    setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof tv);

    char tmp[540];
    snprintf(tmp, sizeof tmp, "%s.nano_up", full);
    int ofd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_NOFOLLOW | O_CLOEXEC, 0644);
    if (ofd < 0) { send_err(fd, 400, L("无法创建目标文件（请先确认目录存在）", "Failed to create target file (ensure directory exists)")); return; }

    int64_t written = 0, want = r->content_length;
    int err = 0;
    if (r->pre_len > 0 && r->pre_body) {
        size_t take = r->pre_len < (size_t)want ? r->pre_len : (size_t)want;
        if (write_all(ofd, r->pre_body, take) != 0) err = 1;
        else written += (int64_t)take;
    }
    char *chunk = malloc(65536);
    if (!chunk) err = 1;
    while (!err && written < want) {
        size_t ask = (size_t)(want - written > 65536 ? 65536 : want - written);
        ssize_t n = read(fd, chunk, ask);
        if (n < 0 && errno == EINTR) continue;
        if (n <= 0) { err = 1; break; }
        if (write_all(ofd, chunk, (size_t)n) != 0) { err = 1; break; }
        written += n;
        /* Flush page cache incrementally every 2 MiB to keep 64 MiB cgroup cool. */
        if ((written & ((2 << 20) - 1)) < 65536) {
            (void)fdatasync(ofd);
            (void)posix_fadvise(ofd, 0, 0, POSIX_FADV_DONTNEED);
        }
    }
    free(chunk);
    (void)fdatasync(ofd);
    (void)posix_fadvise(ofd, 0, 0, POSIX_FADV_DONTNEED);
    close(ofd);

    if (err || written != want) {
        unlink(tmp);
        send_err(fd, 400, L("上传中断或写入失败", "Upload interrupted or write failed"));
        return;
    }
    if (rename(tmp, full) != 0) {
        unlink(tmp);
        send_err(fd, 500, L("保存文件失败", "Failed to save file"));
        return;
    }
    char out[256];
    snprintf(out, sizeof out, "{\"ok\":true,\"bytes\":%lld}", (long long)written);
    send_json(fd, 200, out, NULL);
}

static void handle_fm_read(int fd, const req_t *r) {
    char rel[256] = "";
    (void)query_param(r->query, "path", rel, sizeof rel);
    char full[512];
    if (!rel[0] || resolve_safe_path(rel, full) != 0) { send_err(fd, 400, L("非法路径", "Invalid path")); return; }
    int ffd = open(full, O_RDONLY | O_NOFOLLOW | O_CLOEXEC);
    if (ffd < 0) { send_err(fd, 404, L("文件不存在", "File not found")); return; }
    struct stat st;
    if (fstat(ffd, &st) < 0 || !S_ISREG(st.st_mode) || st.st_size > 262144) {
        close(ffd);
        send_err(fd, 400, L("仅支持在线编辑 ≤ 256 KiB 的文本文件", "Online editor supports text files up to 256 KiB only"));
        return;
    }
    char *raw = malloc((size_t)st.st_size + 1);
    char *esc = malloc((size_t)st.st_size * 2 + 64);
    if (!raw || !esc) { free(raw); free(esc); close(ffd); send_err(fd, 500, "oom"); return; }
    ssize_t n = read(ffd, raw, (size_t)st.st_size);
    (void)posix_fadvise(ffd, 0, 0, POSIX_FADV_DONTNEED);
    close(ffd);
    if (n < 0) n = 0;
    raw[n] = '\0';
    size_t elen = json_escape(raw, esc, (size_t)st.st_size * 2 + 64);
    char *out = malloc(elen + 128);
    if (out) {
        snprintf(out, elen + 128, "{\"size\":%lld,\"content\":\"%s\"}", (long long)n, esc);
        send_json(fd, 200, out, NULL);
        free(out);
    }
    free(raw);
    free(esc);
}

static void handle_fm_write(int fd, const req_t *r) {
    char rel[256] = "";
    if (json_field(r->body, "path", rel, sizeof rel) <= 0) { send_err(fd, 400, L("缺少 path", "Missing path")); return; }
    char full[512];
    if (resolve_safe_path(rel, full) != 0) { send_err(fd, 400, L("非法或受保护路径", "Invalid or protected path")); return; }
    char *content = malloc(MAX_BODY);
    if (!content) { send_err(fd, 500, "oom"); return; }
    int n = json_field(r->body, "content", content, MAX_BODY);
    if (n < 0) { free(content); send_err(fd, 400, L("缺少 content", "Missing content")); return; }
    char tmp[540];
    snprintf(tmp, sizeof tmp, "%s.tmp", full);
    int ofd = open(tmp, O_WRONLY | O_CREAT | O_TRUNC | O_NOFOLLOW | O_CLOEXEC, 0644);
    if (ofd < 0) { free(content); send_err(fd, 400, L("写入失败", "Write failed")); return; }
    int werr = write_all(ofd, content, (size_t)n);
    (void)fdatasync(ofd);
    close(ofd);
    free(content);
    if (werr != 0 || rename(tmp, full) != 0) { unlink(tmp); send_err(fd, 500, L("保存失败", "Save failed")); return; }
    send_json(fd, 200, "{\"ok\":true}", NULL);
}

static void handle_fm_mkdir(int fd, const req_t *r) {
    char rel[256] = "";
    if (json_field(r->body, "path", rel, sizeof rel) <= 0) { send_err(fd, 400, L("缺少 path", "Missing path")); return; }
    char full[512];
    if (resolve_safe_path(rel, full) != 0) { send_err(fd, 400, L("非法路径", "Invalid path")); return; }
    if (mkdir(full, 0755) != 0 && errno != EEXIST) { send_err(fd, 400, L("建目录失败", "Failed to create directory")); return; }
    send_json(fd, 200, "{\"ok\":true}", NULL);
}

static void handle_fm_rename(int fd, const req_t *r) {
    char src[256] = "", dst[256] = "";
    if (json_field(r->body, "from", src, sizeof src) <= 0 || json_field(r->body, "to", dst, sizeof dst) <= 0) {
        send_err(fd, 400, L("缺少 from/to", "Missing from/to"));
        return;
    }
    char f1[512], f2[512];
    if (resolve_safe_path(src, f1) != 0 || resolve_safe_path(dst, f2) != 0) { send_err(fd, 400, L("非法路径", "Invalid path")); return; }
    if (rename(f1, f2) != 0) { send_err(fd, 400, L("重命名失败", "Rename failed")); return; }
    send_json(fd, 200, "{\"ok\":true}", NULL);
}

static void handle_fm_rm(int fd, const req_t *r) {
    char rel[256] = "";
    (void)query_param(r->query, "path", rel, sizeof rel);
    char full[512];
    if (!rel[0] || resolve_safe_path(rel, full) != 0) { send_err(fd, 400, L("非法路径", "Invalid path")); return; }
    struct stat st;
    if (lstat(full, &st) != 0) { send_err(fd, 404, L("不存在", "Not found")); return; }
    int rc = S_ISDIR(st.st_mode) ? rmdir(full) : unlink(full);
    if (rc != 0) { send_err(fd, 400, L("删除失败（目录须为空）", "Delete failed (directory must be empty)")); return; }
    send_json(fd, 200, "{\"ok\":true}", NULL);
}

int mod_files_is_upload(const char *method, const char *path) {
    return is_fm_upload(method, path);
}

int mod_files_handler(int fd, const req_t *r) {
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/fm/list") == 0) { handle_fm_list(fd, r); return 1; }
    if ((strcmp(r->method, "GET") == 0 || strcmp(r->method, "HEAD") == 0) && strcmp(r->path, "/api/fm/download") == 0) { handle_fm_download(fd, r); return 1; }
    if (strcmp(r->method, "POST") == 0 && strcmp(r->path, "/api/fm/upload") == 0) { handle_fm_upload(fd, r); return 1; }
    if (strcmp(r->method, "GET") == 0 && strcmp(r->path, "/api/fm/read") == 0) { handle_fm_read(fd, r); return 1; }
    if (strcmp(r->method, "PUT") == 0 && strcmp(r->path, "/api/fm/write") == 0) { handle_fm_write(fd, r); return 1; }
    if (strcmp(r->method, "POST") == 0 && strcmp(r->path, "/api/fm/mkdir") == 0) { handle_fm_mkdir(fd, r); return 1; }
    if (strcmp(r->method, "POST") == 0 && strcmp(r->path, "/api/fm/rename") == 0) { handle_fm_rename(fd, r); return 1; }
    if (strcmp(r->method, "DELETE") == 0 && strcmp(r->path, "/api/fm/rm") == 0) { handle_fm_rm(fd, r); return 1; }
    return 0;
}
