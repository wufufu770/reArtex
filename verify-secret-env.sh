#!/bin/sh
# 断言应用进程树的环境块里没有非空的平台秘密。
#
# 为什么要有这道门：平台凭据一旦进了环境块，同 UID 的 agent 子进程一条
# `cat /proc/*/environ` 就能读走（os.Unsetenv 改不动内核保存的 exec 期环境块）。
# 现状是「启动时自检 + 人工核对」—— 一次性的结论没有门守着，下一次有人把
# 密钥改成 env 注入就悄悄回归。本脚本把那条结论固化成可执行的断言。
#
# 用法：verify-secret-env.sh [pid]     默认 1（容器里的 pid 1）
#
# 判定（三态，fail-closed）：
#   0 = 进程树内每个进程的 environ 都【真读到了】，且没有带值的平台秘密
#   1 = 读到了泄露（LEAK）
#   2 = 有 environ 读不到 / 进程树枚举不出来（UNVERIFIED）——读不到不等于没有泄露
#
# 0.18.10 起：读不到不再当「干净」。此前用 `[ -r /proc/$pid/environ ]` 决定要不要
# 检查，但 /proc/<pid>/environ 的 open 还要过内核的 ptrace_may_access（cap_drop:
# SYS_PTRACE、seccomp、跨 UID 都会让它失败），`[ -r ]` 只看权限位 —— 实测本机
# `[ -r ]` 为真而 open 报 Permission denied ⇒ 读不到时循环体整个被跳过、leak 恒 0，
# 脚本照样打印 OK（假绿）。现在改为真正尝试打开：打不开就记 UNVERIFIED 并以 2 退出。
#
# 0.18.14 起：读【应用进程自身】的 environ 需要 CAP_SYS_PTRACE —— 普通
# `docker exec` 读不到（实测 exit 2），门必须用 `docker exec --privileged`
# 调用才能真正实读；否则按设计记 UNVERIFIED（fail-closed，不打 OK）。
set -u

# 平台自身的凭据键。空值不算泄露（键在但没值，读走也没有秘密）。
SECRET_KEYS="ARTEX_PG_DSN ARTEX_PG_ADMIN_DSN ANTHROPIC_API_KEY OPENAI_API_KEY"

leak=0
unverified=0
checked=0

# scan_env 实读一个进程的 environ 并查带值的平台秘密。
scan_env() {
  pid="$1"
  env_file="/proc/$pid/environ"
  # 真正尝试打开：-r 只看权限位，ptrace_may_access 的拒绝只有 open 才知道。
  if ! ( : < "$env_file" ) 2>/dev/null; then
    echo "UNVERIFIED: /proc/$pid/environ 读不到（权限/cap/seccomp 限制）——读不到不等于没有泄露" >&2
    unverified=1
    return
  fi
  checked=$((checked + 1))
  for key in $SECRET_KEYS; do
    # 取该键的值长度：非 0 即视为带值
    n=$(tr '\0' '\n' < "$env_file" 2>/dev/null | grep "^${key}=" | head -n 1 | sed "s/^${key}=//" | wc -c)
    if [ "$n" -gt 1 ]; then
      echo "LEAK: pid=$pid 的环境块里 $key 仍带值" >&2
      leak=1
    fi
  done
}

# walk 遍历一个进程及其所有后代。root=1 表示调用方指定的目标 pid（不存在即失败）；
# 后代在遍历途中退出属正常竞态，记 SKIP 不判失败（它已不在进程树里）。
walk() {
  pid="$1"
  root="${2:-0}"
  if [ ! -d "/proc/$pid" ]; then
    if [ "$root" = 1 ]; then
      echo "UNVERIFIED: 目标 pid $pid 不存在" >&2
      unverified=1
    else
      echo "SKIP: pid $pid 在遍历途中已退出" >&2
    fi
    return
  fi
  scan_env "$pid"
  children_file="/proc/$pid/task/$pid/children"
  if [ ! -e "$children_file" ] || ! ( : < "$children_file" ) 2>/dev/null; then
    echo "UNVERIFIED: 读不到 $children_file —— 无法确认进程树覆盖范围" >&2
    unverified=1
    return
  fi
  for child in $(cat "$children_file" 2>/dev/null); do
    walk "$child" 0
  done
}

walk "${1:-1}" 1

if [ "$leak" -ne 0 ]; then
  echo "FAIL: 应用进程树的环境块内仍有平台秘密" >&2
  exit 1
fi
if [ "$unverified" -ne 0 ] || [ "$checked" -eq 0 ]; then
  echo "FAIL: 未能完整验证进程树的环境块（读不到 environ 或无法枚举子进程）——不打印 OK" >&2
  exit 2
fi

echo "OK: 应用进程树的环境块内无非空平台秘密（已实读 $checked 个进程）"
exit 0
