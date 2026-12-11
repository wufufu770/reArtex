#!/bin/sh
# 生成平台主密钥文件（默认 secrets/master_key），供容器挂载并经
# ARTEX_MASTER_KEY_FILE 交给平台。
#
# 作用：配置后平台把库内敏感列改成加密落盘（llm_profiles 的 API Key、
# recon_sources 凭据、miniprogram_tokens），审计链的逐行 HMAC 也由它派生
# （DeriveAuditKey）。未配置时平台照常工作，只是明文落库并告警 —— 所以这是
# 加固项，不是起不来的必要条件。
#
# 位置要求：必须在数据目录之外（数据目录是 agent 的工作区根，密钥放进去等于
# 把钥匙挂在门把手上）。server 启动时会校验（config.MasterKeyOutsideDir），
# 放进 data/ 直接拒绝启动。secrets/ 在仓库根，满足该要求。
#
# ⚠ 不可逆：已存在就跳过。**换一把主密钥 = 库里已加密的列全部解不开**
# （平台没有用旧密钥重加密的路径），只能连同库一起回滚到换密钥之前的状态。
# 因此备份必须把主密钥与库成对保存（scripts/backup.sh 已按此处理）。
#
# 用法：./init-master-key.sh
#       ARTEX_MASTER_KEY_FILE=/path/to/master_key ./init-master-key.sh
set -eu

cd "$(dirname "$0")"

OUT="${ARTEX_MASTER_KEY_FILE:-./secrets/master_key}"
MIN_LEN=64

mkdir -p "$(dirname "$OUT")"
umask 077

if [ -f "$OUT" ]; then
  n=$(tr -d ' \t\r\n' < "$OUT" | wc -c)
  echo "已存在 $OUT（长度 $n），保持不变。"
  exit 0
fi

if [ -e "$OUT" ]; then
  echo "$OUT 已存在但不是普通文件（是目录？）。" >&2
  exit 1
fi

# 32 字节 → 64 个十六进制字符：config.MasterKey 按 hex 或 base64 解析，
# 长度必须是 32 字节。
key=$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')
[ "${#key}" -eq "$MIN_LEN" ] || { echo "生成主密钥失败（长度 ${#key} ≠ $MIN_LEN）" >&2; exit 1; }
printf '%s' "$key" > "$OUT"
chmod 600 "$OUT"
echo "已生成 $OUT（0600，32 字节 hex，值不在此显示）。"
