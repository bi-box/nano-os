#!/bin/sh
# NanoOS (NanoEngine) Universal One-Line Installer / Upgrader / Uninstaller
# Supports: Debian, Ubuntu (systemd) & Alpine Linux (OpenRC), amd64 & arm64
# Safe for 64 MiB RAM / 1 GiB disk containers: NEVER writes downloads to /tmp (tmpfs).
#
# Quick Install (GitHub Release):
#   curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh
#   curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh -s -- --port 8080
#
# Offline / Direct Tarball / Mirror Install:
#   sh install.sh --from-dir ./dist
#   sh install.sh --from-url https://example.com/nano-linux-amd64.tar.gz --port 80
#   curl -fsSL https://gh-proxy.com/https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh -s -- --mirror https://gh-proxy.com/
#
# Management:
#   sh install.sh --status
#   sh install.sh --uninstall          # keeps /opt/nano/data
#   sh install.sh --uninstall --purge  # removes everything including data

set -eu

# ---- Defaults (overridable by env vars or CLI flags) ----
NANO_REPO="${NANO_REPO:-bi-box/nano-os}"
NANO_VERSION="${NANO_VERSION:-latest}"
NANO_MIRROR="${NANO_MIRROR:-}"
NANO_DIR="${NANO_DIR:-/opt/nano}"
NANO_DATA="${NANO_DATA:-}"
NANO_PORT="${NANO_PORT:-80}"
NANO_LISTEN="${NANO_LISTEN:-}"
NANO_PASSWORD="${NANO_PASSWORD:-}"
NANO_IDLE_SEC="${NANO_IDLE_SEC:-180}"
FROM_URL="${NANO_FROM_URL:-}"
FROM_DIR="${NANO_FROM_DIR:-}"
ACTION="install"
PURGE=0
NO_START=0
NO_DEPS=0
PORT_EXPLICIT=0
STAGING=""

# ---- Formatting (POSIX safe, degrades cleanly without TTY) ----
if [ -t 1 ]; then
  C_RESET=$(printf '\033[0m')
  C_BOLD=$(printf '\033[1m')
  C_DIM=$(printf '\033[2m')
  C_GREEN=$(printf '\033[32m')
  C_YELLOW=$(printf '\033[33m')
  C_RED=$(printf '\033[31m')
  C_CYAN=$(printf '\033[36m')
else
  C_RESET="" C_BOLD="" C_DIM="" C_GREEN="" C_YELLOW="" C_RED="" C_CYAN=""
fi

info()  { printf '%s[nano]%s %s\n' "$C_CYAN" "$C_RESET" "$*"; }
ok()    { printf '%s[ ok ]%s %s\n' "$C_GREEN" "$C_RESET" "$*"; }
warn()  { printf '%s[warn]%s %s\n' "$C_YELLOW" "$C_RESET" "$*" >&2; }
die()   { printf '%s[err ]%s %s\n' "$C_RED" "$C_RESET" "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
NanoOS 一键安装 / 升级 / 卸载脚本 (Debian / Ubuntu / Alpine, amd64 / arm64)

用法:
  sh install.sh [选项]

常用选项:
  -p, --port <端口>       监听端口（默认 80）
      --listen <地址>     完整监听地址（如 :8080 或 127.0.0.1:8080，覆盖 --port）
      --dir <目录>        安装目录，必须位于真实磁盘而非 /tmp（默认 /opt/nano）
      --data <目录>       数据目录（默认 <dir>/data）
      --password <密码>   预设管理员密码（首次安装生效，留空自动生成高熵密码）
      --idle <秒>         Go 引擎闲置自动回落 C 微核秒数（默认 180）
      --version <版本>    指定版本标签如 v0.4.0（默认 latest）
      --repo <owner/repo> GitHub 仓库（默认 bi-box/nano-os）
      --mirror <前缀>     下载加速镜像前缀（如 https://gh-proxy.com/）
      --from-url <URL>    直接从指定 .tar.gz 地址下载安装（无需 GitHub）
      --from-dir <目录>   从本地目录离线安装（含 nano+nano-full 或 .tar.gz）
      --no-start          只安装文件与服务，不立即启动
      --no-deps           不自动调用 apk/apt 安装缺失工具
      --status            查看当前服务状态、内存与健康检查
      --uninstall         卸载 NanoOS（默认保留数据目录）
      --purge             配合 --uninstall 一并删除数据目录与 /etc/nano.env
  -h, --help              显示此帮助
EOF
}

