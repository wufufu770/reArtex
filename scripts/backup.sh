#!/usr/bin/env bash
# 备份脚本（0.14.9 批次八 H3）：数据库全量 + 工作目录 + 审计链头导出。
#
#   ./scripts/backup.sh [输出目录]     # 默认 ./backups/YYYYMMDD-HHMMSS/
#
# 纪律：
#   - pg_dump 用容器内客户端（宿主机不要求装 psql）；
#   - 工作目录打包排除 logs（可再生产物不进备份）；
#   - 审计链头（最大 seq + 其 digest）单独落文件——跨介质校验用（哈希链的
#     防篡改闭环：链头在外部介质上，库内全量重写可被发现；链头直接从 db.sql.gz
#     的 COPY 数据解析，与 dump 快照同源）；
#   - 非破坏性：只读操作，不锁业务表（pg_dump 一致性快照）。
#
# 容器探测（通用口径）：
#   旧版把默认容器名写死成某个固定名字（artex-pg），换部署形态就可能静默备份
#   到「另一个也在跑的 postgres 容器」——实测本机就同时存在 compose 的
#   reartex-postgres-1 与游离的 artex-pg 两个容器、都含 artex 库。现在按
#   ① PG_CONTAINER 环境变量 → ② 本仓库 compose 的 postgres 服务（权威）→
#   ③ 运行中的 postgres 镜像容器（历史默认名优先）的顺序取候选，并逐个核对
#   「容器里确实有目标库」才采用；一个都没有就报错退出，不产出半份备份。
#   备份集另落 manifest.txt 记录来源容器/库/时间/各产物 sha256——备份没有
#   来源记录，就无法事后判断「这份备份到底是哪份数据」。
set -euo pipefail
cd "$(dirname "$0")/.."

OUT="${1:-backups/$(date +%Y%m%d-%H%M%S)}"
mkdir -p "$OUT"

PG_USER="${PG_USER:-artex}"
PG_DB="${PG_DB:-artex}"
DATA_DIR="${DATA_DIR:-./data}"

# container_has_db <容器>：容器里存在目标库。
# 逐行比对而非管道 grep -q：本脚本开了 pipefail，grep -q 命中即退会让上游
# 收到 SIGPIPE（141）把整条管道判成失败——宁可多读几行也不做早退管道。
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

# detect_pg_container：按优先级挑出「确实含目标库」的 postgres 容器名。
detect_pg_container() {
  if [ -n "${PG_CONTAINER:-}" ]; then
    printf '%s\n' "$PG_CONTAINER"
    return 0
  fi

  local id name image
  # ② 本仓库 compose 的 postgres 服务（任意项目名都成立）——权威优先
  id="$(docker compose ps -q postgres 2>/dev/null || true)"
  id="${id%%$'\n'*}"
  if [ -n "$id" ]; then
    name="$(docker inspect -f '{{.Name}}' "$id" 2>/dev/null | sed 's#^/##' || true)"
    if [ -n "$name" ] && container_has_db "$name"; then
      printf '%s\n' "$name"
      return 0
    fi
    [ -n "$name" ] && echo "   （compose 的 postgres 容器 $name 里没有库 $PG_DB，继续找）" >&2
  fi

  # ③ 运行中的 postgres 镜像容器：历史默认名 artex-pg 优先，其余按启动序
  local rest=() ordered=()
  while IFS=$'\t' read -r name image; do
    case "$image" in
      *postgres*) [ -n "$name" ] && rest+=("$name") ;;
    esac
  done < <(docker ps --format '{{.Names}}\t{{.Image}}' 2>/dev/null || true)
  for name in "${rest[@]:-}"; do
    [ -n "$name" ] && [ "$name" = "artex-pg" ] && ordered+=("$name")
  done
  for name in "${rest[@]:-}"; do
    [ -n "$name" ] && [ "$name" != "artex-pg" ] && ordered+=("$name")
  done
  for name in "${ordered[@]:-}"; do
    [ -n "$name" ] || continue
    if container_has_db "$name"; then
      printf '%s\n' "$name"
      return 0
    fi
  done

  echo "找不到含数据库 $PG_DB 的 postgres 容器（候选：${ordered[*]:-无}）。" >&2
  echo "请确认容器在跑，或用 PG_CONTAINER=<容器名> 显式指定。" >&2
  return 1
}

PG_CONTAINER="$(detect_pg_container)"
echo "── 目标容器：$PG_CONTAINER（库 $PG_DB）"

echo "── [1/4] pg_dump → $OUT/db.sql.gz"
if ! docker exec "$PG_CONTAINER" pg_dump -U "$PG_USER" "$PG_DB" | gzip -c > "$OUT/db.sql.gz"; then
  rm -f "$OUT/db.sql.gz"
  echo "pg_dump 失败——已删除半份产物，不留坏备份。" >&2
  exit 1
