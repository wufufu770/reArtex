#!/bin/sh
# 校验 README 的「当前版本」与仓库根目录 VERSION 文件一致（M-01，0.15.244）。
#
# 卡面依据：README 安装示例/当前能力等处的版本号必须与实际版本一致，不再让
# 新用户装到旧版。verify-binary-version.sh 管「镜像里的二进制=本次构建」，
# 本脚本管「README 文案=仓库当前版本」——同一思路落到文档面。
#
# 用法：verify-readme-version.sh [README 路径] [VERSION 路径]
#   缺省 README.md 与 VERSION（仓库根）。
#
# 退出码：0=一致；1=不一致；2=用法/环境问题（校验没做成，同样算失败）。
set -eu

readme="${1:-README.md}"
version_file="${2:-VERSION}"

if [ ! -r "$readme" ]; then
	echo "读不到 README：$readme" >&2
	exit 2
fi
if [ ! -r "$version_file" ]; then
	echo "读不到 VERSION 文件：$version_file" >&2
	exit 2
fi

# VERSION 文件是裸版本（0.15.243）；README 写 tag 形态（v0.15.243）。
# 版本号前的 v 只是 tag 习惯，两边都去掉再比（与 verify-binary-version.sh 同规）。
want="$(tr -d ' \t\r\n' <"$version_file")"
want="${want#v}"
if [ -z "$want" ]; then
	echo "VERSION 文件是空的：$version_file" >&2
	exit 2
fi

# README 的版本声明统一写成 > **当前版本：`vX.Y.Z`** —— 只认这个锚（现在有，
# 以后漂了就该让门红掉，逼着把锚补回来；脚本不猜第二处，不静默放行）。
got="$(grep -oE '当前版本：`v[0-9]+\.[0-9]+\.[0-9]+`' "$readme" | head -1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' || true)"
if [ -z "$got" ]; then
	echo "README 里找不到「当前版本：\`vX.Y.Z\`」锚——文档结构漂移，人工核对" >&2
	exit 1
fi

if [ "$got" != "$want" ]; then
	echo "README 版本与 VERSION 不一致：README=$got VERSION=$want" >&2
	echo "发版时请同步更新 README（当前版本行与安装示例 ARTEX_TAG），或见 Releases 页最新 tag。" >&2
	exit 1
fi

exit 0
