#!/usr/bin/env bash
# D 组 4B/5C：跨模型 harness 确定性回归门禁（只读、零出网、零 LLM eval、无靶场）。
#
# 调用 server/capability_contract_test.go 的金标准快照：
#   - agent/schemafingerprint.go 最终工具 schema 指纹；
#   - agent/singleloop_core.go 八能力组与常驻清单；
#   - internal/sodpolicy 放行/豁免清单与锁定基线行为探针；
# 断言切换 profile/model 时安全面指纹零漂移，非安全面差异显式列出。
#
# 由 scripts/precommit-test.sh（CI 已调用）挂入，不改 .github/workflows/ci.yml
# 的 eval job，不引入任何靶场或 LLM 评分基准。
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"

GO_BIN_DIR="${GO_BIN_DIR:-/home/analyst/sdk/go1.26.3/bin}"
if [ -x "$GO_BIN_DIR/go" ]; then
  export PATH="$GO_BIN_DIR:$PATH"
fi
GO_BIN="${GO:-go}"
export GOFLAGS=-mod=readonly GOPROXY=off

# server 包 TestMain 要求派生测试库（显式 DSN 下 fail-closed）；沿用
# scripts/test-isolated.sh 的派生口径，避免碰现役库。
if [ -z "${ARTEX_PG_DSN:-}" ]; then
  DSN_FILE="${ARTEX_PG_DSN_FILE:-secrets/pg_dsn_admin}"
  PG_HOST="${ARTEX_TEST_PG_HOST:-172.20.0.2}"
  DSN_DB="${ARTEX_TEST_PG_DB:-artex_test_isolated}"
  if [ -f "$DSN_FILE" ]; then
    export ARTEX_PG_DSN="$(sed -e "s#@postgres:#@${PG_HOST}:#" -e "s#@postgres/#@${PG_HOST}/#" -e "s#/artex?#/${DSN_DB}?#" "$DSN_FILE")"
  fi
fi

"$GO_BIN" test ./server -run '^TestCapabilityContract' -count=1 -timeout 5m
