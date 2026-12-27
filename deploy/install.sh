#!/bin/sh
# NanoOS Universal Interactive Installer / Module Manager / Uninstaller
# Supports: Debian, Ubuntu (systemd) & Alpine Linux (OpenRC), amd64 & arm64
# Safe for 64 MiB RAM / 1 GiB disk containers: NEVER writes downloads to /tmp (tmpfs).
#
# Interactive One-Line Install (reads menu input from /dev/tty even under curl | sh):
#   curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh
#
# Non-interactive / Scripted Examples:
#   curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh -s -- -y --port 8080
#   curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh -s -- --modules 1,6,7
#   curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install.sh | sh -s -- --remove 1
#   nano-menu                         # re-open module install/remove menu anytime after install

set -eu

# Auto-delegate to Android / Termux installer when invoked inside Termux.
if [ -n "${TERMUX_VERSION:-}" ] || [ -d "/data/data/com.termux/files/usr" ]; then
  if command -v curl >/dev/null 2>&1; then
    exec sh -c "$(curl -fsSL "https://raw.githubusercontent.com/${NANO_REPO:-bi-box/nano-os}/main/deploy/install-android.sh")" -- "$@"
  elif command -v wget >/dev/null 2>&1; then
    exec sh -c "$(wget -qO- "https://raw.githubusercontent.com/${NANO_REPO:-bi-box/nano-os}/main/deploy/install-android.sh")" -- "$@"
  fi
fi

# ---- Defaults ----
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
ACTION=""
REQ_MODULES=""
REQ_REMOVE=""
PURGE=0
NO_START=0
NO_DEPS=0
AUTO_YES=0
FORCE_MENU=0
INTERACTIVE_PICK=0
PORT_EXPLICIT=0
STAGING=""
ALL_MOD_KEYS="media,tasks,vault,ops,studio,full,sys,files,shell,publish,net"

has_tty() {
  ( : </dev/tty >/dev/tty ) 2>/dev/null
}

# ---- Colors (POSIX safe) ----
if [ -t 1 ] || has_tty; then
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
NanoOS 一键安装与快捷控制台 (Debian / Ubuntu / Alpine)

装完后的极简指令（随时在终端敲 nos）:
  nos                 打开 0-8 主菜单（检测更新/下载/卸载/信息/修改/启停/日志/体检）
  nos /help           查看全部指令
  nos up              一键拉起 / 启动面板并显示访问地址
  nos stop            停止面板
  nos restart         重启面板
  nos info            查看基础信息（IP / 域名 / 端口 / 密码状态 / 模块）
  nos port [端口]     修改监听端口并自动重启
  nos mem [MB]        自定义内存上限（如 nos mem 128；systemd 下实时生效）
  nos passwd          重置管理员密码
  nos menu            进入 0-11 模块下载 / 安装 / 删除菜单
  nos log             查看最近 40 行运行日志
  nos doctor          一键回收冷页缓存并检查内存 / OOM / 磁盘
  nos update          检测 GitHub 最新版本并无损升级

安装脚本选项:
  -y, --yes               非交互安装（默认安装所有功能）
      --menu              强制进入 0-11 模块增删菜单
      --modules <列表>    指定安装模块（如 all 或 1,6,7 或 media,sys,files）
      --remove <列表>     指定删除模块（如 all 或 1,3 或 media,vault）
  -p, --port <端口>       监听端口（默认 80）
      --listen <地址>     完整监听地址（如 :8080 或 127.0.0.1:8080）
      --dir <目录>        安装目录，必须位于真实磁盘（默认 /opt/nano）
      --data <目录>       数据目录（默认 <dir>/data）
      --password <密码>   预设管理员密码（仅首次安装生效）
      --version <版本>    指定版本标签（默认 latest）
      --repo <owner/repo> GitHub 仓库（默认 bi-box/nano-os）
      --mirror <前缀>     下载加速镜像前缀（如 https://gh-proxy.com/）
      --from-url <URL>    直接从指定 .tar.gz 地址安装
      --from-dir <目录>   从本地目录离线安装
      --no-start          只写入文件与服务，不立即启动
      --status            查看状态
      --uninstall         卸载整个面板（加 --purge 一并清除数据）
  -h, --help              显示帮助
EOF
}

NEW_PORT=""
NEW_MEM_MB=""

# ---- Parse CLI subcommands & flags ----
while [ $# -gt 0 ]; do
  case "$1" in
    up|start)       ACTION="up"; shift ;;
    stop|down)      ACTION="stop"; shift ;;
    restart)        ACTION="restart"; shift ;;
    info|status)    ACTION="status"; shift ;;
    doctor|opt)     ACTION="doctor"; shift ;;
    log|logs)       ACTION="log"; shift ;;
    menu|mod)       FORCE_MENU=1; shift ;;
    update|upgrade) ACTION="update"; shift ;;
    passwd|password) ACTION="passwd"; shift ;;
    mem|memory|limit)
      ACTION="set_mem"
      if [ $# -ge 2 ]; then
        case "$2" in
          -*) ;;
          *) NEW_MEM_MB="$2"; shift ;;
        esac
      fi
      shift
      ;;
    port)
      ACTION="set_port"
      if [ $# -ge 2 ]; then
        case "$2" in
          -*) ;;
          *) NEW_PORT="$2"; shift ;;
        esac
      fi
      shift
      ;;
    uninstall)      ACTION="uninstall"; shift ;;
    /help|help)     usage; exit 0 ;;
    -y|--yes)       AUTO_YES=1; shift ;;
    --menu)         FORCE_MENU=1; shift ;;
    --modules)      [ $# -ge 2 ] || die "缺少 --modules 参数"; REQ_MODULES="$2"; ACTION="install"; shift 2 ;;
    --remove)       [ $# -ge 2 ] || die "缺少 --remove 参数"; REQ_REMOVE="$2"; ACTION="remove"; shift 2 ;;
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
    *)              die "未知参数: $1（使用 nos help 查看用法）" ;;
  esac
done

[ -n "$NANO_DATA" ] || NANO_DATA="${NANO_DIR}/data"
if [ -z "$NANO_LISTEN" ]; then
  NANO_LISTEN=":${NANO_PORT}"
else
  NANO_PORT=$(printf '%s' "$NANO_LISTEN" | sed 's/.*://')
fi

cleanup() {
  if [ -n "$STAGING" ] && [ -d "$STAGING" ]; then
    rm -rf "$STAGING" 2>/dev/null || true
  fi
}
trap cleanup EXIT INT TERM

# ---- Module set helpers (pure POSIX) ----
mod_key_of() {
  case "$1" in
    0|all)          printf 'all' ;;
    1|media)        printf 'media' ;;
    2|tasks)        printf 'tasks' ;;
    3|vault)        printf 'vault' ;;
    4|ops)          printf 'ops' ;;
    5|studio)       printf 'studio' ;;
    6|sys)          printf 'sys' ;;
    7|files)        printf 'files' ;;
    8|shell)        printf 'shell' ;;
    9|publish)      printf 'publish' ;;
    10|net)         printf 'net' ;;
    full)           printf 'full' ;;
    *)              printf '' ;;
  esac
}

mod_name_of() {
  case "$1" in
    all)     printf '所有功能' ;;
    media)   printf '媒体下载' ;;
    tasks)   printf '定时任务' ;;
    vault)   printf '密码保险柜' ;;
    ops)     printf '运维与网络' ;;
    studio)  printf '内容与插件' ;;
    sys)     printf '系统监控' ;;
    files)   printf '零拷贝文件' ;;
    shell)   printf '纯C极速终端' ;;
    publish) printf '短链与静态博客' ;;
    net)     printf '网络探针工具' ;;
    full)    printf '全功能工作台' ;;
    *)       printf '%s' "$1" ;;
  esac
}

csv_has() {
  list="$1"
  item="$2"
  case ",${list}," in
    *",all,"*) return 0 ;;
    *",${item},"*) return 0 ;;
    *) return 1 ;;
  esac
}

csv_add() {
  list="$1"
  item="$2"
  [ -n "$item" ] || { printf '%s' "$list"; return; }
  if [ "$item" = "all" ] || [ "$list" = "all" ]; then
    printf 'all'
    return
  fi
  if [ -z "$list" ]; then
    printf '%s' "$item"
  elif csv_has "$list" "$item"; then
    printf '%s' "$list"
  else
    printf '%s,%s' "$list" "$item"
  fi
}

