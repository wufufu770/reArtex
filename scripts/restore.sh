#!/usr/bin/env bash
# 恢复脚本（M-02，0.15.245）：scripts/backup.sh 三步备份的逆操作。
#
#   ./scripts/restore.sh <备份目录>
#
# 与 backup.sh 对称的四步：
#   [1/4] 预检：备份三件齐不齐（db.sql.gz 必须；data.tar.gz / audit-head.txt
#         缺失要显式确认——校验没做成不算恢复成功）；
#   [2/4] 审计链头预读：备份时刻的链尾 seq+digest 先取出来（这一步**只读备份**，
#         放在一切破坏性动作之前；audit-head.txt 由 backup.sh 直接从 db.sql.gz
#         的 COPY public.audit_events 数据块解析，与 dump 快照同源）；
#   [3/4] 整库替换：DROP/CREATE 目标库 + 导入 db.sql.gz + 解包工作目录
#         （破坏性动作，必须显式确认——交互输入库名，或非交互走 RESTORE_CONFIRM）；
#   [4/4] 审计链头核对：恢复后库内链尾必须与备份的 audit-head.txt **逐字一致**
#         ——链头取自 dump 内容本身，恢复出来却对不上 = 数据没还原全或备份被
#         篡改，告警停下，不进入冒烟。注意这只是「跨介质文本核对」（免密钥）；
#         逐行 HMAC 验链要密钥（主密钥派生，DeriveAuditKey），恢复起服务后走
#         GET /api/audit/chain。
#
# 连接方式与 backup.sh 同构：PG 实例身份取备份 manifest.txt 的 pg_container
#（或显式 PG_CONTAINER），容器必须运行中，绝不静默回落本机 psql（防 DROP 错库）；
# 仅显式 PG_CONTAINER="" 时走本机 psql（标准 PGHOST/PGPORT/PGUSER/PGPASSWORD，
# 裸机部署/演练用）。
#
# 冒烟：SMOKE_BINARY=<二进制> 时恢复完自动跑 scripts/e2e_smoke.sh；没给则打印
# 要跑的命令让操作者自己执行——恢复验证不能静默跳过。
#
# 演练：把本脚本对一份真实备份（或按 backup.sh 格式构造的样本）跑到完成的
# 全过程记进 docs/OPS-RUNBOOK.md「演练记录」。每月一次，恢复过才算备份过。

set -euo pipefail
cd "$(dirname "$0")/.."

BACKUP_DIR="${1:?用法: restore.sh <备份目录>}"
[ -d "$BACKUP_DIR" ] || { echo "✗ 备份目录不存在：$BACKUP_DIR"; exit 2; }

# STEP3-3 D-P1-2：PG_CONTAINER 权威来源 = 备份集 manifest.txt 的 pg_container
#（backup.sh 动态探测本仓 compose 容器，任意项目名都成立），其次显式环境变量；
# **绝不再默认 artex-pg + 静默回落本机 psql**——compose 项目名非 artex 时会
# DROP 宿主机同名库。显式 `PG_CONTAINER=""` 才是强制本机 psql（裸机/演练）。
DB_GZ="$BACKUP_DIR/db.sql.gz"
DATA_TGZ="$BACKUP_DIR/data.tar.gz"
HEAD_TXT="$BACKUP_DIR/audit-head.txt"
MANIFEST_TXT="$BACKUP_DIR/manifest.txt"
manifest_value() { [ -f "$MANIFEST_TXT" ] && sed -n "s/^$1: //p" "$MANIFEST_TXT" | head -n1 || true; }

if [ "${PG_CONTAINER+x}" = "x" ]; then
  : # 显式指定（空串=本机 psql）
elif [ -f "$MANIFEST_TXT" ]; then
  PG_CONTAINER="$(manifest_value pg_container)"
else
  echo "✗ 无法确定备份对应的 PG 实例（无 manifest.txt 且未设 PG_CONTAINER）；请显式指定容器名或 PG_CONTAINER=\"\"（本机）" >&2
  exit 2