# ---- Parse CLI flags ----
while [ $# -gt 0 ]; do
  case "$1" in
    -p|--port)      [ $# -ge 2 ] || die "缺少 --port 参数"; NANO_PORT="$2"; PORT_EXPLICIT=1; shift 2 ;;
    --listen)       [ $# -ge 2 ] || die "缺少 --listen 参数"; NANO_LISTEN="$2"; PORT_EXPLICIT=1; shift 2 ;;
    --dir)          [ $# -ge 2 ] || die "缺少 --dir 参数"; NANO_DIR="$2"; shift 2 ;;
    --data)         [ $# -ge 2 ] || die "缺少 --data 参数"; NANO_DATA="$2"; shift 2 ;;
    --password)     [ $# -ge 2 ] || die "缺少 --password 参数"; NANO_PASSWORD="$2"; shift 2 ;;
    --idle)         [ $# -ge 2 ] || die "缺少 --idle 参数"; NANO_IDLE_SEC="$2"; shift 2 ;;
    --version)      [ $# -ge 2 ] || die "缺少 --version 参数"; NANO_VERSION="$2"; shift 2 ;;
    --repo)         [ $# -ge 2 ] || die "缺少 --repo 参数"; NANO_REPO="$2"; shift 2 ;;
    --mirror)       [ $# -ge 2 ] || die "缺少 --mirror 参数"; NANO_MIRROR="$2"; shift 2 ;;
    --from-url)     [ $# -ge 2 ] || die "缺少 --from-url 参数"; FROM_URL="$2"; shift 2 ;;
    --from-dir)     [ $# -ge 2 ] || die "缺少 --from-dir 参数"; FROM_DIR="$2"; shift 2 ;;
    --no-start)     NO_START=1; shift ;;
    --no-deps)      NO_DEPS=1; shift ;;
    --status)       ACTION="status"; shift ;;
    --uninstall)    ACTION="uninstall"; shift ;;
    --purge)        PURGE=1; shift ;;
    -h|--help)      usage; exit 0 ;;
    *)              die "未知参数: $1（使用 --help 查看用法）" ;;
  esac
done

[ -n "$NANO_DATA" ] || NANO_DATA="${NANO_DIR}/data"
if [ -z "$NANO_LISTEN" ]; then
  NANO_LISTEN=":${NANO_PORT}"
else
  # Extract numeric port from listen address for health check
  NANO_PORT=$(printf '%s' "$NANO_LISTEN" | sed 's/.*://')
fi

cleanup() {
  if [ -n "$STAGING" ] && [ -d "$STAGING" ]; then
    rm -rf "$STAGING" 2>/dev/null || true
  fi
}
trap cleanup EXIT INT TERM

# ---- Environment detection ----
require_root() {
  if [ "$(id -u)" -ne 0 ]; then
    die "请使用 root 权限运行（例如 sudo sh install.sh）"
  fi
}

OS_ID="unknown"
OS_PRETTY="Linux"
PKG_MGR="none"
INIT_SYS="none"
ARCH=""