csv_remove_item() {
  list="$1"
  rem="$2"
  if [ "$list" = "all" ]; then
    list="$ALL_MOD_KEYS"
  fi
  out=""
  for k in $(printf '%s' "$list" | tr ',' ' '); do
    [ "$k" = "$rem" ] && continue
    # Removing any Go module also disables the full all-in-one Go view
    if [ "$k" = "full" ]; then
      case "$rem" in
        media|tasks|vault|ops|studio) continue ;;
      esac
    fi
    out=$(csv_add "$out" "$k")
  done
  printf '%s' "$out"
}

csv_normalize() {
  list="$1"
  [ "$list" = "all" ] && { printf 'all'; return; }
  # Check if all 10 core modules are present -> collapse to "all"
  all_ten=1
  for k in media tasks vault ops studio sys files shell publish net; do
    if ! csv_has "$list" "$k"; then
      all_ten=0
      break
    fi
  done
  if [ "$all_ten" -eq 1 ]; then
    printf 'all'
    return
  fi
  # Canonical ordering
  out=""
  for k in media tasks vault ops studio full sys files shell publish net; do
    if csv_has "$list" "$k"; then
      out=$(csv_add "$out" "$k")
    fi
  done
  printf '%s' "$out"
}

csv_needs_go() {
  list="$1"
  [ "$list" = "all" ] && return 0
  for k in media tasks vault ops studio full; do
    csv_has "$list" "$k" && return 0
  done
  return 1
}

csv_human() {
  list="$1"
  if [ -z "$list" ]; then
    printf '无'
    return
  fi
  if [ "$list" = "all" ]; then
    printf '所有功能 (全部 10 模块)'
    return
  fi
  out=""
  for k in $(printf '%s' "$list" | tr ',' ' '); do
    [ "$k" = "full" ] && continue
    nm=$(mod_name_of "$k")
    if [ -z "$out" ]; then out="$nm"; else out="${out}, ${nm}"; fi
  done
  printf '%s' "$out"
}

read_installed_modules() {
  if [ ! -x "${NANO_DIR}/nano" ]; then
    printf ''
    return
  fi
  if [ -f /etc/nano.env ]; then
    val=$(grep '^NANO_MODULES=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    if [ -n "$val" ]; then
      printf '%s' "$val"
      return
    fi
  fi
  printf 'all'
}

parse_mod_selection() {
  raw="$1"
  cleaned=$(printf '%s' "$raw" | tr ',，;；/' '     ')
  out=""
  for tok in $cleaned; do
    k=$(mod_key_of "$tok")
    [ -n "$k" ] || return 1
    out=$(csv_add "$out" "$k")
  done
  [ -n "$out" ] || return 1
  printf '%s' "$out"
}

# ---- Interactive TTY helpers ----
read_tty() {
  printf '%s' "$1" >/dev/tty
  IFS= read -r REPLY </dev/tty || REPLY=""
}

mod_tag() {
  cur="$1"
  k="$2"
  if [ -n "$cur" ] && csv_has "$cur" "$k"; then
    printf '%s[已装]%s' "$C_GREEN" "$C_RESET"
  else
    printf '%s[未装]%s' "$C_DIM" "$C_RESET"
  fi
}

show_delete_menu() {
  cur=$(read_installed_modules)
  if [ -z "$cur" ]; then
    warn "当前尚未安装 NanoOS，无需删除。"
    return 1
  fi
  printf '\n%s==================================================%s\n' "$C_RED" "$C_RESET" >/dev/tty
  printf '%s  删除面板 / 移除指定功能%s\n' "$C_BOLD" "$C_RESET" >/dev/tty
  printf '%s==================================================%s\n' "$C_RED" "$C_RESET" >/dev/tty
  printf '  当前已装: %s\n\n' "$(csv_human "$cur")" >/dev/tty
  printf '   0. 所有功能（彻底删除 NanoOS 面板与服务）\n' >/dev/tty
  printf '   1. 媒体下载        %s\n' "$(mod_tag "$cur" media)" >/dev/tty
  printf '   2. 定时任务        %s\n' "$(mod_tag "$cur" tasks)" >/dev/tty
  printf '   3. 密码保险柜      %s\n' "$(mod_tag "$cur" vault)" >/dev/tty
  printf '   4. 运维与网络      %s\n' "$(mod_tag "$cur" ops)" >/dev/tty
  printf '   5. 内容与插件      %s\n' "$(mod_tag "$cur" studio)" >/dev/tty
  printf '   6. 系统监控        %s\n' "$(mod_tag "$cur" sys)" >/dev/tty
  printf '   7. 零拷贝文件      %s\n' "$(mod_tag "$cur" files)" >/dev/tty
  printf '   8. 纯 C 极速终端   %s\n' "$(mod_tag "$cur" shell)" >/dev/tty
  printf '   9. 短链与静态博客  %s\n' "$(mod_tag "$cur" publish)" >/dev/tty
  printf '  10. 网络探针与工具  %s\n' "$(mod_tag "$cur" net)" >/dev/tty
  printf '\n' >/dev/tty
  read_tty "输入你要删除的功能（多选如 1,3；回车返回）："
  choice=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
  [ -n "$choice" ] || return 1

  parsed=$(parse_mod_selection "$choice") || {
    warn "无效序号: ${choice}"
    return 1
  }
  if [ "$parsed" = "all" ]; then
    read_tty "是否同时删除数据目录 ${NANO_DATA}？[y/N]: "
    case "$REPLY" in
      y|Y|yes|YES) PURGE=1 ;;
    esac
    ACTION="uninstall"
    return 0
  fi
  REQ_REMOVE="$parsed"
  ACTION="remove"
  return 0
}

run_interactive_menu() {
  while :; do
    cur=$(read_installed_modules)
    printf '\n%s==================================================%s\n' "$C_CYAN" "$C_RESET" >/dev/tty
    printf '%s  NanoOS · 模块化安装管理%s (%s · %s)\n' "$C_BOLD" "$C_RESET" "$OS_ID" "$ARCH" >/dev/tty
    printf '%s==================================================%s\n' "$C_CYAN" "$C_RESET" >/dev/tty
    if [ -n "$cur" ]; then
      printf '  当前状态: %s已安装%s (%s)\n\n' "$C_GREEN" "$C_RESET" "$(csv_human "$cur")" >/dev/tty
    else
      printf '  当前状态: 未安装（2 文件极简架构 · 常驻 <1 MiB）\n\n' >/dev/tty
    fi
    printf '   0. 所有功能        全部 10 大模块（C微核 110 KiB + 按需 Go 引擎）\n' >/dev/tty
    printf '   1. 媒体下载        %s B站 / YouTube / HLS / WebDAV·S3 云搬运\n' "$(mod_tag "$cur" media)" >/dev/tty
    printf '   2. 定时任务        %s 青龙-lite Cron / 脚本 / 环境变量 / 拉库\n' "$(mod_tag "$cur" tasks)" >/dev/tty
    printf '   3. 密码保险柜      %s AES-256-GCM 密码库 / TOTP / 加密便签\n' "$(mod_tag "$cur" vault)" >/dev/tty
    printf '   4. 运维与网络      %s Uptime / DDNS / 诊断 / 测速 / 备份 / 隧道\n' "$(mod_tag "$cur" ops)" >/dev/tty
    printf '   5. 内容与插件      %s RSS 阅读器 / 图片工坊 / Webhook / 插件 / TG\n' "$(mod_tag "$cur" studio)" >/dev/tty
    printf '   6. 系统监控        %s 实时 CPU / 内存波形 / 进程查杀 / 日志 [纯C]\n' "$(mod_tag "$cur" sys)" >/dev/tty
    printf '   7. 零拷贝文件      %s sendfile 下载 / 流式上传 / 在线编辑 [纯C]\n' "$(mod_tag "$cur" files)" >/dev/tty
    printf '   8. 纯 C 极速终端   %s 0 Go 内存沙箱 Shell [纯C]\n' "$(mod_tag "$cur" shell)" >/dev/tty
    printf '   9. 短链与静态博客  %s 24×7 短链跳转 / 零 Go 静态建站 [纯C]\n' "$(mod_tag "$cur" publish)" >/dev/tty
    printf '  10. 网络探针与工具  %s 非阻塞 TCP/DNS 探针 / 编解码工具箱 [纯C]\n' "$(mod_tag "$cur" net)" >/dev/tty
    printf '  11. %s删除面板%s        卸载面板或删除指定已装功能\n' "$C_RED" "$C_RESET" >/dev/tty
    if [ "${IN_NOS_MENU:-0}" -eq 1 ]; then
      printf '  12. 返回主菜单      回到 NanoOS 主控制台\n\n' >/dev/tty
      read_tty "请输入序号（多选如 1,6,7；输入 12 / q / 回车返回主菜单）："
    else
      printf '\n' >/dev/tty
      read_tty "请输入序号（多选如 1,6,7；输入 q / 回车退出）："
    fi
    choice=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
    case "$choice" in
      ''|q|Q|b|B|back|BACK)
        if [ "${IN_NOS_MENU:-0}" -eq 1 ]; then
          return 1
        fi
        info "已退出。"
        exit 0
        ;;
      12)
        if [ "${IN_NOS_MENU:-0}" -eq 1 ]; then
          return 1
        fi
        ;;
    esac
    if [ "$choice" = "11" ]; then
      if show_delete_menu; then
        return 0
      fi
      continue
    fi
    parsed=$(parse_mod_selection "$choice") || {
      warn "序号无效: ${choice}，请输入 0-11（多选用逗号或空格分隔）"
      continue
    }
    REQ_MODULES="$parsed"
    INTERACTIVE_PICK=1
    ACTION="install"

    # Prompt port only on fresh install if user didn't pass --port
    if [ -z "$cur" ] && [ "$PORT_EXPLICIT" -eq 0 ]; then
      read_tty "请输入面板监听端口 [回车默认 ${NANO_PORT}]："
      p_in=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
      if [ -n "$p_in" ]; then
        NANO_PORT="$p_in"
        NANO_LISTEN=":${NANO_PORT}"
        PORT_EXPLICIT=1
      fi
    fi
    return 0
  done
}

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

  if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
    INIT_SYS="systemd"
  elif command -v rc-service >/dev/null 2>&1 && [ -x /sbin/openrc-run ]; then
    INIT_SYS="openrc"
  elif command -v systemctl >/dev/null 2>&1 && [ -d /etc/systemd/system ]; then
    INIT_SYS="systemd-offline"
  elif [ -d /etc/init.d ] && [ -x /sbin/openrc-run ]; then
    INIT_SYS="openrc-offline"
  else
    INIT_SYS="direct"
  fi
}

