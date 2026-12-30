#!/usr/bin/env bash
# 3C 后置卡：非审计表按月 RANGE 分区的安全规划与影子表迁移 rehearsal。
#
# 默认 DRY_RUN=1：只打印由 db/partition_report.go（StaticPartitionPlan /
# PartitionDryRunPreview）生成的操作清单与 SQL 预览；不连库、不执行 SQL、
# 不碰现役表与审计链。
#
# 仅当同时满足以下全部条件时才在派生测试库上执行影子表迁移：
#   APPLY_PARTITION=1
#   DRY_RUN=0
#   ARTEX_PG_DSN 指向派生测试库（库名必须以 artex_test_ 开头，由
#   db.ValidateDerivedPartitionDSN 校验，绝不读取 config.json / secrets 中的现役 DSN）
#
# 边界：所有 DDL 仅作用于新建的 <table>_part_shadow* 影子对象；
# 绝不重建/改写现役 llm_usage / llm_records / activity；
# audit_events（哈希链）与 audit_anchors（外部锚点）零触碰、零 DDL。
# 回滚：逐分区 ALTER TABLE <table>_part_shadow DETACH PARTITION <part> CONCURRENTLY
#      （PG 14+，事务块外），随后仅清理影子对象。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

# D-P2-4：不硬编码单一机器的 Go 路径，优先 GO_BIN_DIR / GO 覆盖，否则用 PATH 中的 go。
GO_BIN_DIR="${GO_BIN_DIR:-}"
if [ -n "$GO_BIN_DIR" ] && [ -x "$GO_BIN_DIR/go" ]; then
  export PATH="$GO_BIN_DIR:$PATH"
fi
if [ -n "${GO:-}" ]; then
  GO_BIN="$GO"
elif command -v go >/dev/null 2>&1; then
  GO_BIN="$(command -v go)"
else
  echo "错误：找不到 go；请将 go 加入 PATH 或通过 GO=/path/to/go 指定" >&2
  exit 1
fi
export GOFLAGS=-mod=readonly GOPROXY=off

DRY_RUN="${DRY_RUN:-1}"
APPLY_PARTITION="${APPLY_PARTITION:-0}"
export ARTEX_PG_DSN="${ARTEX_PG_DSN:-}"

WORK_ROOT="${TMPDIR:-/tmp/opencode}"
mkdir -p "$WORK_ROOT"
GEN_DIR="$(mktemp -d "$WORK_ROOT/partition3c.XXXXXX")"
trap 'rm -rf "$GEN_DIR"' EXIT

# 由 db/partition_report.go 生成只读操作清单 / SQL 预览 / DSN 派生库校验。
cat > "$GEN_DIR/gen.go" <<'GOEOF'
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/Autumn-27/artex/db"
)

func main() {
	switch os.Getenv("PARTITION_GEN_MODE") {
	case "plan":
		p := db.StaticPartitionPlan(time.Now().UTC())
		if err := db.ValidatePartitionPlan(p); err != nil {
			fmt.Fprintln(os.Stderr, "分区规划静态自检失败:", err)
			os.Exit(1)
		}
		fmt.Print(p.String())
	case "preview":
		now := time.Now().UTC()
		fmt.Print(db.PartitionDryRunPreview(now, db.SuggestedPartitionMonths(nil, nil, now, 2)))
	case "dsn":
		name, err := db.ValidateDerivedPartitionDSN(os.Getenv("ARTEX_PG_DSN"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "拒绝执行:", err)
			os.Exit(2)
		}
		fmt.Println(name)
	default:
		fmt.Fprintln(os.Stderr, "未知生成模式")
		os.Exit(2)
	}
}
GOEOF

gen() {
  PARTITION_GEN_MODE="$1" "$GO_BIN" run "$GEN_DIR/gen.go"
}

echo "=== 3C 非审计表按月 RANGE 分区：默认 dry-run（DRY_RUN=$DRY_RUN，APPLY_PARTITION=$APPLY_PARTITION）==="
gen plan

if [ "$APPLY_PARTITION" != "1" ]; then
  echo "（仅打印操作清单；未执行任何 SQL。如需在派生测试库上演练影子表，请显式 APPLY_PARTITION=1 DRY_RUN=0 ARTEX_PG_DSN=<artex_test_* DSN>）"
  exit 0
fi

