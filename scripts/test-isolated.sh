#!/usr/bin/env bash
# 隔离库回归入口：把 ARTEX_PG_DSN 指向独立派生库，避免共享库重建造成 42P01/3D000 伪失败。
# 用法：scripts/test-isolated.sh ./server -run 'TestX' -count=1
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"
export PATH="/home/analyst/sdk/go1.26.3/bin:$PATH"
export GOFLAGS=-mod=readonly GOPROXY=off
if [ -z "${ARTEX_PG_DSN:-}" ] && [ -f secrets/pg_dsn_admin ]; then
  export ARTEX_PG_DSN="$(sed -e 's#@postgres:#@172.20.0.2:#' -e 's#/artex?#/artex_test_isolated?#' secrets/pg_dsn_admin)"
fi
exec go test "$@"