# ---- HTTP downloader ----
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

# ---- Service & env management ----
stop_service() {
  case "$INIT_SYS" in
    systemd) systemctl stop nano >/dev/null 2>&1 || true ;;
    openrc)  rc-service nano stop >/dev/null 2>&1 || true ;;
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

set_env_kv() {
  key="$1"
  val="$2"
  tmp_env="${NANO_DIR}/.nano.env.tmp"
  umask 077
  if [ -f /etc/nano.env ]; then
    grep -v "^${key}=" /etc/nano.env > "$tmp_env" 2>/dev/null || true
  else
    : > "$tmp_env"
  fi
  printf '%s=%s\n' "$key" "$val" >> "$tmp_env"
  mv -f "$tmp_env" /etc/nano.env
  chmod 600 /etc/nano.env
  umask 022
}

set_env_kv_quoted() {
  key="$1"
  val="$2"
  esc=$(printf '%s' "$val" | sed 's/\\/\\\\/g; s/"/\\"/g')
  set_env_kv "$key" "\"${esc}\""
}

load_env_file_safe() {
  [ -f /etc/nano.env ] || return 0
  while IFS= read -r _line || [ -n "$_line" ]; do
    case "$_line" in
      ''|'#'*) continue ;;
      *=*)
        _k=$(printf '%s' "$_line" | cut -d= -f1)
        _v=$(printf '%s' "$_line" | cut -d= -f2-)
        case "$_v" in
          \"*\")
            _v=${_v#\"}
            _v=${_v%\"}
            _v=$(printf '%s' "$_v" | sed 's/\\"/"/g; s/\\\\/\\/g')
            ;;
          \'*\')
            _v=${_v#\'}
            _v=${_v%\'}
            ;;
        esac
        case "$_k" in
          [A-Za-z_][A-Za-z0-9_]*) export "$_k=$_v" ;;
        esac
        ;;
    esac
  done < /etc/nano.env
}

resolve_nano_cgroup_dir() {
  if [ "$INIT_SYS" = "systemd" ] && command -v systemctl >/dev/null 2>&1; then
    _cg=$(systemctl show -p ControlGroup --value nano 2>/dev/null || true)
    if [ -n "$_cg" ] && [ -d "/sys/fs/cgroup${_cg}" ] && [ -r "/sys/fs/cgroup${_cg}/memory.current" ]; then
      printf '/sys/fs/cgroup%s' "$_cg"
      return 0
    fi
  fi
  if [ -r /proc/self/cgroup ]; then
    _cg=$(awk -F: '$1=="0" && $2=="" {print $3; exit}' /proc/self/cgroup 2>/dev/null || true)
    if [ -n "$_cg" ] && [ -d "/sys/fs/cgroup${_cg}" ] && [ -r "/sys/fs/cgroup${_cg}/memory.current" ]; then
      if [ "$_cg" = "/" ]; then
        printf '/sys/fs/cgroup'
      else
        printf '/sys/fs/cgroup%s' "$_cg"
      fi
      return 0
    fi
  fi
  if [ -r /sys/fs/cgroup/memory.current ]; then
    printf '/sys/fs/cgroup'
    return 0
  fi
  return 1
}

read_mem_summary_str() {
  _cdir=""
  _cdir=$(resolve_nano_cgroup_dir || true)
  if [ -n "$_cdir" ] && [ -r "${_cdir}/memory.current" ] && [ -r "${_cdir}/memory.max" ]; then
    _cb=$(cat "${_cdir}/memory.current" 2>/dev/null || echo 0)
    _mb=$(cat "${_cdir}/memory.max" 2>/dev/null || echo max)
    if [ "$_mb" != "max" ] && [ "$_mb" -gt 0 ] 2>/dev/null && [ "$_mb" -lt 70368744177664 ] 2>/dev/null; then
      _cm=$(awk "BEGIN{printf \"%.2f\", ${_cb}/1048576}")
      _mm=$(awk "BEGIN{printf \"%.0f\", ${_mb}/1048576}")
      printf '%s / %s MiB' "$_cm" "$_mm"
      return 0
    fi
    if [ "$_cdir" != "/sys/fs/cgroup" ]; then
      _cm=$(awk "BEGIN{printf \"%.2f\", ${_cb}/1048576}")
      printf '服务 %s MiB' "$_cm"
      return 0
    fi
  fi
  if [ -r /proc/meminfo ]; then
    _tot=$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo 2>/dev/null || echo 0)
    _avl=$(awk '/^MemAvailable:/ {print $2; exit}' /proc/meminfo 2>/dev/null || echo 0)
    if [ "$_tot" -gt 0 ] 2>/dev/null; then
      awk "BEGIN{printf \"整机 %.0f / %.0f MiB\", (${_tot}-${_avl})/1024, ${_tot}/1024}"
      return 0
    fi
  fi
  printf ''
}

write_env_file() {
  mods="$1"
  if [ -f /etc/nano.env ]; then
    if [ "$PORT_EXPLICIT" -eq 1 ]; then
      set_env_kv "NANO_LISTEN" "$NANO_LISTEN"
    else
      cur_listen=$(grep '^NANO_LISTEN=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
      if [ -n "$cur_listen" ]; then
        NANO_LISTEN="$cur_listen"
        NANO_PORT=$(printf '%s' "$NANO_LISTEN" | sed 's/.*://')
      fi
    fi
    set_env_kv "NANO_DATA_DIR" "$NANO_DATA"
    set_env_kv "NANO_BIN_DIR" "$NANO_DIR"
    set_env_kv "NANO_MODULES" "$mods"
    set_env_kv "TMPDIR" "${NANO_DATA}/tmp"
    info "更新配置 /etc/nano.env（监听 ${NANO_LISTEN} · 模块 ${mods}）"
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
    printf 'NANO_MODULES=%s\n' "$mods"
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
EOF
  cat >> /etc/init.d/nano <<'EOF'

start_pre() {
	if [ -f /etc/nano.env ]; then
		while IFS= read -r _line || [ -n "$_line" ]; do
			case "$_line" in
				''|'#'*) continue ;;
				*=*)
					_k=$(printf '%s' "$_line" | cut -d= -f1)
					_v=$(printf '%s' "$_line" | cut -d= -f2-)
					case "$_v" in
						\"*\")
							_v=${_v#\"}
							_v=${_v%\"}
							_v=$(printf '%s' "$_v" | sed 's/\\"/"/g; s/\\\\/\\/g')
							;;
						\'*\')
							_v=${_v#\'}
							_v=${_v%\'}
							;;
					esac
					case "$_k" in
						[A-Za-z_][A-Za-z0-9_]*) export "$_k=$_v" ;;
					esac
					;;
			esac
		done < /etc/nano.env
	fi
EOF
  cat >> /etc/init.d/nano <<EOF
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
MemoryAccounting=yes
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
  pw_injected=0
  if [ -n "$NANO_PASSWORD" ] && [ ! -f "${NANO_DATA}/auth.json" ]; then
    set_env_kv_quoted "NANO_ADMIN_PASSWORD" "$NANO_PASSWORD"
    pw_injected=1
  fi
  case "$INIT_SYS" in
    systemd) systemctl restart nano ;;
    openrc)  rc-service nano restart ;;
    direct|systemd-offline|openrc-offline)
      stop_service
      load_env_file_safe
      touch /var/log/nano.log
      setsid "${NANO_DIR}/nano" hub </dev/null >>/var/log/nano.log 2>&1 &
      echo "$!" > /run/nano.pid
      ;;
  esac
  if [ "$pw_injected" -eq 1 ]; then
    w=0
    while [ "$w" -lt 20 ] && [ ! -f "${NANO_DATA}/auth.json" ]; do
      sleep 0.5 2>/dev/null || sleep 1
      w=$((w + 1))
    done
    grep -v '^NANO_ADMIN_PASSWORD=' /etc/nano.env > "${NANO_DIR}/.nano.env.clean" 2>/dev/null || true
    mv -f "${NANO_DIR}/.nano.env.clean" /etc/nano.env
    chmod 600 /etc/nano.env
  fi
}

install_manager_cmd() {
  # Save local copy of this script so `nano-menu` works anytime offline/online.
  mkdir -p /usr/local/bin 2>/dev/null || true
  if [ -n "$STAGING" ] && [ -f "${STAGING}/install.sh" ]; then
    cp -f "${STAGING}/install.sh" "${NANO_DIR}/manage.sh"
  elif [ -f "$0" ] && grep -q 'NANO_MODULES' "$0" 2>/dev/null; then
    if [ "$(cd "$(dirname "$0")" && pwd)/$(basename "$0")" != "${NANO_DIR}/manage.sh" ]; then
      cp -f "$0" "${NANO_DIR}/manage.sh"
    fi
  elif [ -n "$FROM_DIR" ] && [ -f "${FROM_DIR}/install.sh" ]; then
    cp -f "${FROM_DIR}/install.sh" "${NANO_DIR}/manage.sh"
  fi
  if [ -f "${NANO_DIR}/manage.sh" ]; then
    chmod 755 "${NANO_DIR}/manage.sh"
    ln -sf "${NANO_DIR}/manage.sh" /usr/local/bin/nos 2>/dev/null || true
    ln -sf "${NANO_DIR}/manage.sh" /usr/local/bin/nano-menu 2>/dev/null || true
  fi
}

# ---- Status & Uninstall & Remove Modules ----
do_status() {
  detect_system
  cur_m=$(read_installed_modules)
  printf '%sNanoOS 状态检查%s (%s · %s · init=%s)\n' "$C_BOLD" "$C_RESET" "$OS_PRETTY" "$ARCH" "$INIT_SYS"
  if [ -f /etc/nano.env ]; then
    cur_listen=$(grep '^NANO_LISTEN=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    if [ -n "$cur_listen" ]; then
      NANO_PORT=$(printf '%s' "$cur_listen" | sed 's/.*://')
    fi
  fi
  if [ -x "${NANO_DIR}/nano" ]; then
    info "已装模块: $(csv_human "$cur_m") (${cur_m})"
    print_access_urls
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
  mem_sum=$(read_mem_summary_str || true)
  if [ -n "$mem_sum" ]; then
    info "内存占用: ${mem_sum}"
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
      rm -f /etc/systemd/system/nano.service /etc/systemd/system/nano.service.d/mem.conf
      rmdir /etc/systemd/system/nano.service.d 2>/dev/null || true
      [ "$INIT_SYS" = "systemd" ] && systemctl daemon-reload >/dev/null 2>&1 || true
      ;;
    openrc|openrc-offline)
      command -v rc-update >/dev/null 2>&1 && rc-update del nano default >/dev/null 2>&1 || true
      rm -f /etc/init.d/nano
      ;;
  esac
  rm -f "${NANO_DIR}/nano" "${NANO_DIR}/nano-full" "${NANO_DIR}/manage.sh" \
        "${NANO_DIR}"/nano-c-* "${NANO_DIR}"/nano-mod-* \
        /usr/local/bin/nano-cli /usr/local/bin/nano-menu /usr/local/bin/nos
  if [ "$PURGE" -eq 1 ]; then
    rm -rf "${NANO_DATA}" /etc/nano.env /var/log/nano.log
    rmdir "${NANO_DIR}" 2>/dev/null || true
    ok "已彻底删除 NanoOS（含数据目录与配置）"
  else
    ok "已删除 NanoOS 程序与服务（数据保留在 ${NANO_DATA}；加 --purge 可彻底清理）"
  fi
}

do_remove_modules() {
  require_root
  detect_system
  parsed=$(parse_mod_selection "$REQ_REMOVE") || die "无效的删除模块参数: ${REQ_REMOVE}"
  if [ "$parsed" = "all" ]; then
    do_uninstall
    return 0
  fi
  cur=$(read_installed_modules)
  [ -n "$cur" ] || die "当前尚未安装 NanoOS"

  next="$cur"
  for k in $(printf '%s' "$parsed" | tr ',' ' '); do
    next=$(csv_remove_item "$next" "$k")
  done
  next=$(csv_normalize "$next")

  if [ -z "$next" ]; then
    warn "所有功能均已移除，将卸载整个 NanoOS 面板。"
    do_uninstall
    return 0
  fi

  set_env_kv "NANO_MODULES" "$next"
  # Reclaim 10 MiB disk immediately if no Go modules remain
  if ! csv_needs_go "$next" && [ -f "${NANO_DIR}/nano-full" ]; then
    rm -f "${NANO_DIR}/nano-full" /usr/local/bin/nano-cli
    ok "已无 Go 模块，自动移除 nano-full（释放 ~10 MiB 磁盘，仅保留 108 KiB C微核）"
  fi
  ok "已移除模块: $(csv_human "$parsed")"
  ok "当前保留模块: $(csv_human "$next") (${next})"

  if [ "$NO_START" -eq 0 ]; then
    info "正在重启 NanoOS 使新模块配置生效..."
    start_service
    ok "服务已重载"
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
  if [ ! -f "${out}/nano" ]; then
    found=$(find "$out" -maxdepth 2 -type f -name 'nano' | head -n 1 || true)
    if [ -n "$found" ]; then
      sub=$(dirname "$found")
      [ -f "${sub}/nano" ] && mv -f "${sub}/nano" "${out}/nano"
      [ -f "${sub}/nano-full" ] && mv -f "${sub}/nano-full" "${out}/nano-full"
      [ -f "${sub}/install.sh" ] && mv -f "${sub}/install.sh" "${out}/install.sh"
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
      [ -f "${FROM_DIR}/SHA256SUMS" ] && verify_sha256_file "${FROM_DIR}/SHA256SUMS" "${FROM_DIR}/nano-linux-${ARCH}.tar.gz"
      extract_tarball "${FROM_DIR}/nano-linux-${ARCH}.tar.gz" "$STAGING"
    elif [ -f "${FROM_DIR}/nano" ] && [ -f "${FROM_DIR}/nano-full" ]; then
      cp -f "${FROM_DIR}/nano" "${STAGING}/nano"
      cp -f "${FROM_DIR}/nano-full" "${STAGING}/nano-full"
      [ -f "${FROM_DIR}/SHA256SUMS" ] && cp -f "${FROM_DIR}/SHA256SUMS" "${STAGING}/SHA256SUMS"
    elif [ -f "${FROM_DIR}/nano-hub-c" ] && [ -f "${FROM_DIR}/nano-full" ]; then
      cp -f "${FROM_DIR}/nano-hub-c" "${STAGING}/nano"
      cp -f "${FROM_DIR}/nano-full" "${STAGING}/nano-full"
    else
      die "本地目录 ${FROM_DIR} 未找到安装包"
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
      die "下载失败: ${dl_url}\n提示：国内网络可加 --mirror https://gh-proxy.com/ ；离线安装可用 --from-dir <目录>。"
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
    die "磁盘可用空间不足 24 MiB（当前剩余 $((avail_kb / 1024)) MiB）"
  fi
}

check_port_conflict() {
  [ ! -f "${NANO_DIR}/nano" ] || return 0
  busy=0
  if command -v ss >/dev/null 2>&1; then
    ss -tln 2>/dev/null | grep -E "[:.]${NANO_PORT}[[:space:]]" >/dev/null 2>&1 && busy=1
  elif command -v netstat >/dev/null 2>&1; then
    netstat -tln 2>/dev/null | grep -E "[:.]${NANO_PORT}[[:space:]]" >/dev/null 2>&1 && busy=1
  fi
  [ "$busy" -eq 0 ] || warn "端口 ${NANO_PORT} 当前已被占用！可改用 --port 8080"
}

detect_host_ips() {
  IPV4=""
  IPV6=""
  if command -v ip >/dev/null 2>&1; then
    IPV4=$(ip -4 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | head -n 1 || true)
    IPV6=$(ip -6 -o addr show scope global 2>/dev/null | awk '{print $4}' | cut -d/ -f1 | grep -v '^fd' | grep -v '^fc' | head -n 1 || true)
  fi
}

# ---- Main install / modular add flow ----
do_install() {
  require_root
  detect_system

  # Resolve target module set (merge with already-installed modules unless "all" or explicit --modules on fresh)
  sel="${REQ_MODULES:-all}"
  sel=$(parse_mod_selection "$sel") || die "无效模块列表: ${REQ_MODULES}"
  cur_m=$(read_installed_modules)
  if [ "$sel" = "all" ]; then
    final_mods="all"
  elif [ "$INTERACTIVE_PICK" -eq 1 ] && [ -n "$cur_m" ]; then
    if [ "$cur_m" = "all" ]; then
      info "当前已安装所有功能（如需移除指定功能，请选 11. 删除面板）"
      final_mods="all"
    else
      merged="$cur_m"
      for k in $(printf '%s' "$sel" | tr ',' ' '); do
        merged=$(csv_add "$merged" "$k")
      done
      final_mods=$(csv_normalize "$merged")
    fi
  else
    final_mods=$(csv_normalize "$sel")
  fi

  info "目标环境: ${OS_PRETTY} · ${ARCH} · init=${INIT_SYS}"
  info "目标模块: $(csv_human "$final_mods") (${final_mods})"
  check_disk_space
  check_port_conflict

  WAS_FRESH=0
  [ ! -f "${NANO_DATA}/auth.json" ] && WAS_FRESH=1

  acquire_binaries
  write_env_file "$final_mods"
  case "$INIT_SYS" in
    openrc|openrc-offline)   install_openrc_service ;;
    systemd|systemd-offline) install_systemd_service ;;
    direct)                  warn "未检测到 systemd 或 OpenRC，将使用后台守护模式运行" ;;
  esac

  mv -f "${STAGING}/nano" "${NANO_DIR}/nano"
  if csv_needs_go "$final_mods"; then
    mv -f "${STAGING}/nano-full" "${NANO_DIR}/nano-full"
    mkdir -p /usr/local/bin 2>/dev/null || true
    ln -sf "${NANO_DIR}/nano-full" /usr/local/bin/nano-cli 2>/dev/null || true
  else
    rm -f "${NANO_DIR}/nano-full" /usr/local/bin/nano-cli
  fi
  rm -f "${NANO_DIR}"/nano-c-* "${NANO_DIR}"/nano-mod-* "${NANO_DIR}/.nano-hub.prev"
  install_manager_cmd
  calc_mem_bounds
  if [ -z "$MEM_CUR_MB" ]; then
    apply_mem_limit_mb "$MEM_Y_DEF"
    info "已自动应用默认内存上限: ${MEM_Y_DEF} MiB (可随时用 nos mem 调整，最低 ${MEM_X_MIN} MiB)"
  elif [ "$MEM_CUR_MB" -lt "$MEM_X_MIN" ] 2>/dev/null; then
    apply_mem_limit_mb "$MEM_Y_DEF"
    info "检测到当前上限 ${MEM_CUR_MB} MiB 低于模块安全下限 ${MEM_X_MIN} MiB，已自动调整为 ${MEM_Y_DEF} MiB"
  elif [ "$INIT_SYS" = "systemd" ] || [ "$INIT_SYS" = "systemd-offline" ]; then
    if ! grep -q "^MemoryMax=${MEM_CUR_MB}M$" /etc/systemd/system/nano.service.d/mem.conf 2>/dev/null; then
      apply_mem_limit_mb "$MEM_CUR_MB"
      info "已同步 systemd 内存上限 drop-in: MemoryMax=${MEM_CUR_MB}M"
    fi
  fi
  sync
  _cg_rec=$(resolve_nano_cgroup_dir || true)
  if [ -n "$_cg_rec" ] && [ -w "${_cg_rec}/memory.reclaim" ]; then
    printf '16777216' > "${_cg_rec}/memory.reclaim" 2>/dev/null || true
  fi

  nano_sz=$(ls -lh "${NANO_DIR}/nano" | awk '{print $5}')
  if [ -f "${NANO_DIR}/nano-full" ]; then
    full_sz=$(ls -lh "${NANO_DIR}/nano-full" | awk '{print $5}')
    bin_desc="2 文件: ${nano_sz} + ${full_sz}"
  else
    bin_desc="纯 C 极简模式: 仅 1 文件 ${nano_sz}（0 Go 体积）"
  fi
  ok "已原子写入程序 (${bin_desc})"

  if [ "$NO_START" -eq 1 ]; then
    ok "已完成安装（--no-start 模式，未启动服务）"
    return 0
  fi

  info "正在启动 NanoOS 服务..."
  log_lines_before=0
  [ -f /var/log/nano.log ] && log_lines_before=$(wc -l < /var/log/nano.log 2>/dev/null || echo 0)
  start_service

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
  printf '  已装模块 : %s\n' "$(csv_human "$final_mods")"
  printf '  程序体积 : %s (%s)\n' "$NANO_DIR" "$bin_desc"
  printf '  数据目录 : %s\n' "$NANO_DATA"
  printf '  本地入口 : http://127.0.0.1:%s\n' "$NANO_PORT"
  if [ -n "$IPV4" ]; then printf '  IPv4 入口: http://%s:%s\n' "$IPV4" "$NANO_PORT"; fi
  if [ -n "$IPV6" ]; then printf '  IPv6 入口: http://[%s]:%s\n' "$IPV6" "$NANO_PORT"; fi
  if [ "$WAS_FRESH" -eq 1 ] && [ -n "$init_pw" ]; then
    printf '  初始密码 : %s%s%s  (请立即保存)\n' "$C_YELLOW" "$init_pw" "$C_RESET"
  elif [ "$WAS_FRESH" -eq 0 ]; then
    printf '  登录密码 : 沿用原密码（数据无损保留）\n'
  fi
  case "$INIT_SYS" in
    systemd) printf '  服务管理 : systemctl status|restart|stop nano\n' ;;
    openrc)  printf '  服务管理 : rc-service nano status|restart|stop\n' ;;
    *)       printf '  服务日志 : tail -f /var/log/nano.log\n' ;;
  esac
  printf '  快捷指令 : 随时敲 %snos%s 拉起控制台 | %snos up%s 启动 | %snos menu%s 增删模块\n' "$C_CYAN" "$C_RESET" "$C_CYAN" "$C_RESET" "$C_CYAN" "$C_RESET"
  printf '%s==================================================%s\n' "$C_GREEN" "$C_RESET"
}

