#!/usr/bin/env bash
# e2e 冒烟（0.14.9 批次八 H1）：起服务 → 等 health → 全部静态路由 HTTP 200
# → 关键页含平台标识 → 停服务。本地与 CI（go-test job 已带 PG service）两用。
#
#   ./scripts/e2e_smoke.sh <二进制路径> [端口]
#
# 依赖：PostgreSQL 可达（ARTEX_PG_DSN 或本机 5433/5432 默认形态）。

set -euo pipefail
cd "$(dirname "$0")/.."

BIN="${1:?用法: e2e_smoke.sh <二进制路径> [端口]}"
PORT="${2:-8791}"
BASE="http://127.0.0.1:${PORT}"

TMP=$(mktemp -d)
# SRV 在后台启动赋值前不能 kill "${SRV:-0}"：0 是进程组，等价于 kill 0 自杀整个进程组。
# 因此只在 SRV 已赋值（非空）时清理该子进程。
SRV=""
cleanup() {
  if [ -n "$SRV" ]; then kill "$SRV" 2>/dev/null || true; SRV=""; fi
  if [ -n "$TMP" ]; then rm -rf "$TMP"; TMP=""; fi
}
# INT/TERM 也必须清理后台服务与 $TMP（C-P2-15）；统一走 EXIT 清理，退出码保持 0/1，
# 信号中断按惯例 130/143。
trap 'cleanup; exit 130' INT
trap 'cleanup; exit 143' TERM
trap cleanup EXIT

export ARTEX_DATA_DIR="$TMP/data"
export ARTEX_ADDR="127.0.0.1:${PORT}"
# DSN 由调用方供给（CI：service 容器；本地：既有环境）。

echo "── 起服务：$BIN (:$PORT)"
"$BIN" -addr "127.0.0.1:${PORT}" > "$TMP/server.log" 2>&1 &
SRV=$!

for i in $(seq 1 40); do
  if curl -sf -m 2 "$BASE/api/health" > "$TMP/health.json" 2>/dev/null; then break; fi
  sleep 1
done
if ! curl -sf -m 2 "$BASE/api/health" > /dev/null 2>&1; then
  echo "✗ 服务未在 40s 内就绪"; tail -20 "$TMP/server.log"; exit 1
fi
echo "   health OK: $(cat "$TMP/health.json")"

echo "── 全部页面 HTTP 冒烟"
# 与 web/src/app/**/page.tsx 及 (auth)/login|setup 实时对齐（已删的 /task-hall* 移除，
# 补齐 PA/委派/MITM/CVE/监控等现有页面；别名链在下方单独断言）。
ROUTES=(
  / /login /setup /dashboard /chat /control-center /legacy /idscan /llm/new
  /mcp /mitm /mitm/webfuzz /nuclei /worklink
  /function/tasks /function/tasks/detail /function/findings /function/findings/detail
  /function/traffic /function/commands /function/llm-records /function/assets
  /function/business-graph /function/business-graph/diffs /function/miniprogram
  /function/sync /function/workspace /function/peak-search /function/pianfeng
  /function/cve-feed /function/delegations /function/monitor /function/objectives
  /function/personal /function/projects
  /strategies /strategies/assembled /strategies/detail /strategies/pin-queue /strategies/proposals
  /sod /sod/chain /sod/circuit /sod/review-queue /sod/screen
  /system/llm /system/agents /system/agents/detail /system/mcp /system/skills
  /system/tools /system/notify /system/intercept /system/intercept/assets
  /system/intercept/approvals /system/logs /system/reports /system/settings
  /system/memory /system/self-evolve /system/devices /system/recon
)
FAIL=0
for p in "${ROUTES[@]}"; do
  code=$(curl -s -m 5 -o /dev/null -w "%{http_code}" "$BASE$p")
  if [ "$code" != "200" ]; then
    echo "   ✗ $p → $code"; FAIL=1
  fi
done
if [ "$FAIL" = "0" ]; then echo "   ${#ROUTES[@]} 页全部 200 ✓"; fi

echo "── 关键内容检查"
# 登录页正文必须含平台标识（此前对 $TMP/data 目录做的 grep -q ... || true 是
# 恒被吞掉的无操作检查，已移除，只保留下面对真实响应的断言）。
BODY=$(curl -s -m 5 "$BASE/login")
echo "$BODY" | grep -q "ARTEX" || { echo "   ✗ 登录页缺平台标识"; FAIL=1; }
# 尾斜杠与 legacy 兼容链（0.15.1 语义：pianfeng 真页面 200（无斜杠/尾斜杠同内容），
# legacy 链头 edge-exploration 308 → pianfeng；与 server/webui_serve_test.go 矩阵同口径）
CODE_TRAIL=$(curl -s -m 5 -o /dev/null -w "%{http_code}" "$BASE/function/business-graph/")
[ "$CODE_TRAIL" = "200" ] || { echo "   ✗ 尾斜杠应 200 serve，got $CODE_TRAIL"; FAIL=1; }
CODE_PIANFENG=$(curl -s -m 5 -o /dev/null -w "%{http_code}" "$BASE/function/pianfeng")
[ "$CODE_PIANFENG" = "200" ] || { echo "   ✗ pianfeng 无斜杠应 200（0.15.1 真页面），got $CODE_PIANFENG"; FAIL=1; }
CODE_LEGACY=$(curl -s -m 5 -o /dev/null -w "%{http_code}" "$BASE/function/edge-exploration")
[ "$CODE_LEGACY" = "308" ] || { echo "   ✗ legacy 链头应 308 → pianfeng，got $CODE_LEGACY"; FAIL=1; }

[ "$FAIL" = "0" ] && echo "✅ e2e 冒烟通过" || { echo "✗ e2e 冒烟失败"; exit 1; }
