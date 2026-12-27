#!/bin/sh
# NanoOS Android (Termux / ADB Shell) One-Line Installer & `nos` Control Console
# Works WITHOUT root on any Android phone, tablet, or TV box (arm64 / armv7 / amd64).
#
# One-Line Install in Termux:
#   curl -fsSL https://raw.githubusercontent.com/bi-box/nano-os/main/deploy/install-android.sh | sh
#
# Control Commands after install:
#   nos                  # interactive menu
#   nos up | stop | restart | open | info | port 8745 | passwd | log | update | uninstall

set -eu

NANO_REPO="${NANO_REPO:-bi-box/nano-os}"
NANO_VERSION="${NANO_VERSION:-latest}"
NANO_MIRROR="${NANO_MIRROR:-}"
NANO_DIR="${NANO_DIR:-$HOME/nano}"
NANO_DATA="${NANO_DATA:-}"
NANO_PORT="${NANO_PORT:-8745}"
NANO_LISTEN="${NANO_LISTEN:-}"
NANO_PASSWORD="${NANO_PASSWORD:-}"
FROM_TAR="${NANO_FROM_TAR:-}"
FROM_DIR="${NANO_FROM_DIR:-}"
ACTION=""
ARG1=""
AUTO_YES=0
NO_START=0
PURGE=0

if [ -t 1 ]; then
  C_RESET=$(printf '\033[0m')
  C_GREEN=$(printf '\033[32m')
  C_YELLOW=$(printf '\033[33m')
  C_RED=$(printf '\033[31m')
  C_CYAN=$(printf '\033[36m')
else
  C_RESET="" C_GREEN="" C_YELLOW="" C_RED="" C_CYAN=""
fi

info() { printf '%s[nano]%s %s\n' "$C_CYAN" "$C_RESET" "$*"; }
ok()   { printf '%s[ ok ]%s %s\n' "$C_GREEN" "$C_RESET" "$*"; }
warn() { printf '%s[warn]%s %s\n' "$C_YELLOW" "$C_RESET" "$*" >&2; }
die()  { printf '%s[err ]%s %s\n' "$C_RED" "$C_RESET" "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
NanoOS Android (Termux) 一键安装与快捷控制台（无需 Root）

装完后的快捷指令（随时在 Termux 输入 nos）:
  nos                 打开交互式控制菜单
  nos up / start      后台启动面板并显示本机与局域网访问地址
  nos stop            停止面板进程
  nos restart         重启面板
  nos open            在手机浏览器中打开面板
  nos info / status   查看状态、版本、访问地址与管理员密码
  nos port [端口]     修改监听端口并重启（默认 8745）
  nos passwd [密码]   重置管理员密码并重启
  nos log             查看最近 40 行运行日志
  nos update          检测 GitHub 最新版本并无损升级
  nos uninstall       卸载面板（加 --purge 一并删除数据）

安装选项:
  -y, --yes               非交互安装
  -p, --port <端口>       监听端口（默认 8745）
      --listen <地址>     完整监听地址（如 :8745）
      --dir <目录>        安装目录（默认 $HOME/nano）
      --data <目录>       数据目录（默认 <dir>/data）
      --password <密码>   预设管理员密码（首次安装留空自动随机生成）
      --version <版本>    指定版本标签（默认 latest）
      --mirror <前缀>     国内加速镜像前缀（如 https://gh-proxy.com/）
      --from-tar <路径>   从本地 nano-android-*.tar.gz 离线安装
      --from-dir <目录>   从本地目录离线安装
      --no-start          只安装不立即启动
      --purge             卸载时一并清除数据
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    install|up|start|stop|down|restart|open|info|status|log|logs|update|upgrade|uninstall)
      ACTION="$1"; shift ;;
    port|passwd|password)
      ACTION="$1"; shift
      if [ $# -gt 0 ] && [ "${1#-}" = "$1" ]; then ARG1="$1"; shift; fi ;;
    -y|--yes) AUTO_YES=1; shift ;;
    -p|--port) NANO_PORT="$2"; shift 2 ;;
    --listen) NANO_LISTEN="$2"; shift 2 ;;
    --dir) NANO_DIR="$2"; shift 2 ;;
    --data) NANO_DATA="$2"; shift 2 ;;
    --password) NANO_PASSWORD="$2"; shift 2 ;;
    --version) NANO_VERSION="$2"; shift 2 ;;
    --repo) NANO_REPO="$2"; shift 2 ;;
    --mirror) NANO_MIRROR="$2"; shift 2 ;;
    --from-tar) FROM_TAR="$2"; shift 2 ;;
    --from-dir) FROM_DIR="$2"; shift 2 ;;
    --no-start) NO_START=1; shift ;;
    --purge) PURGE=1; shift ;;
    -h|--help|help|/help) usage; exit 0 ;;
    *) warn "忽略未知参数: $1"; shift ;;
  esac
