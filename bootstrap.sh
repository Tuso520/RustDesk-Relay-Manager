#!/usr/bin/env bash
# =========================================================================================
# RustDesk Relay Manager — 一键部署向导（傻瓜式）
#
# 从零开始：检测环境 → 识别你现有的官方 RustDesk 服务 → 选择部署方案 → 引导配置 → 完成。
# 官方服务正在跑也能用：自动识别并安全迁移（保留 ID/Key/数据库，客户端无感，可回退）。
#
# 用法（二选一）：
#   1) 一条命令（远程机器上直接跑，无需先 clone）：
#        curl -fsSL https://raw.githubusercontent.com/Tuso520/RustDesk-Relay-Manager/main/bootstrap.sh | bash
#      或先下载再跑（推荐，可先审查内容）：
#        curl -fsSLO https://raw.githubusercontent.com/Tuso520/RustDesk-Relay-Manager/main/bootstrap.sh
#        bash bootstrap.sh
#   2) 已 clone 仓库：
#        ./bootstrap.sh
#
# 非交互模式（自动化/CI）：
#   RRM_ASSUME_YES=1 RRM_MODE=migrate|install|compose bash bootstrap.sh
#
# 文档：docs/deployment-guide.md（分步手册） · docs/deployment.md（运维参考）
# =========================================================================================
set -euo pipefail

REPO_URL="${RRM_REPO_URL:-https://github.com/Tuso520/RustDesk-Relay-Manager.git}"
RAW_BASE="${RRM_RAW_BASE:-https://raw.githubusercontent.com/Tuso520/RustDesk-Relay-Manager/main}"
INSTALL_DIR="${RRM_INSTALL_DIR:-/opt/rustdesk-relay-manager}"
ASSUME_YES="${RRM_ASSUME_YES:-0}"
MODE="${RRM_MODE:-}"

C_G='\033[1;32m'; C_Y='\033[1;33m'; C_R='\033[1;31m'; C_B='\033[1;34m'; C_0='\033[0m'
log()  { printf "${C_B}[bootstrap]${C_0} %s\n" "$*"; }
warn() { printf "${C_Y}[bootstrap]${C_0} %s\n" "$*" >&2; }
die()  { printf "${C_R}[bootstrap]${C_0} %s\n" "$*" >&2; exit 1; }
ask()  { printf "${C_B}?${C_0} %s" "$*"; }
confirm() { # confirm "question" -> 0=yes
  [ "$ASSUME_YES" = "1" ] && return 0
  local ans
  ask "$1 [Y/n] "; read -r ans
  [ -z "$ans" ] || echo "$ans" | grep -qi '^y' 
}

SUDO=""
if [ "$(id -u)" != "0" ]; then
  if command -v sudo >/dev/null 2>&1; then SUDO="sudo"; else die "请用 root 运行，或先安装 sudo"; fi
fi

# ------------------------------------------------------------------ 1. 依赖检测
log "步骤 1/6：检测运行环境"
missing=""
for c in curl git python3; do
  command -v "$c" >/dev/null 2>&1 || missing="$missing $c"
done
if ! command -v docker >/dev/null 2>&1; then
  missing="$missing docker"
fi
if [ -n "$missing" ]; then
  cat <<EOF

缺少依赖:${missing}

安装方式（Ubuntu/Debian）：
  ${SUDO} apt-get update && ${SUDO} apt-get install -y curl git python3
  # Docker（含 compose 插件）：
  curl -fsSL https://get.docker.com | ${SUDO} bash
EOF
  die "请先安装上述依赖后重新运行"
fi
$SUDO docker compose version >/dev/null 2>&1 || die "缺少 docker compose 插件（docker compose version 失败）"
log "环境就绪：docker $(docker --version | awk '{print $3}' | tr -d ,) / $(uname -m)"