if [ "$DRY_RUN" != "0" ]; then
  echo "错误：APPLY_PARTITION=1 但 DRY_RUN=$DRY_RUN（默认为 1）；请同时显式 DRY_RUN=0 才允许在派生测试库执行影子表迁移" >&2
  exit 2
fi

if [ -z "$ARTEX_PG_DSN" ]; then
  echo "错误：未提供 ARTEX_PG_DSN；拒绝执行（不读取 config.json / secrets 中的现役 DSN）" >&2
  exit 2
fi

if ! DB_NAME="$(gen dsn)"; then
  echo "错误：ARTEX_PG_DSN 未通过派生测试库校验，拒绝执行（不回显 DSN）" >&2
  exit 2
fi
echo "派生测试库校验通过（仅库名，不回显凭据）：$DB_NAME"

if ! command -v psql >/dev/null 2>&1; then
  echo "错误：找不到 psql，无法执行派生测试库影子表演练" >&2
  exit 1
fi

psql_exec() {
  psql -v ON_ERROR_STOP=1 -q -X "$ARTEX_PG_DSN" "$@"
}

psql_query() {
  psql -v ON_ERROR_STOP=1 -q -X -t -A "$ARTEX_PG_DSN" "$@"
}

echo "=== 影子表 DDL 预览（仅预览，以下按派生库实际边界演练）==="
gen preview

# 前置核对：现役表行数 / ts 边界 / NULL 数 / 主键与外键定义；影子表不得已存在。
for TABLE in llm_usage llm_records activity; do
  case "$TABLE" in
    llm_usage|llm_records) TS_COL="ts" ;;
    activity)              TS_COL="created_at" ;;
  esac
  SHADOW="${TABLE}_part_shadow"
  EXISTS="$(psql_query -c "SELECT to_regclass('${SHADOW}')::text;")"
  if [ "$EXISTS" != "" ]; then
    echo "错误：影子表 ${SHADOW} 已存在；为避免覆盖既有演练对象，拒绝执行（请先人工核对并按回滚说明处理）" >&2
    exit 3
  fi
  INFO="$(psql_query -c "SELECT count(*) || ' | min=' || coalesce(min(${TS_COL})::text,'-') || ' | max=' || coalesce(max(${TS_COL})::text,'-') || ' | null_ts=' || count(*) FILTER (WHERE ${TS_COL} IS NULL) FROM ${TABLE};")"
  echo "前置核对 ${TABLE}: ${INFO}"
  psql_exec -c "SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='${TABLE}'::regclass AND contype IN ('p','f') ORDER BY contype, conname;"
done

# 演练月份：三表现有月份的并集 + 当前月与次月（最多 12 个月，避免长历史一次铺开）。
# 先按 YYYY-MM 降序取最新的 12 个月以保证当前月与次月始终保留，再升序恢复分区边界顺序。
RAW_MONTHS="$(psql_query -c "
SELECT to_char(date_trunc('month', ts AT TIME ZONE 'UTC'), 'YYYY-MM') FROM llm_usage WHERE ts IS NOT NULL
UNION
SELECT to_char(date_trunc('month', ts AT TIME ZONE 'UTC'), 'YYYY-MM') FROM llm_records WHERE ts IS NOT NULL
UNION
SELECT to_char(date_trunc('month', created_at AT TIME ZONE 'UTC'), 'YYYY-MM') FROM activity WHERE created_at IS NOT NULL
UNION
SELECT to_char(date_trunc('month', now() AT TIME ZONE 'UTC'), 'YYYY-MM')
UNION
SELECT to_char(date_trunc('month', now() AT TIME ZONE 'UTC') + interval '1 month', 'YYYY-MM');
")"
mapfile -t MONTHS < <(printf '%s\n' "$RAW_MONTHS" | grep -E '^[0-9]{4}-(0[1-9]|1[0-2])$' | sort -ru | head -12 | sort)
if [ "${#MONTHS[@]}" -eq 0 ]; then
  echo "错误：无法从派生库推导合法演练月份" >&2
  exit 4
fi
echo "演练月份（UTC，${#MONTHS[@]} 个）：${MONTHS[*]}"