fi
# 产物自检：gzip 完整 + 非空 + 确实是 pg_dump 输出（防止「导出成功但内容不对」）。
# 注意：不能写 gzip -dc | head -20 | grep——head 早退会让 gzip 吃 SIGPIPE，
# 在 pipefail 下整条管道被判失败（实测误报过一次）。sed -n 不早退，安全。
if ! gzip -t "$OUT/db.sql.gz" 2>/dev/null || [ ! -s "$OUT/db.sql.gz" ]; then
  rm -f "$OUT/db.sql.gz"
  echo "pg_dump 产物自检不过（空/损坏）——已删除，不留坏备份。" >&2
  exit 1
fi
dump_head="$(gzip -dc "$OUT/db.sql.gz" 2>/dev/null | sed -n '1,20p' || true)"
case "$dump_head" in
  *"PostgreSQL database dump"*) ;;
  *)
    rm -f "$OUT/db.sql.gz"
    echo "pg_dump 产物不是 pg_dump 输出——已删除，不留坏备份。" >&2
    exit 1
    ;;
esac

echo "── [2/4] 工作目录 → $OUT/data.tar.gz（排除 logs）"
# 0.18.12 起外置记忆库（amber-memory）与测评器（veto-eval）不再随本仓分发，
# 它们的 SQLite 数据面由各自仓的运维脚本备份，不进本仓备份集。
tar_members=()
if [ -d "$DATA_DIR" ]; then
  tar_members+=(-C "$(dirname "$DATA_DIR")" "$(basename "$DATA_DIR")")
else
  echo "   （工作目录不存在，跳过：$DATA_DIR）"
fi
if [ "${#tar_members[@]}" -gt 0 ]; then
  tar -czf "$OUT/data.tar.gz" --exclude='*/logs' "${tar_members[@]}"
fi

echo "── [3/4] 审计链头（取自 $OUT/db.sql.gz 的 dump 内容）→ $OUT/audit-head.txt"
# C-P1：旧版在 pg_dump 结束后另开 psql 查链尾，dump 期间任意审计追加都会让
# audit-head.txt 比 db.sql.gz 更新，restore.sh 的逐字核对门反而把好备份判红。
# 现在从 dump 文本自身的 COPY public.audit_events (...) 数据块中解析出最大
# seq 的「seq digest」：与 db.sql.gz 严格同源、同快照，全程只读、零停写。
# 格式依据：pg_dump 文本格式按 COPY 头列出的列序输出，字段以字面 \t 分隔，
# 数据内的制表/换行/反斜杠转义为 \t/\n/\\，故逐行按 \t 切分无歧义；列序从
# COPY 头动态定位 seq/digest，不依赖 db/schema.sql 的物理列顺序。
# fail-closed：列清单缺 seq/digest、行列数不符、seq/digest 非法、COPY 块未闭合
# 或未见 dump 结束标记，一律报错退出，绝不写空链头冒充「空链」。
parse_dump_audit_head() {
  awk '
  function seq_gt(a, b) { # a/b 均为纯数字串，按位数+字典序做精确整数比较，不丢 BIGINT 精度
    if (length(a) != length(b)) return (length(a) > length(b))
    return (("" a) > ("" b))
  }
  /^-- PostgreSQL database dump complete[[:space:]]*$/ { trailer = 1 }
  /^COPY[[:space:]]+(["]?[A-Za-z_][A-Za-z0-9_]*["]?\.)?["]?audit_events["]?[[:space:]]*\(/ {
    line = $0
    sub(/^COPY[[:space:]]+/, "", line)
    lp = index(line, "(")
    rp = index(line, ")")
    if (lp == 0 || rp <= lp) {
      print "COPY audit_events 头缺少列清单" > "/dev/stderr"
      err = 1
      next
    }
    ncols = split(substr(line, lp + 1, rp - lp - 1), cols, ",")
    seq_col = 0
    digest_col = 0
    for (i = 1; i <= ncols; i++) {
      c = cols[i]
      gsub(/^[[:space:]]+|[[:space:]]+$/, "", c)
      gsub(/^"|"$/, "", c)
      if (c == "seq") seq_col = i
      if (c == "digest") digest_col = i
    }
    saw_copy = 1
    in_audit = 1
    if (seq_col == 0 || digest_col == 0) {
      print "COPY audit_events 列清单缺少 seq 或 digest 列" > "/dev/stderr"
      err = 1
      next
    }
    next
  }
  in_audit {
    if ($0 == "\\.") { in_audit = 0; next }
    nf = split($0, fields, "\t")
    if (nf != ncols) {
      print "COPY audit_events 数据行列数与列清单不符（期望 " ncols "，实际 " nf "）" > "/dev/stderr"
      err = 1
      next
    }
    s = fields[seq_col]
    d = fields[digest_col]
    if (s !~ /^[0-9]+$/) {
      print "COPY audit_events 数据行 seq 非法：" s > "/dev/stderr"
      err = 1
      next
    }
    if (d == "" || d == "\\N" || d ~ /[[:space:]]/ || d ~ /\\/) {
      print "COPY audit_events 数据行 digest 非法（空/NULL/含空白或转义）" > "/dev/stderr"
      err = 1
      next
    }
    if (best_seq == "" || seq_gt(s, best_seq)) { best_seq = s; best_digest = d }
    next
  }
  END {
    if (in_audit) {
      print "COPY audit_events 数据块未以 \\. 正常闭合（dump 可能被截断）" > "/dev/stderr"
      err = 1
    }
    if (err) exit 1
    if (!trailer) {
      print "未见 pg_dump 结束标记（dump 可能被截断）" > "/dev/stderr"
      exit 1
    }
    if (!saw_copy) print "EMPTY_TABLE"
    else if (best_seq == "") print "EMPTY"
    else print best_seq " " best_digest
  }
  '
}

head_tmp="$(mktemp "$OUT/.audit-head.XXXXXX")" || exit 1
err_file="$OUT/.audit-err"
if ! { gzip -dc "$OUT/db.sql.gz" | parse_dump_audit_head; } 2>"$err_file" > "$head_tmp"; then
  rm -f "$head_tmp"
  echo "审计链头从 db.sql.gz 解析失败（与 dump 快照不同源，备份不可信）：" >&2
  cat "$err_file" >&2
  rm -f "$err_file"
  exit 1
fi
rm -f "$err_file"
case "$(cat "$head_tmp")" in
  "EMPTY")
    echo "（审计链为空）" > "$head_tmp"
    ;;
  "EMPTY_TABLE")
    echo "（审计链为空：audit_events 表不存在）" > "$head_tmp"
    ;;
  *)
    # 双重确认解析出的链头确为「seq digest」单行，异常输出绝不当链头落位
    if [ "$(wc -l < "$head_tmp" | tr -d '[:space:]')" != "1" ] || ! grep -Eq '^[0-9]+ [^[:space:]]+$' "$head_tmp"; then
      rm -f "$head_tmp"
      echo "审计链头解析结果非法（非「seq digest」单行），备份不可信。" >&2
      exit 1
    fi
    ;;
