#!/bin/sh
# P2-12 / P2-13 静态门禁：禁止新增裸 json.NewDecoder(r.Body).Decode，
# 并限制 500/502 直拼 err.Error() 的存量规模（统一由 writeErr 出口脱敏）。
# 卡6：第二段由单行 grep 扩为起始行后 4 行窗口检测，覆盖
#   writeErr(w, 500,
#     err.Error())
# 这类跨行写法；保守窗口只会多检不会漏放行，基线 720 不放宽。
set -eu
cd "$(dirname "$0")/.."

bare=$(grep -rn 'json\.NewDecoder(r\.Body)' server --include='*.go' | grep -v '_test.go' | grep -vE ':[0-9]+:[[:space:]]*//' | wc -l | tr -d ' ')
if [ "$bare" -ne 0 ]; then
  echo "禁止新增/残留裸 json.NewDecoder(r.Body).Decode（应统一走 decode/decodeMax）：$bare 处" >&2
  grep -rn 'json\.NewDecoder(r\.Body)' server --include='*.go' | grep -v '_test.go' | grep -vE ':[0-9]+:[[:space:]]*//' >&2
  exit 1
fi

raw=$(python3 - <<'PY'
import glob
import re

start = re.compile(r'writeErr\(w,\s*(?:500|502|http\.StatusInternalServerError|http\.StatusBadGateway)')
total = 0
for path in sorted(glob.glob('server/**/*.go', recursive=True)):
    if path.endswith('_test.go'):
        continue
    with open(path, encoding='utf-8', errors='replace') as f:
        lines = f.read().splitlines()
    for i, line in enumerate(lines):
        if start.search(line) and 'err.Error()' in '\n'.join(lines[i:i + 4]):
            total += 1
print(total)
PY
)
baseline=720
if [ "$raw" -gt "$baseline" ]; then
  echo "500/502 直拼 err.Error() 增长（基线 $baseline，现 $raw）；请走 writeSourceErr / 固定文案" >&2
  exit 1
fi
echo "handler hygiene ok：裸 Decode=0，500/502 err.Error()=$raw（≤$baseline，writeErr 出口统一脱敏，含跨行写法）"