detect_system() {
  [ "$(uname -s)" = "Linux" ] || die "仅支持 Linux 系统（当前: $(uname -s)）"

  case "$(uname -m)" in
    x86_64|amd64)  ARCH="amd64" ;;
    aarch64|arm64) ARCH="arm64" ;;
    *) die "不支持的 CPU 架构: $(uname -m)（目前支持 amd64 / arm64）" ;;
  esac

  if [ -r /etc/os-release ]; then
    # shellcheck disable=SC1091
    . /etc/os-release 2>/dev/null || true
    OS_ID="${ID:-unknown}"
    OS_PRETTY="${PRETTY_NAME:-$OS_ID}"
  elif [ -f /etc/alpine-release ]; then
    OS_ID="alpine"
    OS_PRETTY="Alpine Linux $(cat /etc/alpine-release 2>/dev/null || true)"
  fi

  case "$OS_ID" in
    alpine) PKG_MGR="apk" ;;
    debian|ubuntu|raspbian|kali|armbian|linuxmint|pop|devuan|elementary|zorin) PKG_MGR="apt" ;;
    *)
      if command -v apk >/dev/null 2>&1; then
        PKG_MGR="apk"
      elif command -v apt-get >/dev/null 2>&1; then
        PKG_MGR="apt"
      fi
      ;;
  esac

  # Detect active init system (Alpine OpenRC vs Debian/Ubuntu systemd vs container no-init)
  if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
    INIT_SYS="systemd"
  elif command -v rc-service >/dev/null 2>&1 && [ -x /sbin/openrc-run ]; then
    INIT_SYS="openrc"
  elif command -v systemctl >/dev/null 2>&1 && [ -d /etc/systemd/system ]; then
    # systemd installed (e.g. image build / chroot without PID 1 systemd)
    INIT_SYS="systemd-offline"
  elif [ -d /etc/init.d ] && [ -x /sbin/openrc-run ]; then
    INIT_SYS="openrc-offline"
  else
    INIT_SYS="direct"
  fi
}

# ---- HTTP downloader (curl or wget, auto-install if needed) ----
ensure_fetch_tool() {
  if command -v curl >/dev/null 2>&1 || command -v wget >/dev/null 2>&1; then
    return 0
  fi
  [ "$NO_DEPS" -eq 0 ] || die "未找到 curl 或 wget，请手动安装后重试"
  info "正在安装基础下载组件 (curl, ca-certificates)..."
  case "$PKG_MGR" in
    apk) apk add --no-cache curl ca-certificates >/dev/null 2>&1 || die "apk 安装 curl 失败" ;;
    apt)
      DEBIAN_FRONTEND=noninteractive apt-get update -qq >/dev/null 2>&1 || true
      DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends curl ca-certificates >/dev/null 2>&1 || die "apt 安装 curl 失败"
      ;;
    *) die "未找到 curl/wget 且无法识别包管理器，请先手动安装 curl" ;;
  esac
}

http_get() {
  url="$1"
  dst="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --connect-timeout 15 --retry 2 -o "$dst" "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -T 20 -O "$dst" "$url"
  else
    return 1
  fi
}

http_probe() {
  url="$1"
  if command -v curl >/dev/null 2>&1; then
    curl -fsS --max-time 2 "$url" 2>/dev/null
  elif command -v wget >/dev/null 2>&1; then
    wget -q -T 2 -O - "$url" 2>/dev/null
  else
    return 1
  fi
}

# ---- Service management helpers ----
stop_service() {
  case "$INIT_SYS" in
    systemd)
      systemctl stop nano >/dev/null 2>&1 || true
      ;;
    openrc)
      rc-service nano stop >/dev/null 2>&1 || true
      ;;
    direct|systemd-offline|openrc-offline)
      if [ -f /run/nano.pid ]; then
        oldpid=$(cat /run/nano.pid 2>/dev/null || true)
        if [ -n "$oldpid" ] && kill -0 "$oldpid" 2>/dev/null; then
          kill "$oldpid" 2>/dev/null || true
          sleep 1
        fi
        rm -f /run/nano.pid
      fi
      ;;
  esac
}