done

ENV_FILE="$NANO_DIR/nano.env"
BIN_PATH="$NANO_DIR/nano"
PID_FILE="$NANO_DIR/nano.pid"

load_env() {
  if [ -f "$ENV_FILE" ]; then
    # shellcheck disable=SC1090
    . "$ENV_FILE"
  fi
  NANO_LISTEN="${NANO_LISTEN:-:${NANO_PORT:-8745}}"
  NANO_DATA="${NANO_DATA_DIR:-${NANO_DATA:-$NANO_DIR/data}}"
}

save_env() {
  mkdir -p "$NANO_DIR"
  umask 077
  cat >"$ENV_FILE" <<EOF
NANO_ANDROID=1
NANO_LISTEN='$NANO_LISTEN'
NANO_DATA_DIR='$NANO_DATA'
NANO_ADMIN_PASSWORD='$NANO_ADMIN_PASSWORD'
NANO_REPO='$NANO_REPO'
NANO_MIRROR='$NANO_MIRROR'
NANO_VERSION='$NANO_VERSION'
EOF
  chmod 600 "$ENV_FILE" 2>/dev/null || true
}

listen_port() {
  p="${1##*:}"
  case "$p" in
    ''|*[!0-9]*) echo "8745" ;;
    *) echo "$p" ;;
  esac
}

detect_arch() {
  u="$(uname -m 2>/dev/null || echo aarch64)"
  case "$u" in
    aarch64|arm64) echo "arm64" ;;
    armv7*|armv8l|armhf|arm) echo "arm" ;;
    x86_64|amd64) echo "amd64" ;;
    *) die "暂不支持的安卓 CPU 架构: $u" ;;
  esac
}

gen_password() {
  if command -v tr >/dev/null 2>&1 && [ -r /dev/urandom ]; then
    pw="$(tr -dc 'A-Za-z0-9' </dev/urandom 2>/dev/null | head -c 16 || true)"
    if [ "${#pw}" -ge 12 ]; then
      echo "$pw"
      return
    fi
  fi
  echo "Nano$(date +%s)$$"
}

mirror_url() {
  if [ -n "$NANO_MIRROR" ]; then
    printf '%s/%s\n' "${NANO_MIRROR%/}" "$1"
  else
    printf '%s\n' "$1"
  fi
}

http_get() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO- "$1"
  else
    die "缺少 curl 或 wget（在 Termux 请先运行: pkg install curl）"
  fi
}

http_download() {
  if command -v curl >/dev/null 2>&1; then
    curl -fSL -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    die "缺少 curl 或 wget（在 Termux 请先运行: pkg install curl）"
  fi
}

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    echo ""
  fi
}

latest_tag() {
  api="https://api.github.com/repos/$NANO_REPO/releases/latest"
  tag="$(http_get "$api" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
  [ -n "$tag" ] || die "无法获取 $NANO_REPO 最新版本号"
  echo "$tag"
}

get_lan_ip() {
  if command -v ip >/dev/null 2>&1; then
    ip -4 addr show 2>/dev/null | awk '/inet / && $2 !~ /^127\./ {sub(/\/.*/, "", $2); print $2; exit}'
  elif command -v ifconfig >/dev/null 2>&1; then
    ifconfig 2>/dev/null | awk '/inet / && $2 !~ /^127\./ {gsub(/^addr:/, "", $2); print $2; exit}'
  fi
}

is_running() {
  if [ -f "$PID_FILE" ]; then
    pid="$(cat "$PID_FILE" 2>/dev/null || true)"
    if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
      return 0
    fi
  fi
  return 1
}