# ---- Quick control helpers for `nos` ----
load_configured_port() {
  if [ -f /etc/nano.env ]; then
    cur_listen=$(grep '^NANO_LISTEN=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    if [ -n "$cur_listen" ]; then
      NANO_LISTEN="$cur_listen"
      NANO_PORT=$(printf '%s' "$NANO_LISTEN" | sed 's/.*://')
    fi
  fi
}

print_access_urls() {
  load_configured_port
  detect_host_ips
  printf '  本地地址 : http://127.0.0.1:%s\n' "$NANO_PORT"
  if [ -n "$IPV4" ]; then printf '  IPv4 地址: http://%s:%s\n' "$IPV4" "$NANO_PORT"; fi
  if [ -n "$IPV6" ]; then printf '  IPv6 地址: http://[%s]:%s\n' "$IPV6" "$NANO_PORT"; fi
}

wait_healthy() {
  load_configured_port
  i=0
  while [ "$i" -lt 16 ]; do
    if http_probe "http://127.0.0.1:${NANO_PORT}/api/health" | grep -q '"ok":true'; then
      return 0
    fi
    sleep 0.5 2>/dev/null || sleep 1
    i=$((i + 1))
  done
  return 1
}

do_up() {
  require_root
  detect_system
  [ -x "${NANO_DIR}/nano" ] || die "尚未安装 NanoOS，请先运行安装脚本"
  load_configured_port
  if http_probe "http://127.0.0.1:${NANO_PORT}/api/health" | grep -q '"ok":true'; then
    ok "NanoOS 面板已在运行中"
    print_access_urls
    return 0
  fi
  info "正在拉起 NanoOS 面板..."
  start_service
  if wait_healthy; then
    ok "NanoOS 面板已拉起"
    print_access_urls
  else
    warn "拉起超时，请检查日志: nos log"
  fi
}

do_stop() {
  require_root
  detect_system
  stop_service
  ok "NanoOS 面板已停止（运行 nos up 可重新拉起）"
}

do_restart() {
  require_root
  detect_system
  [ -x "${NANO_DIR}/nano" ] || die "尚未安装 NanoOS"
  info "正在重启 NanoOS 面板..."
  start_service
  if wait_healthy; then
    ok "NanoOS 面板已重启"
    print_access_urls
  else
    warn "重启后健康检查超时，请查看 nos log"
  fi
}

do_log() {
  if [ -f /var/log/nano.log ]; then
    tail -n 40 /var/log/nano.log
  else
    warn "暂无日志文件 /var/log/nano.log"
  fi
}

do_set_port() {
  require_root
  detect_system
  [ -x "${NANO_DIR}/nano" ] || die "尚未安装 NanoOS"
  p="$NEW_PORT"
  if [ -z "$p" ]; then
    has_tty || die "请指定端口，例如: nos port 8080"
    load_configured_port
    read_tty "请输入新监听端口（当前 ${NANO_PORT}）："
    p=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
  fi
  case "$p" in
    ''|*[!0-9]*) die "无效端口号: ${p}" ;;
  esac
  [ "$p" -ge 1 ] && [ "$p" -le 65535 ] || die "端口范围应为 1-65535"
  NANO_PORT="$p"
  NANO_LISTEN=":${p}"
  set_env_kv "NANO_LISTEN" ":${p}"
  info "端口已修改为 ${p}，正在重启生效..."
  start_service
  if wait_healthy; then
    ok "新端口已生效"
    print_access_urls
  else
    warn "重启后检测未通过，请查看 nos log"
  fi
}

