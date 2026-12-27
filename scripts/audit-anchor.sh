#!/usr/bin/env bash
# 审计链外部锚点脚本（A-05，0.15.89）：把链头（seq、digest、行口径）同步写到
# 备份目录之外的第二介质 + 落库到 audit_anchors。
#
#   ./scripts/audit-anchor.sh              # 手动跑一次
#   crontab: 0 * * * * /path/to/reArtex/scripts/audit-anchor.sh >> /var/log/artex-anchor.log 2>&1
#   （每小时一次；systemd timer 等价）
#
# 为什么要有第二介质：锚点落在同一个数据库里（audit_anchors 表）只能防「改行/
# 重写」，防不住「连同锚点表一起重写」。只有落在 DB 写权限够不到的地方（另一块
# 盘、对象存储），「持 DB 写权限者单方面重算/截断整条链」才会与外部介质对不上
# 而现形——平台侧 GET /api/audit/anchor 与本文件可交叉核对。
#
# 纪律：
#   - 只追加不覆盖：每次锚定追加一行（audit_anchors 与锚点文件都是 append-only）；
#   - 失败不静默：链头读不出来（库不可达/表缺失）必须报非零退出，cron 才会留痕；
#   - 空链锚定无意义：链为空时跳过并明确说明（首条事件出现后再开始锚定）。

set -euo pipefail
cd "$(dirname "$0")/.."

PG_USER="${PG_USER:-artex}"
PG_DB="${PG_DB:-artex}"
# 锚点目录必须指向备份目录之外的第二介质（另一块盘/对象存储挂载点）。
# 空值 = 拒绝运行：把外部锚点写进默认备份目录等于没做外部锚定。
ANCHOR_DIR="${ANCHOR_DIR:-}"

if [ -z "$ANCHOR_DIR" ]; then
  echo "❌ 未设置 ANCHOR_DIR（第二介质挂载点，必须在备份目录之外）——拒绝运行" >&2
  exit 2
fi
mkdir -p "$ANCHOR_DIR"

ERR_FILE=$(mktemp)
trap 'rm -f "$ERR_FILE"' EXIT

# PG 实例身份探测（对照 backup.sh:32-91 / restore.sh:35-52）：
# 绝不默认写死 artex-pg（实测存在游离的同名 postgres 容器，会把锚点写到错误实例）。
# 权威来源 = 当前 compose 项目的 postgres 服务；显式 ARTEX_PG_CONTAINER（或兼容的
# PG_CONTAINER）也必须校验为同一 compose 项目的 postgres 容器且含目标库，
# 任何一项无法确认即 fail-closed 拒绝锚定。
container_has_db() {
  local listing line db
  listing="$(docker exec "$1" psql -U "$PG_USER" -lqt 2>/dev/null || true)"
  [ -n "$listing" ] || return 1
  while IFS= read -r line; do
    db="${line%%|*}"
    db="${db// /}"
    [ "$db" = "$PG_DB" ] && return 0
  done <<< "$listing"
  return 1
}

resolve_pg_container() {
  local compose_id proj service name explicit_name explicit_id explicit_proj explicit_service
  local in_project=0 cid

  # ① 当前 compose 项目的 postgres 服务（权威）
  compose_id="$(docker compose ps -q postgres 2>/dev/null || true)"
  compose_id="${compose_id%%$'\n'*}"
  if [ -z "$compose_id" ]; then
    echo "❌ 无法从当前 compose 项目解析 postgres 服务容器——拒绝锚定（不回落 artex-pg）" >&2
    return 1
  fi
  proj="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$compose_id" 2>/dev/null || true)"
  service="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.service"}}' "$compose_id" 2>/dev/null || true)"
  if [ -z "$proj" ] || [ "$service" != "postgres" ]; then
    echo "❌ compose postgres 容器缺少项目/服务标签（project=$proj service=$service）——拒绝锚定" >&2
    return 1
  fi

  # ② 显式指定：只允许同一 compose 项目的 postgres 容器（逐行比对，避免 pipefail + grep -q 早退误判）
  explicit_name="${ARTEX_PG_CONTAINER:-${PG_CONTAINER:-}}"
  if [ -n "$explicit_name" ]; then
    explicit_id="$(docker inspect -f '{{.Id}}' "$explicit_name" 2>/dev/null || true)"
    explicit_proj="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$explicit_name" 2>/dev/null || true)"
    explicit_service="$(docker inspect -f '{{index .Config.Labels "com.docker.compose.service"}}' "$explicit_name" 2>/dev/null || true)"
    if [ -z "$explicit_id" ] || [ "$explicit_proj" != "$proj" ] || [ "$explicit_service" != "postgres" ]; then
      echo "❌ 显式容器 $explicit_name 不属于当前 compose 项目 $proj 的 postgres 服务——拒绝锚定" >&2
      return 1
    fi
    while IFS= read -r cid; do
      if [ "$cid" = "$explicit_id" ]; then
        in_project=1
        break
      fi
    done <<< "$(docker compose ps -q 2>/dev/null || true)"
    if [ "$in_project" != "1" ]; then
      echo "❌ 显式容器 $explicit_name 不在当前 compose 项目 $proj 的运行列表——拒绝锚定" >&2
      return 1
    fi
    compose_id="$explicit_id"
  fi

  name="$(docker inspect -f '{{.Name}}' "$compose_id" 2>/dev/null | sed 's#^/##' || true)"
  if [ -z "$name" ]; then
    echo "❌ 无法解析目标容器名称——拒绝锚定" >&2
    return 1
  fi
  if ! container_has_db "$name"; then
    echo "❌ 容器 $name 中找不到数据库 $PG_DB——拒绝锚定" >&2
    return 1
  fi
  PG_CONTAINER="$name"
}