stop_nano() {
  if [ -f "$PID_FILE" ]; then
    pid="$(cat "$PID_FILE" 2>/dev/null || true)"
    if [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null; then
      kill "$pid" 2>/dev/null || true
      i=0
      while [ "$i" -lt 10 ] && kill -0 "$pid" 2>/dev/null; do
        sleep 1
        i=$((i + 1))
      done
      kill -9 "$pid" 2>/dev/null || true
      ok "已停止 NanoOS (PID=$pid)"
    fi
    rm -f "$PID_FILE"
  fi
  if command -v termux-wake-unlock >/dev/null 2>&1; then
    termux-wake-unlock 2>/dev/null || true
  fi
}

start_nano() {
  [ -x "$BIN_PATH" ] || die "未找到 $BIN_PATH，请先安装"
  load_env
  port="$(listen_port "$NANO_LISTEN")"
  if is_running; then
    ok "NanoOS 已在运行 (PID=$(cat "$PID_FILE")) -> http://127.0.0.1:$port"
    return
  fi
  mkdir -p "$NANO_DATA"
  log_file="$NANO_DATA/nano.log"
  if [ -f "$log_file" ] && [ "$(wc -c <"$log_file" 2>/dev/null || echo 0)" -gt 2097152 ]; then
    mv -f "$log_file" "$log_file.old" 2>/dev/null || true
  fi
  if command -v termux-wake-lock >/dev/null 2>&1; then
    termux-wake-lock 2>/dev/null || true
  fi

  NANO_ANDROID=1 \
  NANO_LISTEN="$NANO_LISTEN" \
  NANO_DATA_DIR="$NANO_DATA" \
  NANO_ADMIN_PASSWORD="${NANO_ADMIN_PASSWORD:-}" \
  nohup "$BIN_PATH" serve --addr "$NANO_LISTEN" --data "$NANO_DATA" --mode full >>"$log_file" 2>&1 </dev/null &
  pid=$!
  echo "$pid" >"$PID_FILE"

  healthy=0
  i=0
  while [ "$i" -lt 20 ]; do
    sleep 1
    if command -v curl >/dev/null 2>&1 && curl -fsS "http://127.0.0.1:$port/api/health" >/dev/null 2>&1; then
      healthy=1
      break
    fi
    if ! kill -0 "$pid" 2>/dev/null; then
      break
    fi
    i=$((i + 1))
  done

  if [ "$healthy" -eq 1 ]; then
    ok "NanoOS 已启动 (PID=$pid)"
    printf '  本机地址 : http://127.0.0.1:%s\n' "$port"
    lan="$(get_lan_ip || true)"
    if [ -n "$lan" ]; then
      printf '  局域网   : http://%s:%s\n' "$lan" "$port"
    fi
    if [ -n "${NANO_ADMIN_PASSWORD:-}" ]; then
      printf '  管理密码 : %s\n' "$NANO_ADMIN_PASSWORD"
    fi
  else
    warn "启动健康检查未就绪，最近日志："
    tail -n 15 "$log_file" 2>/dev/null || true
  fi
}

install_nos_link() {
  src_script="$1"
  dst_script="$NANO_DIR/nos.sh"
  if [ -n "$src_script" ] && [ -f "$src_script" ]; then
    if [ "$src_script" != "$dst_script" ]; then
      cp -f "$src_script" "$dst_script"
    fi
    chmod 755 "$dst_script"
  fi
  if [ -n "${PREFIX:-}" ] && [ -d "$PREFIX/bin" ]; then
    ln -sf "$dst_script" "$PREFIX/bin/nos"
    ok "快捷命令已安装: nos ($PREFIX/bin/nos)"
  elif [ -w "/usr/local/bin" ]; then
    ln -sf "$dst_script" "/usr/local/bin/nos"
    ok "快捷命令已安装: nos (/usr/local/bin/nos)"
  else
    mkdir -p "$HOME/.local/bin"
    ln -sf "$dst_script" "$HOME/.local/bin/nos"
    ok "快捷命令已安装: $HOME/.local/bin/nos"
  fi

  # Optional Termux:Boot autostart script
  if [ -n "${TERMUX_VERSION:-}" ] || [ -d "/data/data/com.termux/files/usr" ]; then
    mkdir -p "$HOME/.termux/boot"
    cat >"$HOME/.termux/boot/nano-os.sh" <<EOF
#!/data/data/com.termux/files/usr/bin/sh
termux-wake-lock 2>/dev/null || true
exec "$dst_script" up
EOF
    chmod 755 "$HOME/.termux/boot/nano-os.sh"
    info "已写入 Termux:Boot 开机自启脚本 (~/.termux/boot/nano-os.sh)"
  fi
}

install_binary() {
  stage="$NANO_DIR/.stage"
  rm -rf "$stage"
  mkdir -p "$stage"
  trap 'rm -rf "$stage"' EXIT

  src_bin=""
  src_script=""
  if [ -n "$FROM_DIR" ]; then
    [ -f "$FROM_DIR/nano" ] || die "目录 $FROM_DIR 缺少 nano 二进制"
    src_bin="$FROM_DIR/nano"
    [ -f "$FROM_DIR/install-android.sh" ] && src_script="$FROM_DIR/install-android.sh"
    info "从本地目录离线安装: $FROM_DIR"
  else
    tar_path="$FROM_TAR"
    if [ -z "$tar_path" ]; then
      arch="$(detect_arch)"
      if [ "$NANO_VERSION" = "latest" ] || [ -z "$NANO_VERSION" ]; then
        info "正在查询 $NANO_REPO 最新版本..."
        NANO_VERSION="$(latest_tag)"
      fi
      if [ "$arch" = "amd64" ]; then
        pkg_name="nano-linux-amd64.tar.gz"
      else
        pkg_name="nano-android-$arch.tar.gz"
      fi
      base="https://github.com/$NANO_REPO/releases/download/$NANO_VERSION"
      dl_url="$(mirror_url "$base/$pkg_name")"
      sum_url="$(mirror_url "$base/SHA256SUMS")"
      tar_path="$stage/$pkg_name"
      info "下载 $NANO_VERSION ($pkg_name)..."
      http_download "$dl_url" "$tar_path"
      if http_download "$sum_url" "$stage/SHA256SUMS" 2>/dev/null; then
        want="$(awk -v f="$pkg_name" '$2==f || $2=="*"f {print $1; exit}' "$stage/SHA256SUMS")"
        got="$(sha256_file "$tar_path")"
        if [ -n "$want" ] && [ -n "$got" ] && [ "$want" != "$got" ]; then
          die "SHA-256 校验失败: want=$want got=$got"
        fi
        [ -n "$want" ] && ok "SHA-256 校验通过: $(printf '%.16s' "$got")..."
      fi
    fi
    tar -xzf "$tar_path" -C "$stage"
    if [ -f "$stage/nano-full" ]; then
      src_bin="$stage/nano-full"
    elif [ -f "$stage/nano" ]; then
      src_bin="$stage/nano"
    else
      die "压缩包中未找到 nano 可执行文件"
    fi
    [ -f "$stage/install-android.sh" ] && src_script="$stage/install-android.sh"
  fi

  stop_nano
  cp -f "$src_bin" "$BIN_PATH"
  chmod 755 "$BIN_PATH"
  if [ -z "$src_script" ] && [ -f "$0" ]; then
    src_script="$0"
  fi
  install_nos_link "$src_script"
  rm -rf "$stage"
  trap - EXIT
}

show_info() {
  load_env
  port="$(listen_port "$NANO_LISTEN")"
  ver="$("$BIN_PATH" version 2>/dev/null || echo '未安装')"
  if is_running; then
    st="运行中 (PID=$(cat "$PID_FILE"))"
  else
    st="已停止"
  fi
  printf '\n================ NanoOS (Android) ================\n'
  printf '  状态     : %s\n' "$st"
  printf '  版本     : %s\n' "$ver"
  printf '  安装目录 : %s\n' "$NANO_DIR"
  printf '  数据目录 : %s\n' "$NANO_DATA"
  printf '  本机地址 : http://127.0.0.1:%s\n' "$port"
  lan="$(get_lan_ip || true)"
  [ -n "$lan" ] && printf '  局域网   : http://%s:%s\n' "$lan" "$port"
  [ -n "${NANO_ADMIN_PASSWORD:-}" ] && printf '  管理密码 : %s\n' "$NANO_ADMIN_PASSWORD"
  printf '==================================================\n'
}

do_install() {
  mkdir -p "$NANO_DIR"
  load_env
  if [ -n "$NANO_PASSWORD" ]; then
    NANO_ADMIN_PASSWORD="$NANO_PASSWORD"
  elif [ -z "${NANO_ADMIN_PASSWORD:-}" ]; then
    NANO_ADMIN_PASSWORD="$(gen_password)"
  fi
  if [ -n "$NANO_LISTEN" ]; then
    :
  else
    NANO_LISTEN=":$NANO_PORT"
  fi
  install_binary
  save_env
  if [ "$NO_START" -eq 0 ]; then
    start_nano
  else
    ok "安装完成（--no-start 已跳过启动，随时输入 nos up 启动）"
  fi
  info "随时输入 nos 打开快捷控制台。"
}

do_update() {
  load_env
  cur="$("$BIN_PATH" version 2>/dev/null | sed -n 's/.* \([0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*\).*/v\1/p' | head -n 1)"
  NANO_VERSION="$(latest_tag)"
  info "当前版本: ${cur:-未知} | 最新版本: $NANO_VERSION"
  if [ -n "$cur" ] && [ "$cur" = "$NANO_VERSION" ] && [ -z "$FROM_TAR" ] && [ -z "$FROM_DIR" ]; then
    ok "已是最新版本"
    return
  fi
  install_binary
  save_env
  start_nano
  ok "已无损升级至 $NANO_VERSION"
}

do_uninstall() {
  stop_nano
  [ -n "${PREFIX:-}" ] && rm -f "$PREFIX/bin/nos" 2>/dev/null || true
  rm -f "$HOME/.local/bin/nos" "$HOME/.termux/boot/nano-os.sh" 2>/dev/null || true
  if [ "$PURGE" -eq 1 ]; then
    rm -rf "$NANO_DIR"
    ok "已彻底卸载 NanoOS 并清除全部数据 ($NANO_DIR)"
  else
    rm -f "$BIN_PATH" "$NANO_DIR/nos.sh" "$PID_FILE"
    ok "已卸载 NanoOS 程序，数据保留在 $NANO_DIR/data（彻底清除请加 --purge）"
  fi
}

show_menu() {
  while true; do
    show_info
    printf '  1. 启动面板 (up)        6. 修改端口 (port)\n'
    printf '  2. 停止面板 (stop)      7. 重置密码 (passwd)\n'
    printf '  3. 重启面板 (restart)   8. 查看日志 (log)\n'
    printf '  4. 浏览器打开 (open)    9. 检测更新 (update)\n'
    printf '  5. 刷新状态 (info)     10. 卸载面板 (uninstall)\n'
    printf '  0. 退出\n\n'
    printf '请输入序号: '
    read -r c || return
    case "$c" in
      1) start_nano ;;
      2) stop_nano ;;
      3) stop_nano; start_nano ;;
      4)
        load_env
        port="$(listen_port "$NANO_LISTEN")"
        if command -v termux-open-url >/dev/null 2>&1; then
          termux-open-url "http://127.0.0.1:$port"
        else
          info "请在浏览器打开: http://127.0.0.1:$port"
        fi ;;
      5) ;;
      6)
        printf '请输入新端口 (1024-65535): '
        read -r np || continue
        case "$np" in
          ''|*[!0-9]*) warn "无效端口" ;;
          *) load_env; NANO_LISTEN=":$np"; save_env; stop_nano; start_nano ;;
        esac ;;
      7)
        printf '请输入新密码（留空随机生成）: '
        read -r npw || continue
        [ -z "$npw" ] && npw="$(gen_password)"
        load_env; NANO_ADMIN_PASSWORD="$npw"; save_env
        ok "新密码已设置: $npw"
        stop_nano; start_nano ;;
      8)
        load_env
        tail -n 40 "$NANO_DATA/nano.log" 2>/dev/null || info "暂无日志" ;;
      9) do_update ;;
      10)
        printf '确认卸载？输入 y 仅删程序，输入 purge 彻底清除数据: '
        read -r ans || continue
        if [ "$ans" = "purge" ]; then PURGE=1; do_uninstall; return; fi
        if [ "$ans" = "y" ] || [ "$ans" = "Y" ]; then do_uninstall; return; fi ;;
      0) return ;;
      *) warn "无效选项" ;;
    esac
  done
}