do_passwd() {
  require_root
  detect_system
  [ -x "${NANO_DIR}/nano" ] || die "尚未安装 NanoOS"
  pw="$NANO_PASSWORD"
  if [ -z "$pw" ]; then
    has_tty || die "请用 --password 指定新密码"
    read_tty "请输入新管理员密码（至少 6 位，留空取消）："
    pw=$(printf '%s' "$REPLY" | tr -d '\r')
    [ -n "$pw" ] || { info "已取消"; return 0; }
  fi
  [ "${#pw}" -ge 6 ] || die "密码长度不能少于 6 位"
  rm -f "${NANO_DATA}/auth.json"
  NANO_PASSWORD="$pw"
  info "正在重置管理员密码并重启面板..."
  start_service
  if wait_healthy; then
    ok "管理员密码已重置生效"
  else
    warn "重启后检测未通过，请查看 nos log"
  fi
}

do_update() {
  require_root
  detect_system
  ensure_fetch_tool
  load_configured_port
  cur_ver=""
  if health=$(http_probe "http://127.0.0.1:${NANO_PORT}/api/health"); then
    cur_ver=$(printf '%s' "$health" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1 || true)
  fi
  [ -n "$cur_ver" ] || cur_ver="未知"
  info "正在检测 GitHub 最新版本 (${NANO_REPO})..."
  api_url="https://api.github.com/repos/${NANO_REPO}/releases/latest"
  rel_json=$(http_probe "$api_url" || true)
  latest_tag=""
  if [ -n "$rel_json" ]; then
    latest_tag=$(printf '%s' "$rel_json" | tr '\n' ' ' | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1 || true)
  fi
  if [ -n "$latest_tag" ]; then
    latest_clean=$(printf '%s' "$latest_tag" | sed 's/^v//')
    printf '  当前版本: %s\n' "$cur_ver"
    printf '  最新版本: %s\n' "$latest_tag"
    if [ "$cur_ver" = "$latest_clean" ]; then
      ok "当前已是最新版本 (${latest_tag})"
      if has_tty && [ "$AUTO_YES" -eq 0 ]; then
        read_tty "是否仍要强制重装 ${latest_tag}？[y/N]："
        case "$REPLY" in
          y|Y|yes|YES) ;;
          *) return 0 ;;
        esac
      else
        return 0
      fi
    elif has_tty && [ "$AUTO_YES" -eq 0 ]; then
      read_tty "发现新版本 ${latest_tag}，是否立即无损更新？[Y/n]："
      case "$REPLY" in
        n|N|no|NO) info "已取消更新"; return 0 ;;
      esac
    fi
  else
    warn "未能获取 GitHub Release 版本信息，将直接尝试拉取 latest 包"
  fi
  cur_m=$(read_installed_modules)
  [ -n "$cur_m" ] || cur_m="all"
  REQ_MODULES="$cur_m"
  AUTO_YES=1
  do_install
  AUTO_YES=0
}