# ------------------------------------------------------------------ 2. 获取仓库代码
log "步骤 2/6：获取项目代码（$INSTALL_DIR）"
if [ -d "$INSTALL_DIR/.git" ]; then
  git -C "$INSTALL_DIR" fetch --depth 1 origin main 2>/dev/null || true
  git -C "$INSTALL_DIR" reset --hard origin/main 2>/dev/null || git -C "$INSTALL_DIR" pull --ff-only || true
  log "已更新现有目录"
else
  if [ -t 0 ] && [ -z "${RRM_FROM_CURL:-}" ]; then
    : # 本地仓库模式：如果当前目录就是仓库则直接使用
  fi
  if [ -f "$(pwd)/manage.sh" ] && [ -d "$(pwd)/manager" ]; then
    INSTALL_DIR="$(pwd)"
    log "使用当前目录：$INSTALL_DIR"
  else
    $SUDO mkdir -p "$(dirname "$INSTALL_DIR")"
    [ -w "$(dirname "$INSTALL_DIR")" ] || $SUDO chown "$(id -u):$(id -g)" "$(dirname "$INSTALL_DIR")"
    git clone --depth 1 "$REPO_URL" "$INSTALL_DIR"
    log "已克隆到 $INSTALL_DIR"
  fi
fi
cd "$INSTALL_DIR"

# ------------------------------------------------------------------ 3. 识别现有官方服务
log "步骤 3/6：识别现有 RustDesk 服务"
official_container=""
if command -v docker >/dev/null 2>&1; then
  official_container="$($SUDO docker ps -a --format '{{.ID}}|{{.Names}}|{{.Image}}|{{.Command}}' 2>/dev/null \
    | awk -F'|' '$3 ~ /rustdesk\/rustdesk-server/ && $4 ~ /hbbs/ {print $2; exit}')"
fi
if [ -n "$official_container" ]; then
  log "✓ 检测到正在运行的官方 hbbs 容器：$official_container"
else
  log "未检测到官方 rustdesk-server 容器（如为裸进程部署请参考 docs/deployment-guide.md 场景 B）"
fi

# ------------------------------------------------------------------ 4. 选择部署方案
echo
echo "请选择部署方案："
if [ -n "$official_container" ]; then
  echo "  [1] 原地迁移（推荐）：官方服务正在运行 → 保留 ID/Key/数据库/端口，客户端无感，旧容器保留可回退"
fi
echo "  [2] 全新安装：本机没有在跑的 RustDesk 服务"
echo "  [3] 纯 Docker Compose（使用 GHCR 预构建镜像，无需本机构建，最快）"
echo "  [4] 退出，我先看文档（docs/deployment-guide.md）"
if [ -n "$MODE" ]; then
  choice="$MODE"
  [ "$choice" = "migrate" ] && choice=1
  [ "$choice" = "install" ] && choice=2
  [ "$choice" = "compose" ] && choice=3
  log "非交互模式，选择：$MODE"
else
  ask "方案编号 "; read -r choice
  choice="${choice:-1}"
fi

case "$choice" in
  4) log "文档：docs/deployment-guide.md · docs/deployment.md"; exit 0 ;;
esac

# ------------------------------------------------------------------ 5. 引导关键配置
log "步骤 4/6：配置"
echo
echo "中继节点清单 = 你所有地区中继服务器的地址（逗号分隔）。"
echo "  · 格式：域名或 IP，端口默认 21117 可省略，例如："
echo "      rust-sg.example.com,rust-my.example.com,rust-th.example.com"
echo "  · 此清单同时是调度白名单，之后在管理台里注册节点时请使用相同地址。"
echo "  · 只有主服务器、暂无节点？直接回车，稍后在 Web 管理台添加。"
if [ "$ASSUME_YES" = "1" ]; then
  relays="${RRM_RELAY_SERVERS:-}"
  log "非交互：RELAY_SERVERS=${relays:-<空>}"
else
  ask "节点清单 "; read -r relays
fi
if [ -n "$relays" ]; then
  export RELAY_SERVERS="$relays"
fi