esac
mv "$head_tmp" "$OUT/audit-head.txt"

echo "── [4/4] 平台主密钥（与库内密文成对）→ $OUT/master_key"
# 主密钥与库内密文是**成对**的：只恢复库不恢复密钥，密文列（LLM API Key、recon
# 凭据、小程序 token）就解不开；只恢复密钥不恢复库同样对不上。默认一并纳入备份集。
# BACKUP_MASTER_KEY=0 可跳过（适用于把备份放在信任度更低的位置、密钥自行另存）。
MASTER_KEY_SRC="${ARTEX_MASTER_KEY_FILE:-./secrets/master_key}"
if [ "${BACKUP_MASTER_KEY:-1}" = "0" ]; then
  echo "   （BACKUP_MASTER_KEY=0：跳过。⚠ 库内若有密文列，这份备份将无法解密）"
  MASTER_KEY_STATE="skipped"
elif [ -f "$MASTER_KEY_SRC" ]; then
  cp -p "$MASTER_KEY_SRC" "$OUT/master_key"
  chmod 600 "$OUT/master_key"
  MASTER_KEY_STATE="included"
  echo "   已纳入。⚠ 这份备份集同时含库与主密钥：能解开库内密文，须与 db.sql.gz 同等保管。"
else
  MASTER_KEY_STATE="absent"
  echo "   （未发现 $MASTER_KEY_SRC：未启用主密钥，或密钥不在本机——若库内有密文列，这份备份无法解密）"
fi

# 来源清单：容器/库/时间/产物 sha256。
# 先写临时 manifest（自哈希不可能成立，故只列除 manifest.txt 外的实际产物，
# 让 sha256sum -c manifest.txt 可验证），再原子 mv 落位；sha256sum 失败不再
# 被 || true 吞掉（C-P2-14）。
MANIFEST_TMP=$(mktemp "$OUT/.manifest.XXXXXX") || exit 1
{
  echo "# reArtex 备份来源清单"
  echo "created_at: $(date -Iseconds)"
  echo "pg_container: $PG_CONTAINER"
  echo "pg_database: $PG_DB"
  echo "pg_user: $PG_USER"
  echo "data_dir: $DATA_DIR"
  echo "master_key: $MASTER_KEY_STATE"
  echo "--- sha256 ---"
  manifest_files=()
  for f in "$OUT"/*; do
    [ -f "$f" ] || continue
    if [ "$f" = "$OUT/manifest.txt" ]; then continue; fi
    manifest_files+=("$(basename "$f")")
  done
  if [ "${#manifest_files[@]}" -gt 0 ]; then
    (cd "$OUT" && sha256sum "${manifest_files[@]}")
  fi
} > "$MANIFEST_TMP" || { rm -f "$MANIFEST_TMP"; exit 1; }
mv "$MANIFEST_TMP" "$OUT/manifest.txt"

echo "✅ 备份完成：$OUT"
ls -la "$OUT"