write_env_file() {
  # Preserve existing /etc/nano.env on upgrade unless user explicitly overrides port/dir/password
  if [ -f /etc/nano.env ] && [ "$PORT_EXPLICIT" -eq 0 ] && [ -z "$NANO_PASSWORD" ]; then
    # Read existing listen port for health checks
    cur_listen=$(grep '^NANO_LISTEN=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    if [ -n "$cur_listen" ]; then
      NANO_LISTEN="$cur_listen"
      NANO_PORT=$(printf '%s' "$NANO_LISTEN" | sed 's/.*://')
    fi
    info "保留已有配置 /etc/nano.env（监听 ${NANO_LISTEN}）"
    return 0
  fi

  tmp_env="${NANO_DIR}/.nano.env.tmp"
  umask 077
  {
    printf '# NanoOS environment configuration\n'
    printf 'NANO_LISTEN=%s\n' "$NANO_LISTEN"
    printf 'NANO_DATA_DIR=%s\n' "$NANO_DATA"
    printf 'NANO_BIN_DIR=%s\n' "$NANO_DIR"
    printf 'NANO_HUB_IDLE_SEC=%s\n' "$NANO_IDLE_SEC"
    printf 'TMPDIR=%s/tmp\n' "$NANO_DATA"
  } > "$tmp_env"
  mv -f "$tmp_env" /etc/nano.env
  chmod 600 /etc/nano.env
  umask 022
}

install_openrc_service() {
  cat > /etc/init.d/nano <<EOF
#!/sbin/openrc-run
# NanoOS OpenRC service (Alpine Linux)

supervisor="supervise-daemon"
name="nano"
description="NanoOS ultra-light control panel"

command="${NANO_DIR}/nano"
command_args="hub"
pidfile="/run/\${RC_SVCNAME}.pid"
directory="${NANO_DIR}"

respawn_max="0"
respawn_period="60"
respawn_delay="2s"

output_log="/var/log/nano.log"
error_log="/var/log/nano.log"

start_pre() {
	if [ -f /etc/nano.env ]; then
		set -a
		. /etc/nano.env
		set +a
	fi
	local d="\${NANO_DATA_DIR:-${NANO_DATA}}"
	checkpath -m 0700 -o root:root -d "\$d"
	checkpath -m 0700 -o root:root -d "\$d/tmp"
	checkpath -m 0644 -o root:root -f "\$output_log"
}
EOF
  chmod 755 /etc/init.d/nano
  if command -v rc-update >/dev/null 2>&1; then
    rc-update add nano default >/dev/null 2>&1 || true
  fi
}

install_systemd_service() {
  cat > /etc/systemd/system/nano.service <<EOF
[Unit]
Description=NanoOS ultra-light control panel
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${NANO_DIR}
EnvironmentFile=-/etc/nano.env
ExecStartPre=/bin/mkdir -p ${NANO_DATA}/tmp
ExecStart=${NANO_DIR}/nano hub
Restart=always
RestartSec=2
LimitNOFILE=65536
StandardOutput=append:/var/log/nano.log
StandardError=append:/var/log/nano.log

[Install]
WantedBy=multi-user.target
EOF
  chmod 644 /etc/systemd/system/nano.service
  if [ "$INIT_SYS" = "systemd" ]; then
    systemctl daemon-reload
    systemctl enable nano >/dev/null 2>&1 || true
  fi
}

start_service() {
  # Inject NANO_ADMIN_PASSWORD transiently via 0600 /etc/nano.env on fresh install so both
  # systemd and OpenRC supervise-daemon see it, then immediately strip it once auth.json exists.
  pw_injected=0
  if [ -n "$NANO_PASSWORD" ] && [ ! -f "${NANO_DATA}/auth.json" ]; then
    umask 077
    printf 'NANO_ADMIN_PASSWORD=%s\n' "$NANO_PASSWORD" >> /etc/nano.env
    chmod 600 /etc/nano.env
    umask 022
    pw_injected=1
  fi
  case "$INIT_SYS" in
    systemd)
      systemctl restart nano
      ;;
    openrc)
      rc-service nano restart
      ;;
    direct|systemd-offline|openrc-offline)
      stop_service
      if [ -f /etc/nano.env ]; then
        set -a
        # shellcheck disable=SC1091
        . /etc/nano.env
        set +a
      fi
      touch /var/log/nano.log
      setsid "${NANO_DIR}/nano" hub </dev/null >>/var/log/nano.log 2>&1 &
      echo "$!" > /run/nano.pid
      ;;
  esac
  if [ "$pw_injected" -eq 1 ]; then
    w=0
    while [ "$w" -lt 10 ] && [ ! -f "${NANO_DATA}/auth.json" ]; do
      sleep 0.5 2>/dev/null || sleep 1
      w=$((w + 1))
    done
    grep -v '^NANO_ADMIN_PASSWORD=' /etc/nano.env > "${NANO_DIR}/.nano.env.clean" 2>/dev/null || true
    mv -f "${NANO_DIR}/.nano.env.clean" /etc/nano.env
    chmod 600 /etc/nano.env
  fi
}