fi
PG_USER="${PG_USER:-$(manifest_value pg_user)}"
PG_USER="${PG_USER:-artex}"
PG_DB="${PG_DB:-$(manifest_value pg_database)}"
PG_DB="${PG_DB:-artex}"
RESTORE_DB="${RESTORE_DB:-$PG_DB}"
if [ -z "${DATA_DIR+x}" ] && [ -f "$MANIFEST_TXT" ]; then
  DATA_DIR="$(manifest_value data_dir)"
fi
DATA_DIR="${DATA_DIR:-./data}"

# ── psql 通道：容器模式 fail-closed（绝不静默回落本机），仅显式空串走本机。
psql_in() {
  local db="$1"; shift
  if [ -n "$PG_CONTAINER" ]; then
    # 逐行比对而非管道 grep -q：pipefail 下 grep -q 命中早退会让上游吃 SIGPIPE(141)
    # 误判「未运行」（与 backup.sh:32-45 同款口径，C-P2-13）。
    local listing line running=0
    listing="$(docker ps --format '{{.Names}}' 2>/dev/null || true)"
    while IFS= read -r line; do
      if [ "$line" = "$PG_CONTAINER" ]; then
        running=1
        break
      fi
    done <<< "$listing"
    if [ "$running" != "1" ]; then
      echo "✗ 备份来源容器 $PG_CONTAINER 未运行——拒绝回落本机 psql（防 DROP 错库）" >&2
      exit 1
    fi
    docker exec -i "$PG_CONTAINER" psql -U "$PG_USER" -d "$db" -v ON_ERROR_STOP=1 "$@"
  else
    local args=(-U "$PG_USER" -d "$db" -v ON_ERROR_STOP=1 "$@")
    [ -n "${PGHOST:-}" ] && args+=(-h "$PGHOST")
    [ -n "${PGPORT:-}" ] && args+=(-p "$PGPORT")
    psql "${args[@]}"
  fi
}

db_tail_query() { # 库内链尾 "seq digest"（空链/表未建输出空串），与 dump 内最大 seq 行口径一致
  # stderr 落临时文件而不是 2>/dev/null || true：真实 psql 错误绝不能归一为空串
  # （否则链头核对把「查询失败」当成「空链」而放行）；仅 audit_events 表不存在
  # 与 backup.sh 的「（审计链为空：audit_events 表不存在）」等价，按空链处理。
  local err_file="$1" out
  if out="$(psql_in "$RESTORE_DB" -tAc \
      "SELECT seq || ' ' || digest FROM audit_events ORDER BY seq DESC LIMIT 1" 2>"$err_file")"; then
    printf '%s' "$out"
    return 0
  else
    local rc=$?
    if grep -qiE 'relation "[^"]*audit_events" does not exist' "$err_file" 2>/dev/null; then
      printf ''
      return 0
    fi
    echo "⛔ 审计链尾查询失败（不是「链为空」），恢复校验不能继续：" >&2
    cat "$err_file" >&2
    return "$rc"
  fi
}

echo "── [1/4] 预检"
[ -r "$DB_GZ" ] || { echo "✗ 缺 $DB_GZ——没有数据可恢复，停止"; exit 2; }
if [ ! -r "$DATA_TGZ" ]; then
  echo "⚠ 缺 $DATA_TGZ（备份时工作目录就不存在或未打包）——继续则不恢复工作目录"
  HAVE_DATA=0
else
  HAVE_DATA=1
fi
[ -r "$HEAD_TXT" ] || { echo "✗ 缺 $HEAD_TXT——审计链头没备份过，跨介质校验做不成，停止（校验没做成≠恢复成功）"; exit 2; }

