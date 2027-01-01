#ifndef NANO_HUB_CORE_H
#define NANO_HUB_CORE_H

#include <stddef.h>
#include <stdint.h>

#define NANO_VERSION "0.4.18"
#define MAX_HEAD 8192
#define MAX_BODY 524288 /* 512 KiB max buffered JSON/text body; large uploads stream directly */

typedef struct {
    char method[8];
    char path[256];
    char query[512];
    char host[256];
    char origin[256];
    char cookie[512];
    char accept_lang[128];
    char req_lang[16];
    char if_none_match[96];
    char ip[64];
    int accept_gzip;
    int keep_alive;
    char *body;
    size_t body_len;
    int64_t content_length;
    /* For streaming upload endpoints: bytes already read past \r\n\r\n. */
    char *pre_body;
    size_t pre_len;
} req_t;

typedef int (*role_handler_fn)(int fd, const req_t *r);

extern const char *g_data;
extern const char *g_addr;
extern const char *g_bin_dir;
extern const char *g_idle_exec;
extern int64_t g_idle_sec;
extern const char *g_role;
extern int g_req_en;
#define L(zh, en) (g_req_en ? (en) : (zh))

/* Logging & system helpers */
void nano_log(const char *fmt, ...);
int read_file(const char *path, char *buf, size_t cap);
int64_t read_long_file(const char *path);
int resolve_cgroup_v2_dir(char out[512]);
int resolve_cgroup_v2_mem_limit(char out[512], int64_t *cur_out, int64_t *max_out);
void read_mem_overview(int64_t *cur_out, int64_t *max_out, int *is_cgroup_out);
int64_t read_mem_limit_mb(void);
int64_t self_rss_bytes(void);
void fadvise_path(const char *path);
void drop_binary_page_cache(void);

/* JSON & URL helpers */
int json_field(const char *j, const char *key, char *out, size_t cap);
int json_int_field(const char *j, const char *key);
size_t json_escape(const char *src, char *dst, size_t cap);
int query_param(const char *query, const char *key, char *out, size_t cap);
int url_decode(const char *src, char *dst, size_t cap);
int safe_rel_path(const char *rel);

/* HTTP response helpers */
int write_all(int fd, const void *buf, size_t n);
void send_reply_ex(int fd, int code, const char *ctype, const char *extra,
                   const char *csp, const void *body, size_t n);
void send_reply(int fd, int code, const char *ctype, const char *extra,
                const void *body, size_t n);
void send_json(int fd, int code, const char *json, const char *extra);
void send_err(int fd, int code, const char *msg);
int serve_file_zerocopy(int client_fd, const char *fullpath, int head_only,
                        const char *cache_hdr, const char *download_name);

/* Module info & execve switching */
int count_shortlinks(void);
int site_is_ready(void);
int64_t read_next_wake(void);
int64_t wake_runs_count(void);
int64_t hub_uptime_sec(void);
void exec_module(int fd, const char *key);
void exec_return_hub(int fd);
const char *enabled_modules_str(void);
int module_enabled(const char *key);

/* Integrated C micro-panel module handlers */
void mod_sys_init(void);
int mod_sys_handler(int fd, const req_t *r);
int mod_files_is_upload(const char *method, const char *path);
int mod_files_handler(int fd, const req_t *r);
int mod_publish_handler(int fd, const req_t *r);
int mod_shell_net_handler(int fd, const req_t *r);

/* Main event loop shared by all-in-one C core (supports pre-gzipped UI zero-CPU serving) */
int core_run_gz(int argc, char **argv, const char *role,
                const unsigned char *ui_gz, size_t ui_gz_len,
                int (*is_stream_upload)(const char *method, const char *path),
                role_handler_fn role_handler);

#endif
