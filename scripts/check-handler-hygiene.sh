#!/bin/sh
# P2-12 / P2-13 静态门禁：禁止新增裸 json.NewDecoder(r.Body).Decode，
# 并限制 500/502 直拼 err.Error() 的存量规模（统一由 writeErr 出口脱敏）。
set -eu
cd "$(dirname "$0")/.."

bare=$(grep -rn 'json\.NewDecoder(r\.Body)' server --include='*.go' | grep -v '_test.go' | grep -vE ':[0-9]+:[[:space:]]*//' | wc -l | tr -d ' ')
if [ "$bare" -ne 0 ]; then
  echo "禁止新增/残留裸 json.NewDecoder(r.Body).Decode（应统一走 decode/decodeMax）：$bare 处" >&2
  grep -rn 'json\.NewDecoder(r\.Body)' server --include='*.go' | grep -v '_test.go' | grep -vE ':[0-9]+:[[:space:]]*//' >&2
  exit 1
fi

raw=$(grep -rn 'writeErr(w, \(500\|502\|http\.StatusInternalServerError\|http\.StatusBadGateway\)' server --include='*.go' | grep -v '_test.go' | grep -c 'err\.Error()' || true)
baseline=720
if [ "$raw" -gt "$baseline" ]; then
  echo "500/502 直拼 err.Error() 增长（基线 $baseline，现 $raw）；请走 writeSourceErr / 固定文案" >&2
  exit 1
fi
echo "handler hygiene ok：裸 Decode=0，500/502 err.Error()=$raw（≤$baseline，writeErr 出口统一脱敏）"
