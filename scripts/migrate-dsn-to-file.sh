#!/bin/sh
# A-09（0.15.79）：把 config.json 里的明文 DSN 迁移到一次性文件。
#
# 复用 config.readAndBurnDSNFile 的语义：ARTEX_PG_DSN_FILE 指向的文件读入即
# 清零删除——连接串不常驻磁盘，agent（与 server 同 UID）无从捡拾。
#
# 做三件事（严格按此顺序，任一步失败即清晰报错并非零退出，绝不先删源后写目标）：
#   1. 从 config.json 只读地取出 database.dsn；
#   2. 写一次性文件（0600，默认 ./artex-pg-dsn.one-time，可用第二参数指定），
#      回读校验内容一致后再原子替换目标文件；
#   3. 只有目标文件确认写入成功，才从 config.json 原子删掉 dsn 字段
#      （database 其余字段保留，原文件权限保留）。
# 结尾提示 operator 设置 ARTEX_PG_DSN_FILE 指向该文件（compose/systemd/环境）。
# 注意：一次性文件在 server 下一次成功读取后即被删除——务必先把路径配置好。
#
# 用法：scripts/migrate-dsn-to-file.sh [config.json 路径] [一次性文件路径]
# 退出码：0 = 迁移完成；1 = 无需迁移或出错（带说明）。
#
# 依赖 python3（标准库 json，无第三方依赖——与 scripts/rsi_guard.py 同口径）。

set -eu

CONFIG=${1:-${ARTEX_CONFIG:-./config.json}}
OUTFILE=${2:-./artex-pg-dsn.one-time}
TMP_OUT=""

cleanup() {
    [ -z "$TMP_OUT" ] || rm -f "$TMP_OUT"
}
trap cleanup EXIT
trap 'exit 1' INT TERM

if [ ! -f "$CONFIG" ]; then
    echo "[migrate-dsn] 配置文件 $CONFIG 不存在 —— 无需迁移" >&2
    exit 1
fi

# 步骤 1：只读地取出 database.dsn；解析失败或无 dsn 时 config.json 零改动。
if DSN=$(python3 - "$CONFIG" <<'PYEOF'
import json, sys

path = sys.argv[1]
with open(path, encoding="utf-8") as f:
    cfg = json.load(f)
db = cfg.get("database")
dsn = db.get("dsn", "") if isinstance(db, dict) else ""
if not dsn:
    print("[migrate-dsn] python: %s 未含明文 database.dsn —— 无需迁移" % path, file=sys.stderr)
    sys.exit(2)
print(dsn)
PYEOF
); then
    :
else
    RC=$?
    if [ "$RC" -eq 2 ]; then
        exit 1
    fi
    echo "[migrate-dsn] 解析 $CONFIG 失败（config.json 未改动）" >&2
    exit 1
fi

# 步骤 2：先在目标同目录写临时文件，回读校验内容一致且权限 0600，
# 再原子 mv 到 OUTFILE；失败时 config.json 的 dsn 仍在，不会丢口令。
OUTDIR=$(dirname "$OUTFILE")
if [ ! -d "$OUTDIR" ]; then
    echo "[migrate-dsn] 一次性文件目录 $OUTDIR 不存在，无法写入（config.json 未改动）" >&2
    exit 1
fi

umask 077
TMP_OUT=$(mktemp "$OUTDIR/.artex-pg-dsn.XXXXXX") || {
    echo "[migrate-dsn] 创建一次性临时文件失败（config.json 未改动）" >&2
    exit 1
}
if ! printf '%s\n' "$DSN" > "$TMP_OUT"; then
    echo "[migrate-dsn] 写入一次性临时文件失败（config.json 未改动）" >&2
    exit 1
fi
if ! chmod 600 "$TMP_OUT"; then
    echo "[migrate-dsn] 设置一次性临时文件权限 0600 失败（config.json 未改动）" >&2
    exit 1
fi
if ! WRITTEN=$(cat "$TMP_OUT"); then
    echo "[migrate-dsn] 回读一次性临时文件失败（config.json 未改动）" >&2
    exit 1
fi
if [ "$WRITTEN" != "$DSN" ] || [ ! -s "$TMP_OUT" ]; then
    echo "[migrate-dsn] 一次性临时文件回读校验不一致（config.json 未改动）" >&2
    exit 1
fi
if ! mv -f "$TMP_OUT" "$OUTFILE"; then
    echo "[migrate-dsn] 原子替换 $OUTFILE 失败（config.json 未改动）" >&2
    exit 1
fi
TMP_OUT=""
if ! FINAL=$(cat "$OUTFILE"); then
    echo "[migrate-dsn] 回读 $OUTFILE 失败；请人工核对该文件并恢复 config.json 的 dsn" >&2
    exit 1
fi
if [ "$FINAL" != "$DSN" ]; then
    echo "[migrate-dsn] $OUTFILE 内容校验失败；请人工核对该文件并恢复 config.json 的 dsn" >&2
    exit 1
fi

# 步骤 3：目标文件已校验成功，才原子删除 config.json 的 database.dsn。
if python3 - "$CONFIG" <<'PYEOF'
import json, os, stat, sys

path = sys.argv[1]
with open(path, encoding="utf-8") as f:
    cfg = json.load(f)
db = cfg.get("database")
if not isinstance(db, dict) or not db.pop("dsn", None):
    print("[migrate-dsn] python: %s 已无 database.dsn" % path, file=sys.stderr)
    sys.exit(2)
tmp = path + ".migrating"
mode = stat.S_IMODE(os.stat(path).st_mode)
try:
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(cfg, f, ensure_ascii=False, indent=2)
        f.write("\n")
    os.chmod(tmp, mode)
    os.replace(tmp, path)
except Exception:
    try:
        os.unlink(tmp)
    except OSError:
        pass
    raise
PYEOF
then
    :
else
    RC=$?
    if [ "$RC" -eq 2 ]; then
        echo "[migrate-dsn] $CONFIG 的 dsn 已不存在，无需重复迁移" >&2
        exit 1
    fi
    echo "[migrate-dsn] 删除 $CONFIG 的 database.dsn 失败；口令仍安全保存在一次性文件 $OUTFILE（0600），请人工排查后清理" >&2
    exit 1
fi

echo "[migrate-dsn] 已完成："
echo "  1. DSN（含口令）写入并校验一次性文件 $OUTFILE（0600）"
echo "  2. config.json 里的 database.dsn 已删除（database 其余字段保留）"
echo ""
echo "后续（必做）：为 server 进程设置环境变量 ARTEX_PG_DSN_FILE=$OUTFILE"
echo "  （compose: env_file 或 environment；systemd: Environment= 行）。"
echo "  server 下一次成功读取会立即清零删除该文件（readAndBurnDSNFile 语义）；"
echo "  未设置 ARTEX_PG_DSN_FILE 就重启会因无 DSN 来源而启动失败——这是刻意"
echo "  的 fail-closed，防止连接串悄悄回落到磁盘明文。"
exit 0