# ---- Status & Uninstall ----
do_status() {
  detect_system
  printf '%sNanoOS 状态检查%s (%s · %s · init=%s)\n' "$C_BOLD" "$C_RESET" "$OS_PRETTY" "$ARCH" "$INIT_SYS"
  if [ -f /etc/nano.env ]; then
    cur_listen=$(grep '^NANO_LISTEN=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    [ -n "$cur_listen" ] && NANO_PORT=$(printf '%s' "$cur_listen" | sed 's/.*://')
  fi
  if [ -x "${NANO_DIR}/nano" ]; then
    ls -lh "${NANO_DIR}/nano" "${NANO_DIR}/nano-full" 2>/dev/null || true
  else
    warn "未安装于 ${NANO_DIR}"
  fi
  case "$INIT_SYS" in
    systemd) systemctl --no-pager -l status nano 2>/dev/null | head -n 12 || true ;;
    openrc)  rc-service nano status 2>/dev/null || true ;;
  esac
  if health=$(http_probe "http://127.0.0.1:${NANO_PORT}/api/health"); then
    ok "健康检查 (127.0.0.1:${NANO_PORT}): ${health}"
  else
    warn "健康检查未响应 (127.0.0.1:${NANO_PORT})"
  fi
  if [ -r /sys/fs/cgroup/memory.current ] && [ -r /sys/fs/cgroup/memory.max ]; then
    cur_b=$(cat /sys/fs/cgroup/memory.current 2>/dev/null || echo 0)
    max_b=$(cat /sys/fs/cgroup/memory.max 2>/dev/null || echo max)
    cur_mb=$(awk "BEGIN{printf \"%.2f\", ${cur_b}/1048576}")
    if [ "$max_b" = "max" ]; then
      info "cgroup 内存: ${cur_mb} MiB / 无限制"
    else
      max_mb=$(awk "BEGIN{printf \"%.0f\", ${max_b}/1048576}")
      info "cgroup 内存: ${cur_mb} MiB / ${max_mb} MiB"
    fi
  fi
}

do_uninstall() {
  require_root
  detect_system
  info "正在卸载 NanoOS (${OS_PRETTY} · ${INIT_SYS})..."
  stop_service
  case "$INIT_SYS" in
    systemd|systemd-offline)
      [ "$INIT_SYS" = "systemd" ] && systemctl disable nano >/dev/null 2>&1 || true
      rm -f /etc/systemd/system/nano.service
      [ "$INIT_SYS" = "systemd" ] && systemctl daemon-reload >/dev/null 2>&1 || true
      ;;
    openrc|openrc-offline)
      command -v rc-update >/dev/null 2>&1 && rc-update del nano default >/dev/null 2>&1 || true
      rm -f /etc/init.d/nano
      ;;
  esac
  rm -f "${NANO_DIR}/nano" "${NANO_DIR}/nano-full" "${NANO_DIR}"/nano-c-* "${NANO_DIR}"/nano-mod-* /usr/local/bin/nano-cli
  if [ "$PURGE" -eq 1 ]; then
    rm -rf "${NANO_DATA}" /etc/nano.env /var/log/nano.log
    rmdir "${NANO_DIR}" 2>/dev/null || true
    ok "已彻底卸载 NanoOS（含数据目录与配置）"
  else
    ok "已卸载 NanoOS 程序与服务（数据保留在 ${NANO_DATA}；加 --purge 可彻底清理）"
  fi
}

# ---- Payload acquisition & verification ----
verify_sha256_file() {
  sumfile="$1"
  target="$2"
  [ -f "$sumfile" ] || return 0
  base=$(basename "$target")
  want=$(awk -v f="$base" '$2==f || $2=="*"f {print $1; exit}' "$sumfile")
  [ -n "$want" ] || return 0
  if command -v sha256sum >/dev/null 2>&1; then
    got=$(sha256sum "$target" | awk '{print $1}')
    [ "$got" = "$want" ] || die "SHA-256 校验失败: ${base} (want=${want}, got=${got})"
    ok "SHA-256 校验通过: ${base} ($(printf '%s' "$got" | cut -c1-16))"
  fi
}