# ------------------------------------------------------------------ 6. 执行
log "步骤 5/6：执行部署（这一步包含镜像构建或迁移，需要几分钟）"
case "$choice" in
  1)
    [ -n "$official_container" ] || die "迁移模式需要检测到官方容器（或改用方案 2/3）"
    log "开始原地迁移（官方容器会被停止并改名保留，密钥哈希前后校验，失败自动回滚）..."
    if [ "$ASSUME_YES" = "1" ]; then
      ./manage.sh migrate --yes
    else
      ./manage.sh migrate
    fi
    ;;
  2)
    if [ "$ASSUME_YES" = "1" ]; then
      ./manage.sh install --yes
    else
      ./manage.sh install
    fi
    ;;
  3)
    log "使用 GHCR 预构建镜像（无需本机编译）..."
    export RRM_MANAGER_IMAGE="${RRM_MANAGER_IMAGE:-ghcr.io/tuso520/rrm-manager:latest}"
    export RRM_HBBS_IMAGE="${RRM_HBBS_IMAGE:-ghcr.io/tuso520/rrm-hbbs:latest-1.1.16}"
    if [ -z "${RRM_HOOK_TOKEN:-}" ]; then
      export RRM_HOOK_TOKEN="$(python3 -c 'import secrets; print(secrets.token_hex(32))')"
      log "已生成 RRM_HOOK_TOKEN"
    fi
    if [ -z "${RELAY_SERVERS:-}" ]; then
      die "方案 3 需要 .env 配置（RELAY_SERVERS / RRM_HOOK_TOKEN）。请先在安装目录创建 .env 后重试，或改用方案 2（./manage.sh install 会自动生成）"
    fi
    $SUDO docker compose -f deploy/docker-compose.quick.yml --env-file <(env) -p rrm pull 2>/dev/null || true
    if [ ! -f config/config.yaml ]; then
      $SUDO mkdir -p config data/manager data/hbbs
      $SUDO cp config/config.example.yaml config/config.yaml
    fi
    $SUDO docker compose -f deploy/docker-compose.quick.yml -p rrm up -d
    log "等待服务就绪..."
    for i in $(seq 1 30); do
      curl -fsS --max-time 2 http://127.0.0.1:18080/readyz >/dev/null 2>&1 && break
      sleep 1
    done
    ;;
  *) die "无效选择：$choice" ;;
esac

log "步骤 6/6：验证"
if curl -fsS --max-time 3 http://127.0.0.1:18080/readyz >/dev/null 2>&1; then
  log "✓ manager 已就绪 (http://127.0.0.1:18080)"
else
  warn "manager 尚未就绪，请查看：./manage.sh logs manager"
fi
if timeout 3 bash -c 'exec 3<>/dev/tcp/127.0.0.1/21116' 2>/dev/null; then
  log "✓ hbbs 已监听 :21116"
else
  warn "hbbs :21116 未就绪，请查看：./manage.sh logs hbbs"
fi

# ------------------------------------------------------------------ 完成指引
cat <<'EOF'

════════════════════════════════════════════════════════════════════
 部署完成，接下来 3 步：

 1) 记录管理员密码（首次启动生成，只显示一次）：
      grep -r "管理员密码" /opt/rustdesk-relay-manager/data/manager/*.log 2>/dev/null \
        || docker logs rrm-manager 2>&1 | grep "管理员密码"

 2) 打开 Web 管理台（SSH 隧道，勿公网暴露 18080）：
      ssh -L 18080:127.0.0.1:18080 user@<本机>
      浏览器打开 http://127.0.0.1:18080

 3) 完成组网与验证（节点注册 / 区域矩阵 / GeoIP / 验证清单）：
      https://github.com/Tuso520/RustDesk-Relay-Manager/blob/main/docs/deployment-guide.md

 常用命令（在安装目录执行）：
      ./manage.sh status | logs | backup | upgrade | rollback
════════════════════════════════════════════════════════════════════
EOF
