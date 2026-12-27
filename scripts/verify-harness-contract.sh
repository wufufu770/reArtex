#!/usr/bin/env bash
# D 组 4B/5C：跨模型 harness 确定性回归门禁（零 LLM eval、无靶场）。
#
# 调用 server/capability_contract_test.go 的金标准快照：
#   - agent/schemafingerprint.go 最终工具 schema 指纹；
#   - agent/singleloop_core.go 八能力组与常驻清单；
#   - internal/sodpolicy 放行/豁免清单与锁定基线行为探针；
# 断言切换 profile/model 时安全面指纹零漂移，非安全面差异显式列出。
#
# 注意：server 包 TestMain 会在 ARTEX_PG_DSN 指向的 PG 主机上重建派生库
# artex_test_server（只碰 artex_test_* 派生库，不碰现役库），因此并非「零出网」。
# 调用方必须显式提供 ARTEX_PG_DSN；本脚本不硬编码任何单一 PG 主机，也不从
# secrets 派生 DSN（fail-closed）。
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

# server 包 TestMain 要求派生测试库（显式 DSN 下 fail-closed）：优先复用调用方
# 已有的 ARTEX_PG_DSN（与 precommit 全量测试同一端点），绝不硬编码单一主机或从
# secrets 派生；缺 DSN 时 fail-closed，--quick 场景由 precommit-test.sh 显式跳过。
if [ -z "${ARTEX_PG_DSN:-}" ]; then
  echo "❌ 未设置 ARTEX_PG_DSN：harness 契约门禁需要显式派生测试库 DSN（server/TestMain 会重建 artex_test_server）。" >&2
  echo "   请设置 ARTEX_PG_DSN=<派生库 DSN>（如通过 PRECOMMIT_PG_DSN / ARTEX_PG_DSN）后重跑；" >&2
  echo "   本脚本拒绝硬编码 172.20.0.2 等单一主机，也拒绝静默跳过安全金标准。" >&2
  exit 1
fi

"$GO_BIN" test ./server -run '^TestCapabilityContract' -count=1 -timeout 5m