extract_tarball() {
  tgz="$1"
  out="$2"
  tar -xzf "$tgz" -C "$out" || die "解压失败: ${tgz}"
  # Support flat tarball or single top-level directory
  if [ ! -f "${out}/nano" ]; then
    found=$(find "$out" -maxdepth 2 -type f -name 'nano' | head -n 1 || true)
    if [ -n "$found" ]; then
      sub=$(dirname "$found")
      [ -f "${sub}/nano" ] && mv -f "${sub}/nano" "${out}/nano"
      [ -f "${sub}/nano-full" ] && mv -f "${sub}/nano-full" "${out}/nano-full"
      [ -f "${sub}/SHA256SUMS" ] && mv -f "${sub}/SHA256SUMS" "${out}/SHA256SUMS"
    fi
  fi
}

acquire_binaries() {
  STAGING="${NANO_DIR}/.staging.$$"
  mkdir -p "$STAGING"
  chmod 700 "$STAGING"

  if [ -n "$FROM_DIR" ]; then
    info "从本地目录安装: ${FROM_DIR}"
    if [ -f "${FROM_DIR}/nano-linux-${ARCH}.tar.gz" ]; then
      if [ -f "${FROM_DIR}/SHA256SUMS" ]; then
        verify_sha256_file "${FROM_DIR}/SHA256SUMS" "${FROM_DIR}/nano-linux-${ARCH}.tar.gz"
      fi
      extract_tarball "${FROM_DIR}/nano-linux-${ARCH}.tar.gz" "$STAGING"
    elif [ -f "${FROM_DIR}/nano" ] && [ -f "${FROM_DIR}/nano-full" ]; then
      cp -f "${FROM_DIR}/nano" "${STAGING}/nano"
      cp -f "${FROM_DIR}/nano-full" "${STAGING}/nano-full"
      [ -f "${FROM_DIR}/SHA256SUMS" ] && cp -f "${FROM_DIR}/SHA256SUMS" "${STAGING}/SHA256SUMS"
    elif [ -f "${FROM_DIR}/nano-hub-c" ] && [ -f "${FROM_DIR}/nano-full" ]; then
      cp -f "${FROM_DIR}/nano-hub-c" "${STAGING}/nano"
      cp -f "${FROM_DIR}/nano-full" "${STAGING}/nano-full"
    else
      die "本地目录 ${FROM_DIR} 未找到 nano + nano-full 或 nano-linux-${ARCH}.tar.gz"
    fi
  else
    ensure_fetch_tool
    if [ -n "$FROM_URL" ]; then
      dl_url="$FROM_URL"
      sum_url=""
    else
      if [ "$NANO_VERSION" = "latest" ]; then
        base_url="https://github.com/${NANO_REPO}/releases/latest/download"
      else
        base_url="https://github.com/${NANO_REPO}/releases/download/${NANO_VERSION}"
      fi
      dl_url="${NANO_MIRROR}${base_url}/nano-linux-${ARCH}.tar.gz"
      sum_url="${NANO_MIRROR}${base_url}/SHA256SUMS"
    fi
    info "正在下载 NanoOS (${ARCH}) 到真实磁盘 ${STAGING}（不碰 /tmp）..."
    if ! http_get "$dl_url" "${STAGING}/pkg.tar.gz"; then
      die "下载失败: ${dl_url}\n提示：若尚未发布 GitHub Release，可用 --from-dir <目录> 或 --from-url <tar.gz地址> 安装；国内网络可加 --mirror <镜像前缀>。"
    fi
    if [ -n "$sum_url" ]; then
      if http_get "$sum_url" "${STAGING}/SHA256SUMS.outer" 2>/dev/null; then
        want_tgz=$(awk -v f="nano-linux-${ARCH}.tar.gz" '$2==f || $2=="*"f {print $1; exit}' "${STAGING}/SHA256SUMS.outer")
        if [ -n "$want_tgz" ] && command -v sha256sum >/dev/null 2>&1; then
          got_tgz=$(sha256sum "${STAGING}/pkg.tar.gz" | awk '{print $1}')
          [ "$got_tgz" = "$want_tgz" ] || die "压缩包 SHA-256 校验失败！(want=${want_tgz}, got=${got_tgz})"
          ok "压缩包 SHA-256 校验通过 ($(printf '%s' "$got_tgz" | cut -c1-16))"
        fi
        rm -f "${STAGING}/SHA256SUMS.outer"
      fi
    fi
    extract_tarball "${STAGING}/pkg.tar.gz" "$STAGING"
    rm -f "${STAGING}/pkg.tar.gz"
  fi

  [ -f "${STAGING}/nano" ] || die "安装包缺少 C 微核二进制: nano"
  [ -f "${STAGING}/nano-full" ] || die "安装包缺少 Go 引擎二进制: nano-full"
  if [ -f "${STAGING}/SHA256SUMS" ]; then
    verify_sha256_file "${STAGING}/SHA256SUMS" "${STAGING}/nano"
    verify_sha256_file "${STAGING}/SHA256SUMS" "${STAGING}/nano-full"
  fi
  chmod 755 "${STAGING}/nano" "${STAGING}/nano-full"
}

