#!/usr/bin/env bash
# 本地提交前验证（0.14.9 批次八 H2）——开发纪律 §1「先运行验证，后提交」的
# 执行化：纪律从"记住"变成"./scripts/precommit-test.sh 一条命令"。
#
# 与 CI 同款口径：ARTEX_PG_DSN 走本地测试库（默认 127.0.0.1:5434，可用环境
# 变量覆盖）；任何一步失败即非零退出——不通过不提交。
#
# 用法：
#   ./scripts/precommit-test.sh            # 全量（含跨模型 harness 契约门禁，需 PG 派生库）
#   ./scripts/precommit-test.sh --quick    # 跳过 go 全量测试（快速语法面）；
#                                          # 未提供 ARTEX_PG_DSN/PRECOMMIT_PG_DSN 时
#                                          # 显式跳过契约门禁，不硬编码单一 PG 主机
# 全量模式的 PG 端点由 ARTEX_PG_DSN 优先指定，否则用 PRECOMMIT_PG_DSN
# （默认 127.0.0.1:5434），契约门禁与 go test ./... 共用同一端点。
#
# A-16（0.15.92）：本地也过 Tier-0 硬锁（与 CI 的 rsi-guard job 同款，先本地拦、
# 再 CI 拦）。确需修改 Tier-0 文件时用例外通道：
#   RSI_ALLOW_TIER0="改动理由" ./scripts/precommit-test.sh
# 理由必须写进本次提交的「Tier-0 例外理由：」行并逐字登记 docs/SECURITY-HARDENING.md
# 「Tier-0 例外登记」；CI 侧会逐条校验区间理由行与登记集合精确匹配。
set -euo pipefail
cd "$(dirname "$0")/.."

PG_DSN="${PRECOMMIT_PG_DSN:-postgres://artex:artex@127.0.0.1:5434/artex?sslmode=disable}"
GO_BIN="${GO:-go}"

echo "── [1/6] RSI 门禁：Tier-0 硬锁（强制）"
# --tier 2 = 仅锁 Tier-0（tier 是允许上限；0.15.93 修正 0.15.92 的 --tier 1——
# 那会把 Tier-2 常规开发面也判越层，本地门会拦下每一次正常提交）。
GUARD_ARGS=(--staged --enforce --tier 2)
if [ -n "${RSI_ALLOW_TIER0:-}" ]; then
  GUARD_ARGS+=(--allow-tier0 "$RSI_ALLOW_TIER0")
  echo "   （Tier-0 例外通道已启用：${RSI_ALLOW_TIER0}）"
fi
python3 scripts/rsi_guard.py "${GUARD_ARGS[@]}"
# 与 CI 的 rsi-guard job 同款：Tier-0 硬锁 D/R/C 绕过单测（12 条，纯 Python 不碰真实 git 历史）。
python3 -B scripts/rsi_guard_bypass_test.py

echo "── [2/6] go build ./..."
$GO_BIN build ./...

echo "── [3/6] go vet ./..."
$GO_BIN vet ./...

echo "── [3.6/6] handler hygiene 静态门禁（含负向探针）"
sh scripts/check-handler-hygiene.sh
PROBE_DIR="$(mktemp -d)"
trap 'rm -rf "$PROBE_DIR"' EXIT
mkdir -p "$PROBE_DIR/scripts" "$PROBE_DIR/server"
cp scripts/check-handler-hygiene.sh "$PROBE_DIR/scripts/"
printf 'package server\nfunc probe() { _ = json.NewDecoder(r.Body) }\n' > "$PROBE_DIR/server/probe_violation.go"
if sh "$PROBE_DIR/scripts/check-handler-hygiene.sh"; then
  echo "裸 Decode 违规竟被放行" >&2
  exit 1
fi
# 跨行写法探针：复制真实 server 目录再加 12 处跨行 err.Error() ⇒ 超过基线 720。
rm -rf "$PROBE_DIR/server"
cp -r server "$PROBE_DIR/server"
printf 'package server\n' > "$PROBE_DIR/server/probe_violation.go"
for i in $(seq 1 12); do
  printf 'func probe%d() {\n  writeErr(w, 500,\n    err.Error())\n}\n' "$i" >> "$PROBE_DIR/server/probe_violation.go"
done
if sh "$PROBE_DIR/scripts/check-handler-hygiene.sh"; then
  echo "跨行 500 err.Error() 违规竟被放行" >&2
  exit 1
fi
rm -rf "$PROBE_DIR"
trap - EXIT

echo "── [3.5/6] 跨模型 harness 契约门禁（D 组 4B/5C；零 LLM/无靶场；复用显式派生库 DSN）"
if [ "${1:-}" = "--quick" ] && [ -z "${ARTEX_PG_DSN:-}" ] && [ -z "${PRECOMMIT_PG_DSN:-}" ]; then
  echo "   （--quick：显式跳过契约门禁；未设置 ARTEX_PG_DSN/PRECOMMIT_PG_DSN，不硬编码单一 PG 主机；全量模式强制门禁）"
else
  ARTEX_PG_DSN="${ARTEX_PG_DSN:-$PG_DSN}" bash scripts/verify-harness-contract.sh
fi

echo "── [4/6] go test ./... （CI 同款；--quick 跳过）"
if [ "${1:-}" = "--quick" ]; then
  echo "   （--quick：跳过）"
else
  ARTEX_PG_DSN="${ARTEX_PG_DSN:-$PG_DSN}" $GO_BIN test ./... -timeout 30m
fi

echo "── [5/6] 前端 tsc + 回归护栏（12 项历史事故防线）"
(cd web && npx tsc --noEmit)
(cd web && npm run test:guards)

echo "── [6/6] 前端 biome（相对基线改动的文件，含未跟踪新文件；扩展名对齐 CI）"
# 与 ci.yml:140-150 同款扩展名集合，并纳入未 git add 的新文件（否则新增前端
# 文件或 .json/.css 改动会静默绕过本地 biome 门）。
CHANGED_LIST=$( { git diff --name-only --diff-filter=ACMRT HEAD -- web 2>/dev/null; git ls-files --others --exclude-standard -- web 2>/dev/null; } \
  | sed 's|^web/||' \
  | sort -u || true)
# 已删文件不传给 biome（--diff-filter=ACMRT + 逐文件存在性检查），并用数组传参
# 避免含空格路径被词分割（C-P2-12）。
CHANGED=()
while IFS= read -r f; do
  [ -n "$f" ] || continue
  case "$f" in
    *.ts|*.tsx|*.js|*.jsx|*.mjs|*.cjs|*.json|*.css) ;;
    *) continue ;;
  esac
  [ -f "web/$f" ] || continue
  CHANGED+=("$f")
done <<< "$CHANGED_LIST"
if [ "${#CHANGED[@]}" -gt 0 ]; then
  (cd web && npx biome check "${CHANGED[@]}")
else
  echo "   （无未提交的 web 改动，跳过）"
fi

echo "✅ precommit 全部通过。"