for TABLE in llm_usage llm_records activity; do
  case "$TABLE" in
    llm_usage)
      TS_COL="ts"
      IDX_DEFS=("(task_id)" "(task_id, model)" "(exploration_id)")
      ;;
    llm_records)
      TS_COL="ts"
      IDX_DEFS=("(ts)" "(session_id)")
      ;;
    activity)
      TS_COL="created_at"
      IDX_DEFS=("(exploration_id, node_id, id)" "(exploration_id, id)" "(exploration_id, worker, id)")
      ;;
  esac
  SHADOW="${TABLE}_part_shadow"

  echo "--- 影子父表 ${SHADOW}（不改现役 ${TABLE}）---"
  psql_exec -c "CREATE TABLE ${SHADOW} (LIKE ${TABLE} INCLUDING DEFAULTS INCLUDING STORAGE);"
  psql_exec -c "ALTER TABLE ${SHADOW} ALTER COLUMN ${TS_COL} SET NOT NULL;"
  psql_exec -c "ALTER TABLE ${SHADOW} ADD CONSTRAINT ${SHADOW}_pk PRIMARY KEY (id, ${TS_COL});"
  if [ "$TABLE" = "activity" ]; then
    # LIKE 不复制 REFERENCES；影子父表需重建出向外键以校验语义等价。
    psql_exec -c "ALTER TABLE ${SHADOW} ADD CONSTRAINT ${SHADOW}_exploration_fk FOREIGN KEY (exploration_id) REFERENCES explorations(id) ON DELETE CASCADE;"
    psql_exec -c "ALTER TABLE ${SHADOW} ADD CONSTRAINT ${SHADOW}_node_fk FOREIGN KEY (node_id) REFERENCES exploration_nodes(id) ON DELETE SET NULL;"
  fi
  psql_exec -c "ALTER TABLE ${SHADOW} PARTITION BY RANGE (${TS_COL});"

  # 先在影子父表建 ON ONLY 索引（invalid），再逐分区 CONCURRENTLY 建同名索引，
  # ATTACH 时由 PostgreSQL 自动挂载并置 valid，避免持有现役表的长锁。
  for DEF in "${IDX_DEFS[@]}"; do
    psql_exec -c "CREATE INDEX ON ONLY ${SHADOW} ${DEF};"
  done

  for YM in "${MONTHS[@]}"; do
    NEXT_YM="$(date -u -d "${YM}-01 +1 month" +%Y-%m)"
    LABEL="${YM//-/_}"
    PART="${SHADOW}_${LABEL}"
    psql_exec -c "CREATE TABLE ${PART} (LIKE ${SHADOW} INCLUDING DEFAULTS INCLUDING STORAGE);"
    for DEF in "${IDX_DEFS[@]}"; do
      psql_exec -c "CREATE INDEX CONCURRENTLY ON ${PART} ${DEF};"
    done
    psql_exec -c "ALTER TABLE ${SHADOW} ATTACH PARTITION ${PART} FOR VALUES FROM ('${YM}-01T00:00:00Z') TO ('${NEXT_YM}-01T00:00:00Z');"
  done

  echo "后置核对 ${SHADOW}: $(psql_query -c "SELECT 'partitions=' || count(*) FROM pg_inherits WHERE inhparent='${SHADOW}'::regclass;")"
  psql_exec -c "SELECT conname, pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid='${SHADOW}'::regclass AND contype IN ('p','f') ORDER BY contype, conname;"
  psql_exec -c "SELECT (SELECT count(*) FROM ${TABLE}) AS live_rows, (SELECT count(*) FROM ${SHADOW}) AS shadow_rows, (SELECT count(*) FROM pg_index WHERE indrelid='${SHADOW}'::regclass AND NOT indisvalid) AS invalid_parent_indexes;"
done

echo "=== 回滚说明（仅派生测试库 ${DB_NAME}；逐分区在事务块外执行）==="
for TABLE in llm_usage llm_records activity; do
  SHADOW="${TABLE}_part_shadow"
  for YM in "${MONTHS[@]}"; do
    LABEL="${YM//-/_}"
    echo "ALTER TABLE ${SHADOW} DETACH PARTITION ${SHADOW}_${LABEL} CONCURRENTLY; -- PG 14+，事务块外；低版本退化为短锁 DETACH PARTITION"
  done
  echo "# 仅可按需清理 ${SHADOW}* 影子对象；现役 ${TABLE} 与 audit_events / audit_anchors 零改动。"
done
echo "=== 完成：影子表演练结束，现役表与审计链未被修改 ==="