check_disk_space() {
  mkdir -p "$NANO_DIR" "$NANO_DATA" "${NANO_DATA}/tmp"
  chmod 700 "$NANO_DATA" "${NANO_DATA}/tmp"
  avail_kb=$(df -Pk "$NANO_DIR" 2>/dev/null | awk 'NR==2 {print $4}')
  if [ -n "$avail_kb" ] && [ "$avail_kb" -lt 24576 ] 2>/dev/null; then
    die "磁盘可用空间不足 24 MiB（当前剩余 $((avail_kb / 1024)) MiB），请清理后重试"
  fi
}

check_port_conflict() {
  # Only warn if port is held by a non-nano process on fresh install
  if [ -f "${NANO_DIR}/nano" ]; then
    return 0
  fi
  busy=0
  if command -v ss >/dev/null 2>&1; then
    ss -tln 2>/dev/null | grep -E "[:.]${NANO_PORT}[[:space:]]" >/dev/null 2>&1 && busy=1
  elif command -v netstat >/dev/null 2>&1; then
    netstat -tln 2>/dev/null | grep -E "[:.]${NANO_PORT}[[:space:]]" >/dev/null 2>&1 && busy=1
  fi
  if [ "$busy" -eq 1 ]; then
    warn "端口 ${NANO_PORT} 当前已被其他进程占用！可改用 --port 8080 重新运行"
  fi
}

detect_host_ips() {
  IPV4=""
  IPV6=""
  if command -v ip >/dev/null 2>&1; then
    IPV4=$(ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n 1 || true)
    IPV6=$(ip -6 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | grep -v '^fd' | grep -v '^fc' | head -n 1 || true)
  fi
}