echo "── [2/4] 审计链头预读（破坏性动作之前，只读备份；链头源自 db.sql.gz 快照）"
# 归一化（stdin → stdout）：backup.sh 从 db.sql.gz 的 COPY 数据解析链头，对空链
# 写「（审计链为空）」、对 audit_events 表不存在写「（审计链为空：audit_events 表
# 不存在）」，两者与空串等价（空链），否则 restore 会把这三个等价表示比成
# 「不一致」而误判恢复失败。
# 非空链头仍折叠空白为单个空格（不删除——seq 与 digest 之间的分隔空格若删掉，
# 「7 abc」和「79 bc」会比较相等，链头核对就被打穿了）。
norm_head_text() {
  local text
  text="$(awk 'NF{$1=$1;print}')"
  case "$text" in
    ""|"（审计链为空）"|"（审计链为空：audit_events 表不存在）") printf '' ;;
    *) printf '%s\n' "$text" ;;
  esac
}
norm_head() { norm_head_text < "$1"; }
EXPECT_HEAD="$(norm_head "$HEAD_TXT")"
echo "   备份链头：${EXPECT_HEAD:-（空）}"

echo "── [3/4] 整库替换 + 导入（目标库：$RESTORE_DB）"
# 破坏性确认：交互 tty 逐字输入库名；非交互（演练/自动化）用 RESTORE_CONFIRM 环境变量。
if [ -t 0 ]; then
  printf '   恢复会 DROP 并重建 %s、覆盖 %s —— 输入目标库名确认：' "$RESTORE_DB" "$DATA_DIR"
  read -r answer
else
  answer="${RESTORE_CONFIRM:-}"
fi
if [ "$answer" != "$RESTORE_DB" ]; then
  echo "✗ 确认不符（输入了「${answer:-空}」，目标库是 $RESTORE_DB）——未做任何改动"
  exit 1
fi

# 主密钥必须与库成对恢复（见 backup.sh 的 [4/4]）：库将回滚到备份时刻，密钥也
# 必须是那一刻的那把，否则密文列解不开、审计链 HMAC（DeriveAuditKey）全部失效。
# C-P2-2：落位必须**先于任何破坏性动作**——若目标不可写就零破坏退出，绝不出现
# 「库已 DROP/导入而密钥没同步」。同目录临时文件 + chmod 600 + 原子 mv；
# 备份集里没有 master_key 时不覆盖现有密钥，只提示——存量备份（早于本步）没有这一项。
if [ -f "$BACKUP_DIR/master_key" ]; then
  MASTER_KEY_DST="${ARTEX_MASTER_KEY_FILE:-./secrets/master_key}"
  if [ -f "$MASTER_KEY_DST" ] && ! cmp -s "$BACKUP_DIR/master_key" "$MASTER_KEY_DST"; then
    echo "⚠ 现有主密钥 $MASTER_KEY_DST 与备份里的不同：库将回滚到备份时刻，必须换成备份这把，否则密文列解不开。"
  fi
  MASTER_KEY_DIR="$(dirname "$MASTER_KEY_DST")"
  MASTER_KEY_TMP=""
  cleanup_master_key_tmp() { [ -z "$MASTER_KEY_TMP" ] || rm -f "$MASTER_KEY_TMP"; }
  trap cleanup_master_key_tmp EXIT
  mkdir -p "$MASTER_KEY_DIR" || { echo "✗ 无法创建主密钥目录 $MASTER_KEY_DIR——未做任何改动" >&2; exit 1; }
  MASTER_KEY_TMP="$(mktemp "$MASTER_KEY_DIR/.master_key.XXXXXX")" || {
    echo "✗ 无法在 $MASTER_KEY_DIR 创建主密钥临时文件（目标不可写？）——未做任何改动" >&2
    exit 1
  }
  cp "$BACKUP_DIR/master_key" "$MASTER_KEY_TMP" || { echo "✗ 写入主密钥临时文件失败——未做任何改动" >&2; exit 1; }
  chmod 600 "$MASTER_KEY_TMP" || { echo "✗ 设置主密钥临时文件权限 0600 失败——未做任何改动" >&2; exit 1; }
  cmp -s "$BACKUP_DIR/master_key" "$MASTER_KEY_TMP" || { echo "✗ 主密钥临时文件与备份逐字节不一致——未做任何改动" >&2; exit 1; }
  mv -f "$MASTER_KEY_TMP" "$MASTER_KEY_DST" || { echo "✗ 原子替换主密钥 $MASTER_KEY_DST 失败——未做任何改动" >&2; exit 1; }
  MASTER_KEY_TMP=""
  echo "   主密钥已按备份恢复 → $MASTER_KEY_DST"
