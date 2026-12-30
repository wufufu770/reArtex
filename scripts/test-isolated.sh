#!/usr/bin/env bash
# 隔离库回归入口：把 ARTEX_PG_DSN 指向独立派生库，避免共享库重建造成 42P01/3D000 伪失败。
# 用法：scripts/test-isolated.sh ./server -run 'TestX' -count=1
#
# 可覆盖的环境变量（未设时回退 PATH 与下方默认端点）：
#   GO_BIN_DIR            Go 工具链 bin 目录（可选；未设时直接用 PATH 中的 go）
#   GO                    go 可执行文件路径（默认 PATH 或 $GO_BIN_DIR/go）
#   ARTEX_TEST_PG_HOST    派生 DSN 里的 PG 主机（默认 172.20.0.2）
#   ARTEX_PG_DSN_FILE     管理期 DSN 文件（默认 secrets/pg_dsn_admin）
#   ARTEX_TEST_PG_DB      派生库名（默认 artex_test_isolated）
#   ARTEX_PG_DSN          显式测试库 DSN；给出后直接使用，不再读文件派生。
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"
GO_BIN_DIR="${GO_BIN_DIR:-}"
if [ -n "$GO_BIN_DIR" ] && [ -x "$GO_BIN_DIR/go" ]; then
  export PATH="${GO_BIN_DIR}:$PATH"
fi
if [ -n "${GO:-}" ]; then
  GO_BIN="$GO"
elif command -v go >/dev/null 2>&1; then
  GO_BIN="$(command -v go)"
elif [ -n "$GO_BIN_DIR" ] && [ -x "${GO_BIN_DIR}/go" ]; then
  GO_BIN="${GO_BIN_DIR}/go"
else
  echo "错误：找不到 go；请通过 GO_BIN_DIR 或 GO 指定，或将 go 加入 PATH" >&2
  exit 1
fi
export GOFLAGS=-mod=readonly GOPROXY=off

PG_HOST="${ARTEX_TEST_PG_HOST:-172.20.0.2}"
DSN_FILE="${ARTEX_PG_DSN_FILE:-secrets/pg_dsn_admin}"
DSN_DB="${ARTEX_TEST_PG_DB:-artex_test_isolated}"

if [ -z "${ARTEX_PG_DSN:-}" ]; then
  if [ ! -f "$DSN_FILE" ]; then
    echo "错误：未显式提供 ARTEX_PG_DSN，且找不到管理期 DSN 文件 $DSN_FILE —— 拒绝在无隔离库的情况下直跑测试（请提供 ARTEX_PG_DSN 或 ARTEX_PG_DSN_FILE/该文件）" >&2
    exit 1
  fi
  export ARTEX_PG_DSN="$(sed -e "s#@postgres:#@${PG_HOST}:#" -e "s#@postgres/#@${PG_HOST}/#" -e "s#/artex?#/${DSN_DB}?#" "$DSN_FILE")"
fi
exec "$GO_BIN" test "$@"