# ---- Memory limit helpers (dynamic x_min / y_default / host_max) ----
calc_mem_bounds() {
  # Sets MEM_X_MIN, MEM_Y_DEF, MEM_MAX_MB, MEM_HOST_MB, MEM_CUR_MB
  mods=$(read_installed_modules)
  [ -n "$mods" ] || mods="all"
  if csv_needs_go "$mods"; then
    MEM_X_MIN=32
  else
    MEM_X_MIN=8
  fi

  MEM_HOST_MB=0
  MEM_MAX_MB=0
  cg_max_b=0
  # Read host/container outer ceiling (root cgroup v2 or /proc/meminfo), NEVER nano.service's
  # own MemoryMax drop-in — otherwise lowering the limit once would lock MEM_MAX_MB forever.
  if [ -r /sys/fs/cgroup/memory.max ]; then
    raw_cm=$(cat /sys/fs/cgroup/memory.max 2>/dev/null || echo "")
    case "$raw_cm" in
      ''|max) ;;
      *) cg_max_b="$raw_cm" ;;
    esac
  fi
  if [ "$cg_max_b" -gt 0 ] 2>/dev/null && [ "$cg_max_b" -lt 70368744177664 ] 2>/dev/null; then
    MEM_HOST_MB=$((cg_max_b / 1048576))
    MEM_MAX_MB="$MEM_HOST_MB"
  elif [ -r /proc/meminfo ]; then
    mt_kb=$(awk '/^MemTotal:/ {print $2; exit}' /proc/meminfo 2>/dev/null || echo 0)
    MEM_HOST_MB=$((mt_kb / 1024))
    MEM_MAX_MB=$((MEM_HOST_MB * 90 / 100))
  fi
  [ "$MEM_MAX_MB" -ge "$MEM_X_MIN" ] || MEM_MAX_MB="$MEM_X_MIN"

  if ! csv_needs_go "$mods"; then
    MEM_Y_DEF=16
  elif [ "$MEM_HOST_MB" -gt 0 ] && [ "$MEM_HOST_MB" -le 128 ]; then
    MEM_Y_DEF=$((MEM_HOST_MB * 78 / 100))
  elif [ "$MEM_HOST_MB" -le 1024 ]; then
    MEM_Y_DEF=64
  else
    MEM_Y_DEF=128
  fi
  [ "$MEM_Y_DEF" -ge "$MEM_X_MIN" ] || MEM_Y_DEF="$MEM_X_MIN"
  [ "$MEM_Y_DEF" -le "$MEM_MAX_MB" ] || MEM_Y_DEF="$MEM_MAX_MB"

  MEM_CUR_MB=""
  if [ -f /etc/nano.env ]; then
    MEM_CUR_MB=$(grep '^NANO_MEM_LIMIT_MB=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
  fi
}