if ! resolve_pg_container; then
  exit 2
fi
echo "── 目标容器：$PG_CONTAINER（库 $PG_DB）"

# 区分「查询成功但链为空」（显式跳过）与「查询失败」（DB/docker 故障，必须报错非零）。
if HEAD=$(docker exec "$PG_CONTAINER" psql -U "$PG_USER" -d "$PG_DB" -tAc \
  "SELECT seq || ' ' || digest || ' ' || COALESCE(key_id,'') FROM audit_events ORDER BY seq DESC LIMIT 1" 2>"$ERR_FILE"); then
  if [ -z "$HEAD" ]; then
    echo "（审计链为空，本轮跳过锚定——$(date '+%F %T')）"
    exit 0
  fi
else
  echo "❌ 读取审计链头失败（容器 $PG_CONTAINER / 库 $PG_DB 不可达或表缺失）——拒绝静默跳过锚定：$(cat "$ERR_FILE")" >&2
  exit 1
fi

SEQ=$(printf '%s' "$HEAD" | cut -d' ' -f1)
DIGEST=$(printf '%s' "$HEAD" | cut -d' ' -f2)
KEYID=$(printf '%s' "$HEAD" | cut -d' ' -f3)

# 1) 落库：audit_anchors 追加一行（平台 GET /api/audit/anchor 据此对外回报；
#    VerifyAuditChain 逐行验链后核对最近锚点）。幂等：同 seq 已锚定则跳过。
#    COUNT(*)=0 是首次锚定的合法值，仅拒绝非数字或空串。
if ALREADY=$(docker exec "$PG_CONTAINER" psql -U "$PG_USER" -d "$PG_DB" -tAc \
  "SELECT COUNT(*) FROM audit_anchors WHERE seq = $SEQ" 2>"$ERR_FILE"); then
  ALREADY="${ALREADY//[[:space:]]/}"
  case "$ALREADY" in
    *[!0-9]*|'') echo "❌ 查询 audit_anchors 返回非法计数「$ALREADY」——拒绝继续锚定" >&2; exit 1 ;;
  esac
else
  echo "❌ 查询 audit_anchors 失败——拒绝静默假定未锚定：$(cat "$ERR_FILE")" >&2
  exit 1
fi
if [ "$ALREADY" = "0" ]; then
  docker exec "$PG_CONTAINER" psql -U "$PG_USER" -d "$PG_DB" -c \
    "INSERT INTO audit_anchors(seq, digest, key_id, note) VALUES ($SEQ, '$DIGEST', '$KEYID', 'audit-anchor.sh')" >/dev/null
  DB_ANCHORED=1
else
  DB_ANCHORED=0
fi

# 2) 第二介质：append-only 文件（seq digest key_id ISO 时间），一行一次锚定。
#    放在 DB 锚点确认成功之后追加，避免查询/写入失败时两侧分叉。
printf '%s %s %s %s\n' "$SEQ" "$DIGEST" "$KEYID" "$(date -u '+%Y-%m-%dT%H:%M:%SZ')" >> "$ANCHOR_DIR/audit-anchor.txt"

if [ "$DB_ANCHORED" = "1" ]; then
  echo "✅ 已锚定链尾 seq=$SEQ → $ANCHOR_DIR/audit-anchor.txt + audit_anchors（$(date '+%F %T')）"
else
  echo "✅ 链尾 seq=$SEQ 已在 audit_anchors，外部介质已追加记录（$(date '+%F %T')）"
fi