if [ -z "$ACTION" ]; then
  if [ -x "$BIN_PATH" ] && [ -z "$FROM_TAR" ] && [ -z "$FROM_DIR" ] && [ "$AUTO_YES" -eq 0 ]; then
    show_menu
  else
    do_install
  fi
  exit 0
fi

case "$ACTION" in
  install) do_install ;;
  up|start) start_nano ;;
  stop|down) stop_nano ;;
  restart) stop_nano; start_nano ;;
  open)
    load_env
    port="$(listen_port "$NANO_LISTEN")"
    if command -v termux-open-url >/dev/null 2>&1; then
      termux-open-url "http://127.0.0.1:$port"
    else
      info "请在手机浏览器打开: http://127.0.0.1:$port"
    fi ;;
  info|status) show_info ;;
  port)
    [ -n "$ARG1" ] || die "请指定端口号，例如: nos port 8745"
    load_env; NANO_LISTEN=":$ARG1"; save_env; stop_nano; start_nano ;;
  passwd|password)
    npw="${ARG1:-$(gen_password)}"
    load_env; NANO_ADMIN_PASSWORD="$npw"; save_env
    ok "管理员密码已重置为: $npw"
    stop_nano; start_nano ;;
  log|logs)
    load_env; tail -n 40 "$NANO_DATA/nano.log" 2>/dev/null || info "暂无日志" ;;
  update|upgrade) do_update ;;
  uninstall) do_uninstall ;;
  *) die "未知指令: $ACTION" ;;
esac