apply_mem_limit_mb() {
  target_mb="$1"
  high_mb=$((target_mb * 78 / 100))
  [ "$high_mb" -ge 8 ] || high_mb=8
  set_env_kv "NANO_MEM_LIMIT_MB" "$target_mb"
  set_env_kv "NANO_MEM_HIGH_MB" "$high_mb"
  if [ "$INIT_SYS" = "systemd" ] || [ "$INIT_SYS" = "systemd-offline" ]; then
    mkdir -p /etc/systemd/system/nano.service.d
    cat > /etc/systemd/system/nano.service.d/mem.conf <<EOF
[Service]
MemoryAccounting=yes
MemoryHigh=${high_mb}M
MemoryMax=${target_mb}M
EOF
    if [ "$INIT_SYS" = "systemd" ]; then
      systemctl daemon-reload >/dev/null 2>&1 || true
      if systemctl is-active --quiet nano 2>/dev/null; then
        systemctl set-property --runtime nano "MemoryHigh=${high_mb}M" "MemoryMax=${target_mb}M" >/dev/null 2>&1 || true
      fi
    fi
  fi
}

do_set_mem() {
  require_root
  detect_system
  [ -x "${NANO_DIR}/nano" ] || die "尚未安装 NanoOS"
  calc_mem_bounds
  cur_show="${MEM_CUR_MB:-${MEM_Y_DEF}(默认)}"
  m="$NEW_MEM_MB"
  if [ -z "$m" ]; then
    has_tty || die "请指定内存上限(MiB)，例如: nos mem ${MEM_Y_DEF}"
    printf '\n%s--- 自定义 NanoOS 内存上限 ---%s\n' "$C_BOLD" "$C_RESET" >/dev/tty
    printf '  当前上限 : %s MiB\n' "$cur_show" >/dev/tty
    printf '  推荐默认 : %s MiB (开机自适应)\n' "$MEM_Y_DEF" >/dev/tty
    printf '  允许范围 : %s ~ %s MiB (纯C最低 8M / 含Go最低 32M)\n\n' "$MEM_X_MIN" "$MEM_MAX_MB" >/dev/tty
    read_tty "请输入新的内存上限(MiB，留空取消)："
    m=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//;s/[mM][bB]*$//')
    [ -n "$m" ] || { info "已取消"; return 0; }
  fi
  case "$m" in
    ''|*[!0-9]*) die "无效数值: ${m}" ;;
  esac
  if [ "$m" -lt "$MEM_X_MIN" ]; then
    die "不能低于安全下限 ${MEM_X_MIN} MiB（纯C模式最低 8 MiB，含Go模式最低 32 MiB）"
  fi
  if [ "$m" -gt "$MEM_MAX_MB" ]; then
    die "超过可用上限 ${MEM_MAX_MB} MiB（宿主机总计 ${MEM_HOST_MB} MiB）"
  fi
  apply_mem_limit_mb "$m"
  if [ "$INIT_SYS" = "systemd" ]; then
    _eff_max=$(systemctl show -p MemoryMax --value nano 2>/dev/null || echo "")
    if [ -n "$_eff_max" ] && [ "$_eff_max" != "infinity" ] && [ "$_eff_max" != "[not set]" ]; then
      ok "内存上限已实时生效: MemoryMax=${m}M / MemoryHigh=$((m * 78 / 100))M（内核生效: ${_eff_max} B）"
    else
      warn "已写入 drop-in (${m}M)，但 systemd 当前未报告有限 MemoryMax（${_eff_max:-unknown}）；请尝试 nos restart 或确认宿主机启用了 cgroup v2 memory 控制器"
    fi
  else
    ok "内存上限已写入配置: ${m} MiB（重启面板生效）"
  fi
}

do_basic_info() {
  detect_system
  load_configured_port
  cur_m=$(read_installed_modules)
  cur_dom=""
  cur_idle="$NANO_IDLE_SEC"
  if [ -f /etc/nano.env ]; then
    cur_dom=$(grep '^NANO_DOMAIN=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    v_idle=$(grep '^NANO_HUB_IDLE_SEC=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    [ -n "$v_idle" ] && cur_idle="$v_idle"
  fi
  run_st="已停止"
  cur_ver="未知"
  if health=$(http_probe "http://127.0.0.1:${NANO_PORT}/api/health"); then
    run_st="运行中"
    v=$(printf '%s' "$health" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1 || true)
    [ -n "$v" ] && cur_ver="$v"
  fi
  detect_host_ips
  printf '\n%s================ NanoOS 基础信息 ================%s\n' "$C_CYAN" "$C_RESET"
  printf '  运行状态 : %s (v%s · %s · %s)\n' "$run_st" "$cur_ver" "$OS_ID" "$ARCH"
  printf '  监听端口 : %s\n' "$NANO_PORT"
  if [ -n "$cur_dom" ]; then printf '  绑定域名 : %s\n' "$cur_dom"; else printf '  绑定域名 : (未设置，可在「4.修改信息」中配置)\n'; fi
  if [ -n "$IPV4" ]; then printf '  IPv4 入口: http://%s:%s\n' "$IPV4" "$NANO_PORT"; fi
  if [ -n "$IPV6" ]; then printf '  IPv6 入口: http://[%s]:%s\n' "$IPV6" "$NANO_PORT"; fi
  if [ -n "$cur_dom" ]; then printf '  域名入口 : http://%s:%s\n' "$cur_dom" "$NANO_PORT"; fi
  if [ -f "${NANO_DATA}/auth.json" ]; then
    printf '  登录密码 : 已设置 (PBKDF2 哈希存储不可查看，忘记请选 4 重置)\n'
  else
    printf '  登录密码 : 首次启动自动生成（详见 nos log）\n'
  fi
  printf '  已装模块 : %s (%s)\n' "$(csv_human "$cur_m")" "$cur_m"
  calc_mem_bounds
  printf '  内存上限 : %s MiB (可调范围 %s ~ %s MiB，推荐默认 %s MiB)\n' "${MEM_CUR_MB:-${MEM_Y_DEF}(默认)}" "$MEM_X_MIN" "$MEM_MAX_MB" "$MEM_Y_DEF"
  printf '  闲置回落 : %s 秒\n' "$cur_idle"
  printf '  安装目录 : %s   数据目录 : %s\n' "$NANO_DIR" "$NANO_DATA"
  printf '%s=================================================%s\n' "$C_CYAN" "$C_RESET"
}

do_edit_info_menu() {
  require_root
  detect_system
  [ -x "${NANO_DIR}/nano" ] || die "尚未安装 NanoOS"
  while :; do
    load_configured_port
    cur_dom=$(grep '^NANO_DOMAIN=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    cur_idle=$(grep '^NANO_HUB_IDLE_SEC=' /etc/nano.env 2>/dev/null | head -n 1 | cut -d= -f2- | tr -d "\"'" || true)
    [ -n "$cur_idle" ] || cur_idle="$NANO_IDLE_SEC"
    printf '\n%s--- 修改面板信息 ---%s\n' "$C_BOLD" "$C_RESET" >/dev/tty
    printf '  1. 修改监听端口     (当前: %s)\n' "$NANO_PORT" >/dev/tty
    printf '  2. 重置管理员密码\n' >/dev/tty
    printf '  3. 修改绑定域名     (当前: %s)\n' "${cur_dom:-未设置}" >/dev/tty
    printf '  4. 修改闲置回落秒数 (当前: %ss)\n' "$cur_idle" >/dev/tty
    calc_mem_bounds
    printf '  5. 自定义内存上限   (当前: %s MiB · 范围 %s~%s)\n' "${MEM_CUR_MB:-${MEM_Y_DEF}(默认)}" "$MEM_X_MIN" "$MEM_MAX_MB" >/dev/tty
    printf '  0. 返回主菜单\n\n' >/dev/tty
    read_tty "请选择要修改的项 [0-5]："
    ec=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
    case "$ec" in
      1) NEW_PORT=""; do_set_port ;;
      2) do_passwd ;;
      3)
        read_tty "请输入域名（如 panel.example.com，留空清除）："
        d_in=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//;s|^https*://||;s|/.*||')
        set_env_kv "NANO_DOMAIN" "$d_in"
        ok "绑定域名已更新为: ${d_in:-未设置}"
        ;;
      4)
        read_tty "请输入 Go 引擎闲置回落秒数（30-3600）："
        s_in=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
        case "$s_in" in
          ''|*[!0-9]*) warn "请输入有效数字" ;;
          *)
            if [ "$s_in" -ge 30 ] && [ "$s_in" -le 3600 ]; then
              set_env_kv "NANO_HUB_IDLE_SEC" "$s_in"
              NANO_IDLE_SEC="$s_in"
              info "正在重启使新闲置时间生效..."
              start_service
              ok "已更新为 ${s_in}s"
            else
              warn "范围应为 30-3600 秒"
            fi
            ;;
        esac
        ;;
      5) NEW_MEM_MB=""; do_set_mem ;;
      0|'') return 0 ;;
      *) warn "无效序号: ${ec}" ;;
    esac
  done
}

