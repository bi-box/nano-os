/* NanoEngine Native C Sandbox Shell & Non-blocking TCP/DNS Probe (~4 KiB code).
 * Runs shell commands & network probes directly inside the ~85 KiB C core with 0 Go RAM.
 */
#define _GNU_SOURCE
#include "core.h"

#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <netdb.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/resource.h>
#include <sys/socket.h>
#include <sys/wait.h>
#include <time.h>
#include <unistd.h>

static int64_t now_ms_mono(void) {
    struct timespec ts;
    if (clock_gettime(CLOCK_MONOTONIC, &ts) != 0) return (int64_t)time(NULL) * 1000;
    return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

static void handle_c_exec(int fd, const req_t *r) {
    char cmd[4096] = "", cwd[256] = "";
    if (json_field(r->body, "cmd", cmd, sizeof cmd) <= 0 || !cmd[0]) {
        send_err(fd, 400, L("缺少 cmd 参数", "Missing cmd parameter"));
        return;
    }
    (void)json_field(r->body, "cwd", cwd, sizeof cwd);
    int timeout_s = json_int_field(r->body, "timeout");
    if (timeout_s <= 0) timeout_s = 15;
    if (timeout_s > 60) timeout_s = 60;

    int pfd[2];
    if (pipe2(pfd, O_CLOEXEC) != 0) {
        send_err(fd, 500, "pipe failed");
        return;
    }
    int64_t t0 = now_ms_mono();
    pid_t pid = fork();
    if (pid < 0) {
        close(pfd[0]); close(pfd[1]);
        send_err(fd, 500, "fork failed");
        return;
    }
    if (pid == 0) {
        setpgid(0, 0);
        int dn = open("/dev/null", O_RDONLY);
        if (dn >= 0) { dup2(dn, 0); if (dn > 2) close(dn); }
        dup2(pfd[1], 1);
        dup2(pfd[1], 2);
        close(pfd[0]);
        close(pfd[1]);
        /* Sandbox limits: 64 MiB max single file write, bounded CPU time. */
        struct rlimit rl_fs = {64ULL << 20, 64ULL << 20};
        struct rlimit rl_cpu = {(rlim_t)(timeout_s + 5), (rlim_t)(timeout_s + 5)};
        setrlimit(RLIMIT_FSIZE, &rl_fs);
        setrlimit(RLIMIT_CPU, &rl_cpu);
        if (cwd[0] && chdir(cwd) == 0) { /* ok */ }
        else (void)chdir(g_data);
        execl("/bin/sh", "sh", "-c", cmd, (char *)NULL);
        _exit(127);
    }
    close(pfd[1]);
    int fl = fcntl(pfd[0], F_GETFL, 0);
    if (fl >= 0) fcntl(pfd[0], F_SETFL, fl | O_NONBLOCK);

    const size_t cap = 65536;
    char *out = malloc(cap);
    if (!out) { close(pfd[0]); kill(-pid, SIGKILL); waitpid(pid, NULL, 0); send_err(fd, 500, "oom"); return; }
    size_t len = 0;
    int timed_out = 0;
    int64_t deadline = t0 + (int64_t)timeout_s * 1000;
    for (;;) {
        int64_t rem = deadline - now_ms_mono();
        if (rem <= 0) {
            timed_out = 1;
            kill(-pid, SIGKILL);
            break;
        }
        struct pollfd pf = {pfd[0], POLLIN, 0};
        int pr = poll(&pf, 1, rem > 500 ? 500 : (int)rem);
        if (pr < 0 && errno == EINTR) continue;
        if (pr > 0) {
            char tmp[2048];
            ssize_t nr = read(pfd[0], tmp, sizeof tmp);
            if (nr > 0) {
                size_t take = (len + (size_t)nr < cap - 1) ? (size_t)nr : (cap - 1 - len);
                if (take > 0) { memcpy(out + len, tmp, take); len += take; }
            } else if (nr == 0) {
                break;
            } else if (errno != EAGAIN && errno != EWOULDBLOCK) {
                break;
            }
        }
    }
    close(pfd[0]);
    out[len] = '\0';
    int status = 0;
    if (waitpid(pid, &status, WNOHANG) == 0) {
        kill(-pid, SIGKILL);
        waitpid(pid, &status, 0);
    }
    int rc = timed_out ? 124 : (WIFEXITED(status) ? WEXITSTATUS(status) : 128 + WTERMSIG(status));
    int64_t dur = now_ms_mono() - t0;

    char *esc = malloc(len * 6 + 256);
    char *resp = malloc(len * 6 + 512);
    if (esc && resp) {
        json_escape(out, esc, len * 6 + 250);
        snprintf(resp, len * 6 + 512,
            "{\"exit_code\":%d,\"timed_out\":%s,\"duration_ms\":%lld,\"self_rss\":%lld,\"output\":\"%s\"}",
            rc, timed_out ? "true" : "false", (long long)dur, (long long)self_rss_bytes(), esc);
        send_reply(fd, 200, "application/json; charset=utf-8", NULL, resp, strlen(resp));
    } else {
        send_err(fd, 500, "oom");
    }
    free(out); free(esc); free(resp);
}

static void handle_c_probe(int fd, const req_t *r) {
    char host[192] = "";
    if (json_field(r->body, "host", host, sizeof host) <= 0 || !host[0]) {
        send_err(fd, 400, L("缺少 host 参数", "Missing host parameter"));
        return;
    }
    int port = json_int_field(r->body, "port");
    if (port <= 0 || port > 65535) port = 443;
    int tms = json_int_field(r->body, "timeout_ms");
    if (tms < 200) tms = 2500;
    if (tms > 8000) tms = 8000;

    char pstr[16];
    snprintf(pstr, sizeof pstr, "%d", port);
    struct addrinfo hints, *res = NULL;
    memset(&hints, 0, sizeof hints);
    hints.ai_socktype = SOCK_STREAM;
    int64_t t0 = now_ms_mono();
    int gai = getaddrinfo(host, pstr, &hints, &res);
    int64_t dns_ms = now_ms_mono() - t0;
    if (gai != 0 || !res) {
        char esc[160], resp[320];
        json_escape(gai_strerror(gai), esc, sizeof esc);
        snprintf(resp, sizeof resp, "{\"ok\":false,\"dns_ms\":%lld,\"tcp_ms\":0,\"ip\":\"\",\"error\":\"%s\"}", (long long)dns_ms, esc);
        send_json(fd, 200, resp, NULL);
        return;
    }

    char ipstr[64] = "";
    if (res->ai_family == AF_INET) {
        inet_ntop(AF_INET, &((struct sockaddr_in *)res->ai_addr)->sin_addr, ipstr, sizeof ipstr);
    } else if (res->ai_family == AF_INET6) {
        inet_ntop(AF_INET6, &((struct sockaddr_in6 *)res->ai_addr)->sin6_addr, ipstr, sizeof ipstr);
    }

    int64_t t1 = now_ms_mono();
    int sfd = socket(res->ai_family, SOCK_STREAM | SOCK_NONBLOCK | SOCK_CLOEXEC, res->ai_protocol);
    int ok = 0;
    const char *err_msg = "";
    if (sfd >= 0) {
        int cr = connect(sfd, res->ai_addr, res->ai_addrlen);
        if (cr == 0) {
            ok = 1;
        } else if (errno == EINPROGRESS) {
            struct pollfd pf = {sfd, POLLOUT, 0};
            int pr = poll(&pf, 1, tms);
            if (pr > 0) {
                int soerr = 0;
                socklen_t sl = sizeof soerr;
                if (getsockopt(sfd, SOL_SOCKET, SO_ERROR, &soerr, &sl) == 0 && soerr == 0) ok = 1;
                else err_msg = strerror(soerr ? soerr : ECONNREFUSED);
            } else {
                err_msg = "connection timed out";
            }
        } else {
            err_msg = strerror(errno);
        }
        close(sfd);
    } else {
        err_msg = strerror(errno);
    }
    int64_t tcp_ms = now_ms_mono() - t1;
    freeaddrinfo(res);

    char hesc[256], eesc[160], resp[768];
    json_escape(host, hesc, sizeof hesc);
    json_escape(err_msg, eesc, sizeof eesc);
    snprintf(resp, sizeof resp,
        "{\"ok\":%s,\"host\":\"%s\",\"port\":%d,\"ip\":\"%s\",\"dns_ms\":%lld,\"tcp_ms\":%lld,\"error\":\"%s\"}",
        ok ? "true" : "false", hesc, port, ipstr, (long long)dns_ms, (long long)tcp_ms, eesc);
    send_json(fd, 200, resp, NULL);
}

int mod_shell_net_handler(int fd, const req_t *r) {
    if (strcmp(r->method, "POST") == 0 && strcmp(r->path, "/api/c/exec") == 0) { handle_c_exec(fd, r); return 1; }
    if (strcmp(r->method, "POST") == 0 && strcmp(r->path, "/api/c/probe") == 0) { handle_c_probe(fd, r); return 1; }
    return 0;
}