# ---- Main install / upgrade flow ----
do_install() {
  require_root
  detect_system
  info "目标环境: ${OS_PRETTY} · ${ARCH} · init=${INIT_SYS}"
  check_disk_space
  check_port_conflict

  WAS_FRESH=0
  [ ! -f "${NANO_DATA}/auth.json" ] && WAS_FRESH=1

  acquire_binaries

  # Write config & init service before atomic binary swap
  write_env_file
  case "$INIT_SYS" in
    openrc|openrc-offline)   install_openrc_service ;;
    systemd|systemd-offline) install_systemd_service ;;
    direct)                  warn "未检测到 systemd 或 OpenRC，将使用后台守护模式运行" ;;
  esac

  # Atomic 2-binary installation (works cleanly even if old binary is running)
  mv -f "${STAGING}/nano" "${NANO_DIR}/nano"
  mv -f "${STAGING}/nano-full" "${NANO_DIR}/nano-full"
  # Clean obsolete v0.3 split binaries if upgrading
  rm -f "${NANO_DIR}"/nano-c-* "${NANO_DIR}"/nano-mod-* "${NANO_DIR}/.nano-hub.prev"
  # Convenience symlink for CLI subcommands (nano-cli dl / vault / rss / rtun / ddns ...)
  mkdir -p /usr/local/bin 2>/dev/null || true
  ln -sf "${NANO_DIR}/nano-full" /usr/local/bin/nano-cli 2>/dev/null || true
  sync
  # Reclaim cold extraction page cache on cgroup v2 containers (64 MiB friendly)
  if [ -w /sys/fs/cgroup/memory.reclaim ]; then
    printf '16777216' > /sys/fs/cgroup/memory.reclaim 2>/dev/null || true
  fi

  nano_sz=$(ls -lh "${NANO_DIR}/nano" | awk '{print $5}')
  full_sz=$(ls -lh "${NANO_DIR}/nano-full" | awk '{print $5}')
  ok "已原子写入 2 个静态二进制: nano (${nano_sz}) + nano-full (${full_sz})"

  if [ "$NO_START" -eq 1 ]; then
    ok "已完成安装（--no-start 模式，未启动服务）"
    return 0
  fi

  info "正在启动 NanoOS 服务..."
  log_lines_before=0
  [ -f /var/log/nano.log ] && log_lines_before=$(wc -l < /var/log/nano.log 2>/dev/null || echo 0)
  start_service

  # Health check loop (up to 10s)
  healthy=0
  i=0
  while [ "$i" -lt 20 ]; do
    if http_probe "http://127.0.0.1:${NANO_PORT}/api/health" | grep -q '"ok":true'; then
      healthy=1
      break
    fi
    sleep 0.5 2>/dev/null || sleep 1
    i=$((i + 1))
  done

  if [ "$healthy" -eq 1 ]; then
    ok "NanoOS 已上线并响应健康检查 (127.0.0.1:${NANO_PORT})"
  else
    warn "等待健康检查超时，请检查日志: tail -n 30 /var/log/nano.log"
  fi

  # Extract generated initial password if fresh install
  init_pw=""
  if [ "$WAS_FRESH" -eq 1 ]; then
    if [ -n "$NANO_PASSWORD" ]; then
      init_pw="(已设为 --password 指定密码)"
    elif [ -f /var/log/nano.log ]; then
      init_pw=$(tail -n "+$((log_lines_before + 1))" /var/log/nano.log 2>/dev/null | grep -i 'INITIAL ADMIN PASSWORD' | tail -n 1 | sed 's/.*PASSWORD[^:]*:[[:space:]]*//' || true)
    fi
  fi

  detect_host_ips
  printf '\n%s==================================================%s\n' "$C_GREEN" "$C_RESET"
  printf '%s  NanoOS 安装完成%s (%s · %s)\n' "$C_BOLD" "$C_RESET" "$OS_ID" "$ARCH"
  printf '%s==================================================%s\n' "$C_GREEN" "$C_RESET"
  printf '  安装目录 : %s  (仅 2 文件: %s + %s)\n' "$NANO_DIR" "$nano_sz" "$full_sz"
  printf '  数据目录 : %s\n' "$NANO_DATA"
  printf '  本地入口 : http://127.0.0.1:%s\n' "$NANO_PORT"
  [ -n "$IPV4" ] && printf '  IPv4 入口: http://%s:%s\n' "$IPV4" "$NANO_PORT"
  [ -n "$IPV6" ] && printf '  IPv6 入口: http://[%s]:%s\n' "$IPV6" "$NANO_PORT"
  if [ "$WAS_FRESH" -eq 1 ] && [ -n "$init_pw" ]; then
    printf '  初始密码 : %s%s%s  (请立即保存)\n' "$C_YELLOW" "$init_pw" "$C_RESET"
  elif [ "$WAS_FRESH" -eq 0 ]; then
    printf '  登录密码 : 沿用原密码（数据无损升级）\n'
  fi
  case "$INIT_SYS" in
    systemd) printf '  服务管理 : systemctl status|restart|stop nano\n' ;;
    openrc)  printf '  服务管理 : rc-service nano status|restart|stop\n' ;;
    *)       printf '  服务日志 : tail -f /var/log/nano.log\n' ;;
  esac
  printf '  命令行   : nano-cli --help\n'
  printf '%s==================================================%s\n' "$C_GREEN" "$C_RESET"
}

case "$ACTION" in
  install)   do_install ;;
  status)    do_status ;;
  uninstall) do_uninstall ;;
esac