do_doctor() {
  detect_system
  printf '\n%s================ 体检与一键优化 ================%s\n' "$C_CYAN" "$C_RESET"
  _cg=$(resolve_nano_cgroup_dir || true)
  if [ -n "$_cg" ] && [ -w "${_cg}/memory.reclaim" ]; then
    printf '33554432' > "${_cg}/memory.reclaim" 2>/dev/null || true
    ok "已触发 cgroup v2 memory.reclaim 回收冷页缓存 (${_cg})"
  fi
  _ms=$(read_mem_summary_str || true)
  if [ -n "$_ms" ]; then
    printf '  内存状态 : %s\n' "$_ms"
  fi
  if [ -n "$_cg" ] && [ -r "${_cg}/memory.events" ]; then
    ev_oom=$(awk '/^oom / {print $2}' "${_cg}/memory.events" 2>/dev/null || echo 0)
    ev_kill=$(awk '/^oom_kill / {print $2}' "${_cg}/memory.events" 2>/dev/null || echo 0)
    printf '  OOM 计数 : oom=%s · oom_kill=%s\n' "$ev_oom" "$ev_kill"
  fi
  if [ -d "$NANO_DIR" ]; then
    printf '  磁盘空间 : '
    df -h "$NANO_DIR" | awk 'NR==2 {print "已用 "$3" / 总计 "$2" (剩余 "$4", "$5")"}'
    ls -lh "${NANO_DIR}/nano" "${NANO_DIR}/nano-full" 2>/dev/null || true
  fi
  printf '%s=================================================%s\n' "$C_CYAN" "$C_RESET"
}

run_nos_panel() {
  require_root
  detect_system
  if [ ! -x "${NANO_DIR}/nano" ]; then
    run_interactive_menu
    return 0
  fi
  while :; do
    load_configured_port
    cur_m=$(read_installed_modules)
    run_st="${C_RED}已停止${C_RESET}"
    if http_probe "http://127.0.0.1:${NANO_PORT}/api/health" | grep -q '"ok":true'; then
      run_st="${C_GREEN}运行中${C_RESET}"
    fi
    mem_str=""
    _ms=$(read_mem_summary_str || true)
    if [ -n "$_ms" ]; then
      mem_str=" · ${_ms}"
    fi
    printf '\n%s==================================================%s\n' "$C_CYAN" "$C_RESET" >/dev/tty
    printf '%s  NanoOS 控制台%s (%s%s · %s)\n' "$C_BOLD" "$C_RESET" "$run_st" "$mem_str" "$OS_ID" >/dev/tty
    printf '%s==================================================%s\n' "$C_CYAN" "$C_RESET" >/dev/tty
    printf '  0. 检测更新    检查 GitHub 最新版本并无损升级\n' >/dev/tty
    printf '  1. 下载        进入模块下载 / 安装菜单 (0-11)\n' >/dev/tty
    printf '  2. 卸载        进入功能移除 / 面板卸载菜单\n' >/dev/tty
    printf '  3. 基础信息    查看 IP、域名、端口、密码与模块\n' >/dev/tty
    printf '  4. 修改信息    端口、密码、域名、闲置与内存上限\n' >/dev/tty
    printf '  5. 启动/重启   拉起或重启 NanoOS 面板服务\n' >/dev/tty
    printf '  6. 停止面板    停止服务释放内存\n' >/dev/tty
    printf '  7. 运行日志    查看最近 40 行运行日志\n' >/dev/tty
    printf '  8. 体检优化    一键回收冷页缓存并检查 OOM/磁盘\n\n' >/dev/tty
    printf '  提示: 可直接输入 0-8、指令（如 %supdate%s / %smem 128%s / %s/help%s），回车退出\n\n' "$C_CYAN" "$C_RESET" "$C_CYAN" "$C_RESET" "$C_CYAN" "$C_RESET" >/dev/tty
    read_tty "请输入序号或指令："
    c=$(printf '%s' "$REPLY" | tr -d '\r' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//')
    case "$c" in
      0) do_update ;;
      1)
        IN_NOS_MENU=1
        if run_interactive_menu; then
          case "$ACTION" in
            install)   do_install ;;
            remove)    do_remove_modules ;;
            uninstall) do_uninstall; exit 0 ;;
          esac
        fi
        IN_NOS_MENU=0
        ACTION=""
        ;;
      2)
        if show_delete_menu; then
          case "$ACTION" in
            remove)    do_remove_modules ;;
            uninstall) do_uninstall; exit 0 ;;
          esac
          ACTION=""
        fi
        ;;
      3) do_basic_info ;;
      4) do_edit_info_menu ;;
      5) do_restart ;;
      6) do_stop ;;
      7) do_log ;;
      8) do_doctor ;;
      /help|help|h|'?') usage ;;
      q|Q|quit|exit|'') exit 0 ;;
      *)
        _cl=$(printf '%s' "$c" | sed 's/^nos[[:space:]][[:space:]]*//; s|^/||')
        _cn=$(printf '%s' "$_cl" | awk '{print $1}')
        _ca=$(printf '%s' "$_cl" | awk '{$1=""; sub(/^[[:space:]]+/, ""); print}')
        case "$_cn" in
          update|upgrade) ( do_update ) || true ;;
          up|start)       ( do_up ) || true ;;
          stop|down)      ( do_stop ) || true ;;
          restart)        ( do_restart ) || true ;;
          info|status)    ( do_basic_info ) || true ;;
          doctor|opt)     ( do_doctor ) || true ;;
          log|logs)       ( do_log ) || true ;;
          passwd|password) ( do_passwd ) || true ;;
          port)           ( NEW_PORT="$_ca"; do_set_port ) || true ;;
          mem|memory|limit) ( NEW_MEM_MB="$_ca"; do_set_mem ) || true ;;
          menu|mod)
            IN_NOS_MENU=1
            if run_interactive_menu; then
              case "$ACTION" in
                install)   do_install ;;
                remove)    do_remove_modules ;;
                uninstall) do_uninstall; exit 0 ;;
              esac
            fi
            IN_NOS_MENU=0
            ACTION=""
            ;;
          uninstall)      do_uninstall; exit 0 ;;
          help|h|'?')     usage ;;
          nos)            ;;
          *) warn "无效输入: ${c}（请输入 0-8、指令如 update / mem 128，或输入 /help）" ;;
        esac
        ;;
    esac
  done
}

# ---- Entrypoint dispatch ----
PROG_NAME=$(basename "$0" 2>/dev/null || echo "install.sh")

case "$ACTION" in
  status)    do_basic_info; exit 0 ;;
  uninstall) do_uninstall; exit 0 ;;
  remove)    do_remove_modules; exit 0 ;;
  up)        do_up; exit 0 ;;
  stop)      do_stop; exit 0 ;;
  restart)   do_restart; exit 0 ;;
  doctor)    do_doctor; exit 0 ;;
  log)       do_log; exit 0 ;;
  set_port)  do_set_port; exit 0 ;;
  set_mem)   do_set_mem; exit 0 ;;
  passwd)    do_passwd; exit 0 ;;
  update)    do_update; exit 0 ;;
esac

if [ -z "$ACTION" ]; then
  if [ "$PROG_NAME" = "nos" ] && [ "$FORCE_MENU" -eq 0 ] && [ "$AUTO_YES" -eq 0 ] && has_tty; then
    run_nos_panel
    exit 0
  elif [ "$FORCE_MENU" -eq 1 ] || { [ "$AUTO_YES" -eq 0 ] && [ "$NO_START" -eq 0 ] && has_tty; }; then
    require_root
    detect_system
    run_interactive_menu
  else
    ACTION="install"
  fi
fi

case "$ACTION" in
  install)   do_install ;;
  remove)    do_remove_modules ;;
  uninstall) do_uninstall ;;
  status)    do_status ;;
esac
