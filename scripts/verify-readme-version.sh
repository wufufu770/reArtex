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
#
# 0.18.10 追加：.env.example 的 ARTEX_TAG 必须与 VERSION 一致（compose 自 0.18.10 起
# 必填、不给 latest 默认值，新部署照抄 .env.example —— 它漂了就是「新人装到旧镜像」）。
# 只在【不带参数】的仓库实跑里生效；带显式路径的探针腿（CI 用临时 README/VERSION）
# 不碰 .env.example，保持原有语义。
#
# 0.18.77 追加：README 自身的 ARTEX_TAG= 安装示例行也必须存在且与 VERSION 一致。
# 来由：0.18.70 那次换版只改了当前版本锚、当前能力说明与 .env.example，README 的
# ARTEX_TAG= 示例行（现 :437）留在旧版本，本脚本仍 exit 0 漏检。
# 同样只在【不带参数】的仓库实跑里生效（与 .env.example 腿同一判定 [ "$#" -eq 0 ]）；
# 带显式路径的探针腿（CI 用临时 README/VERSION）不碰 README 的 ARTEX_TAG 示例，
# 保持原有语义，不改变探针腿的失败原因。
set -eu

readme="${1:-README.md}"
version_file="${2:-VERSION}"
env_example="${3:-}"
if [ -z "$env_example" ] && [ "$#" -eq 0 ]; then
	env_example=".env.example"
fi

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

# .env.example 的 ARTEX_TAG 钉死校验（仅仓库实跑，见文件头说明）。
if [ -n "$env_example" ]; then
	if [ ! -r "$env_example" ]; then
		echo "读不到 .env.example：$env_example" >&2
		exit 2
	fi
	tag="$(grep -E '^ARTEX_TAG=' "$env_example" | head -1 | sed 's/^ARTEX_TAG=//' | tr -d ' \t\r\n' || true)"
	tag="${tag#v}"
	if [ -z "$tag" ]; then
		echo "$env_example 里没有非空的 ARTEX_TAG= —— 新部署照抄它会拿到空 tag（compose 必填，直接报错）" >&2
		exit 1
	fi
	if [ "$tag" != "$want" ]; then
		echo "$env_example 的 ARTEX_TAG=$tag 与 VERSION=$want 不一致——新用户照抄会装到旧镜像" >&2
		exit 1
	fi
fi

# README 自身的 ARTEX_TAG= 安装示例校验（仅无参仓库实跑，见文件头说明）。
if [ "$#" -eq 0 ]; then
	readme_tag="$(grep -E '^ARTEX_TAG=' "$readme" | head -1 | sed 's/^ARTEX_TAG=//' | tr -d ' \t\r\n' || true)"
	readme_tag="${readme_tag#v}"
	if [ -z "$readme_tag" ]; then
		echo "README 里没有非空的 ARTEX_TAG= 安装示例——文档结构漂移，人工核对" >&2
		exit 1
	fi
	if [ "$readme_tag" != "$want" ]; then
		echo "README 的 ARTEX_TAG=$readme_tag 与 VERSION=$want 不一致——新用户照抄会装到旧镜像" >&2
		exit 1
	fi
	# README 当前能力说明的版本号（README 三处定点之一；仅无参仓库实跑）。
	capability_tag="$(grep -oE '和 `v[0-9]+\.[0-9]+\.[0-9]+` 发布说明' "$readme" | head -1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' || true)"
	if [ -z "$capability_tag" ]; then
		echo "README 里找不到「和 \`vX.Y.Z\` 发布说明」能力说明锚——文档结构漂移，人工核对" >&2
		exit 1
	fi
	if [ "$capability_tag" != "$want" ]; then
		echo "README 当前能力说明的版本 $capability_tag 与 VERSION=$want 不一致——请同步更新该处" >&2
		exit 1
	fi
	# CHANGELOG 首条版本与 VERSION 一致性（四件套的第四腿；仅无参仓库实跑）。
	# 文件缺失/不可读同样 fail-closed（与 README/VERSION/.env.example 同口径），
	# 不得让第四腿因文件丢失而静默消失。
	if [ ! -r "CHANGELOG.md" ]; then
		echo "读不到 CHANGELOG.md：版本链第四腿无法校验" >&2
		exit 2
	fi
	changelog_head="$(grep -m1 -oE '^## v?[0-9]+\.[0-9]+\.[0-9]+' CHANGELOG.md | head -1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+' || true)"
	if [ -z "$changelog_head" ]; then
		echo "CHANGELOG.md 找不到首条「## X.Y.Z」版本条目——文档结构漂移，人工核对" >&2
		exit 1
	fi
	if [ "$changelog_head" != "$want" ]; then
		echo "CHANGELOG.md 首条版本 $changelog_head 与 VERSION=$want 不一致——请同步更新 CHANGELOG 首条" >&2
		exit 1
	fi
	# 第五腿：RELEASE_NOTES.md 累积跨度锚（release.yml 以它作 Release 正文）。
	if [ ! -r "RELEASE_NOTES.md" ]; then
		echo "读不到 RELEASE_NOTES.md：版本链第五腿无法校验" >&2
		exit 2
	fi
	notes_head="$(grep -m1 -oE '0\.15\.96 → [0-9]+\.[0-9]+\.[0-9]+' RELEASE_NOTES.md | head -1 | sed 's/^0\.15\.96 → //' || true)"
	if [ -z "$notes_head" ]; then
		echo "RELEASE_NOTES.md 找不到「0.15.96 → X.Y.Z」累积跨度锚——文档结构漂移，人工核对" >&2
		exit 1
	fi
	if [ "$notes_head" != "$want" ]; then
		echo "RELEASE_NOTES.md 累积跨度 $notes_head 与 VERSION=$want 不一致——请同步更新发版正文" >&2
		exit 1
	fi
fi

exit 0
