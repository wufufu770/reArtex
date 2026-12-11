#!/bin/sh
# 生成 JWT 签名密钥文件（默认 secrets/jwt.key），供 compose 挂到容器内 /app/jwt.key。
#
# 为什么需要它：artex 首次启动会在 keyDir（容器内 /app，即**镜像层**）生成
# /app/jwt.key。镜像层不持久 —— 每次重建容器（换版本、docker compose up
# --force-recreate、宿主机重启后重新拉起）都会生成一把新密钥，所有已登录端
# 全部掉线，7 天有效期的令牌也一并作废。
#
# 为什么不改用 ARTEX_KEY_DIR 把密钥挪到别处：pathguard 把 /app/jwt.key 写死
# 在平台秘密清单里，并且按**真实路径**判定（agent 的文件工具一律 deny）。把密钥
# 换到别的目录，等于让那条拦截规则失效 —— 除非同步改 pathguard，而那是 Tier-0
# 硬锁、需走 A-16 例外流程。所以持久化的正确做法是：**保持原路径，把宿主机
# 生成的文件挂上去**。
#
# 挂载是只读的（:ro）：容器内谁也改不了这把密钥，应用读得到就够用。
#
# 幂等：已存在且长度够就跳过。重新生成等于让所有登录态失效，别手滑。
#
# 用法：./init-jwt-key.sh
#       ARTEX_JWT_KEY_FILE=/path/to/jwt.key ./init-jwt-key.sh   # 与 compose 变量同名
set -eu

cd "$(dirname "$0")"

OUT="${ARTEX_JWT_KEY_FILE:-./secrets/jwt.key}"
MIN_LEN=32

mkdir -p "$(dirname "$OUT")"
umask 077

if [ -f "$OUT" ]; then
  # 已存在：只校验长度够不够，不重写（重写 = 全员掉线）。
  n=$(tr -d ' \t\r\n' < "$OUT" | wc -c)
  if [ "$n" -ge "$MIN_LEN" ]; then
    echo "已存在 $OUT（长度 $n ≥ $MIN_LEN），保持不变。"
    exit 0
  fi
  echo "$OUT 存在但去空白后只有 $n 字符（需 ≥ $MIN_LEN）—— 请人工确认后删除再重跑。" >&2
  exit 1
fi

if [ -e "$OUT" ]; then
  echo "$OUT 已存在但不是普通文件（是目录？）。compose 的单文件挂载要求它是普通文件。" >&2
  exit 1
fi

# 64 个十六进制字符 = 32 字节熵，满足应用「去空白后 ≥ 32 字符」的判定。
key=$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')
[ "${#key}" -ge "$MIN_LEN" ] || { echo "生成密钥失败" >&2; exit 1; }
printf '%s' "$key" > "$OUT"
chmod 600 "$OUT"
echo "已生成 $OUT（0600，值不在此显示）。"
