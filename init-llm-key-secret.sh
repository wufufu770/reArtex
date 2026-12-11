#!/bin/sh
# 生成 docker secret 文件（LLM API Key）。
#
# 为什么不用 environment 变量供给：容器配置面（docker inspect）会原样列出
# environment 的值，密钥就在里面；更关键的是进程环境块是内核保存的 exec 期
# 副本，os.Unsetenv 改不动它 —— 同 UID 的 agent 子进程一条
# `cat /proc/*/environ` 就能读走。镜像自带的 verify-secret-env.sh 与
# config.CheckSecretEnv 判的就是这一块，用 env 注入必然被判泄露。
# secret 以文件挂载（/run/secrets/…），既不进容器配置面也不进环境块。
#
# 密钥来源仍是 .env（本地私有、不进版本库）。本脚本把 .env 里的两项写进
# secrets/anthropic_api_key 与 secrets/openai_api_key，权限 0600；该目录已被
# .gitignore 排除。
#
# 空值是合法形态：写出一个空文件即可（应用读到的就是「没有 env 来源的 key」），
# 之后在 Web UI 里配 LLM。**compose 要求 secret 文件存在** —— 缺文件会让
# `docker compose up` 直接失败，所以本脚本的职责之一就是把空文件建出来。
#
# 用法：./init-llm-key-secret.sh
set -eu

cd "$(dirname "$0")"

# 读 .env（不 source：避免执行其中的任意语句）
getenv() {
  key="$1"
  [ -f .env ] || return 1
  sed -n "s/^${key}=//p" .env | tail -n 1 | sed 's/^"//; s/"$//'
}

mkdir -p secrets
umask 077

write_secret() {
  name="$1"
  case "$2" in
    ANTHROPIC_API_KEY) value="${ANTHROPIC_API_KEY:-$(getenv ANTHROPIC_API_KEY || true)}" ;;
    OPENAI_API_KEY) value="${OPENAI_API_KEY:-$(getenv OPENAI_API_KEY || true)}" ;;
    *) echo "未知的环境变量键：$2" >&2; exit 1 ;;
  esac
  printf '%s' "$value" > "secrets/$name"
  chmod 600 "secrets/$name"
  if [ -n "$value" ]; then
    echo "已生成 secrets/$name（0600，值不在此显示）。"
  else
    echo "已生成 secrets/$name（空文件：未配置 $2，可稍后在 Web UI 配置）。"
  fi
}

write_secret anthropic_api_key ANTHROPIC_API_KEY
write_secret openai_api_key OPENAI_API_KEY