else
  echo "   （备份集里没有 master_key：若当前启用着主密钥且库内有密文列，恢复后解不开——确认是否配套）"
fi

psql_in postgres <<SQL
DROP DATABASE IF EXISTS "$RESTORE_DB" WITH (FORCE);
CREATE DATABASE "$RESTORE_DB";
SQL
echo "   库已重建，导入 db.sql.gz …"
# -q 压掉例行回显；ON_ERROR_STOP 让任何导入错误以非零退出、配合 set -euo pipefail
# 直接中止——恢复中途失败绝不能伪装成功（后面的链头核对也兜底，但这里就停最干净）。
gunzip -c "$DB_GZ" | psql_in "$RESTORE_DB" -q -tA

if [ "$HAVE_DATA" = "1" ]; then
  echo "   解包工作目录 → $DATA_DIR"
  # backup.sh 以 `tar -C "$(dirname "$DATA_DIR")" "$(basename "$DATA_DIR")"` 打包；
  # 恢复必须用同样的基目录，否则非默认 DATA_DIR（/app/data、runtime/data）会被
  # 解到仓库根 ./data，报「恢复完成」却没还原工作目录（STEP3-3 D-P1-1）。
  DATA_PARENT="$(dirname "$DATA_DIR")"
  DATA_BASE="$(basename "$DATA_DIR")"
  mkdir -p "$DATA_PARENT"
  tar -C "$DATA_PARENT" -xzf "$DATA_TGZ"
  [ -e "$DATA_PARENT/$DATA_BASE" ] || {
    echo "✗ 解包后未找到目标工作目录 $DATA_DIR（归档成员与 DATA_DIR 不一致）" >&2
    exit 1
  }
fi

echo "── [4/4] 审计链头核对（链头取自 db.sql.gz 的 COPY 数据，逐字比对不降级）"
AUDIT_ERR_FILE="$(mktemp)"
trap 'rm -f "$AUDIT_ERR_FILE"' EXIT
ACTUAL_HEAD="$(db_tail_query "$AUDIT_ERR_FILE" | norm_head_text)"
if [ "$EXPECT_HEAD" != "$ACTUAL_HEAD" ]; then
  echo "⛔ 审计链头不一致——库内链尾与 db.sql.gz 快照内的链头对不上（数据没有还原到备份时刻的状态或备份被篡改），停止："
  echo "   备份（源自 db.sql.gz）：${EXPECT_HEAD:-（空）}"
  echo "   库内：${ACTUAL_HEAD:-（空）}"
  echo "   处置：别删这份恢复产物，保留现场排查（导入报错？备份不完整？库不对？链头被动过？）；"
  echo "   排查结论与处置记进 docs/OPS-RUNBOOK.md「演练记录」或事件记录。"
  exit 1
fi
echo "   一致：${ACTUAL_HEAD:-（空链一致）}"

if [ -n "${SMOKE_BINARY:-}" ]; then
  echo "── 冒烟：scripts/e2e_smoke.sh（恢复验证的最后一环）"
  ./scripts/e2e_smoke.sh "$SMOKE_BINARY" "${SMOKE_PORT:-8791}"
else
  echo "── 未给 SMOKE_BINARY，冒烟请手动跑（不跑不算恢复完成）："
  echo "   SMOKE 时需要服务起得来：ARTEX_PG_DSN 指到恢复后的库 + 二进制路径。"
  echo "   ./scripts/e2e_smoke.sh <二进制路径> [端口]"
fi

echo "✅ 恢复完成：$BACKUP_DIR → $RESTORE_DB（链头一致）"
