#!/usr/bin/env bash
# ⚠⚠ 已废弃 / 破坏性警告（0.18.335，Step 3 二轮 D-P2-5）⚠⚠
# third_party/norma/ 现为随仓库分发的 230 个受 Tier-0 保护的跟踪文件（go.mod
# replace 直接指向它，含领先模块缓存 v0.4.4 的字段与既有补丁）；.github/workflows/ci.yml
# 已移除本脚本步骤并明确其有害。本脚本会 `rm -rf third_party/norma` 再从 go.mod
# 指定版本重新生成并打补丁，将抹掉入库树里的修复、打回编译失败。
# 默认拒绝执行；仅在显式 FORCE_NORMA_REBUILD=1 时才允许（自担破坏 Tier-0 跟踪文件后果）。
# 保留本脚本只为不破坏外部引用，正常构建/测试绝不需要运行它。
#
# ── 以下为历史背景（重建路径，现已废弃）────────────────────────────────────
# 把 norma 从只读的 Go 模块缓存复制到 third_party/norma，并应用仓库里的降权补丁。
#
# 为什么要这一步：norma 是上游依赖，模块缓存里的 v0.4.4 是只读共享的，不能直接改；
# 而 agent 工具子进程降权这件事必须落在 norma 内部（bash / 交互式 shell / 后台
# task / ripgrep / MCP stdio server 五处 spawn 点）。做法是把上游原版复制出来，
# 打上仓库里可评审的补丁 patches/norma-privilege-drop.patch，再用 go.mod 的
# replace 指向这份本地树。
#
# 幂等（仅强制重建时）：每次都从模块缓存重新复制后再打补丁，所以重复跑结果一致。
# 失败即报错：补丁打不上就非零退出，绝不留下半打的状态。

set -euo pipefail

if [ "${FORCE_NORMA_REBUILD:-}" != "1" ]; then
  cat >&2 <<'EOF'
⛔ scripts/prepare-norma.sh 已废弃并默认拒绝执行（0.18.335，D-P2-5）：
   third_party/norma/ 是 230 个受 Tier-0 保护的跟踪文件，go.mod replace 直接指向它；
   本脚本会 rm -rf third_party/norma 并从 go.mod 版本重新生成，抹掉入库树的修复与补丁。
   CI 已移除该步骤并明确其有害；正常构建/测试无需运行本脚本。
   确需强制重建（自担破坏 Tier-0 跟踪文件的后果）请显式设置 FORCE_NORMA_REBUILD=1。
EOF
  exit 1
fi

SCRIPT_DIR=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
ROOT=$(cd -- "$SCRIPT_DIR/.." && pwd)
cd "$ROOT"

MODULE_PATH="github.com/Autumn-27/norma"
TARGET_DIR="third_party/norma"
# 补丁集合：patches/ 下所有 norma-*.patch，按文件名排序依次应用。
#
# 为什么支持多个（历史口径，仅 FORCE_NORMA_REBUILD=1 强制重建时适用）：早期
# third_party/norma 是从模块缓存重新生成的 gitignore 生成物 ⇒ 任何对它的改动都必须
# 以**可评审的补丁**形式落在仓库里，否则会被下一次生成悄悄冲掉。当时只支持一个补丁，
# 于是每加一处改动就只能改脚本或手改生成目录 —— 两者都会在重新生成时丢失。
# 现行口径：third_party/norma 已入库并受 Tier-0 保护，不再重新生成。
#
# 顺序即依赖顺序：靠后的补丁可以假定靠前的已应用。
PATCH_GLOB="patches/norma-*.patch"

fail() {
	printf 'prepare-norma: %s\n' "$*" >&2
	exit 1
}

[ -f go.mod ] || fail "当前目录不是 Go 模块根目录（找不到 go.mod）"
PATCHES=()
while IFS= read -r p; do
	[ -n "$p" ] && PATCHES+=("$p")
done < <(ls -1 "$ROOT"/$PATCH_GLOB 2>/dev/null | sort)
[ "${#PATCHES[@]}" -gt 0 ] || fail "找不到任何补丁（$PATCH_GLOB）"

# 版本以 go.mod 的 require 行为准（replace 指向本地目录，模块缓存里的原版才是补丁目标）。
VERSION="${NORMA_VERSION:-}"
if [ -z "$VERSION" ]; then
	VERSION=$(sed -n "s|^[[:space:]]*${MODULE_PATH//./\\.}[[:space:]]\{1,\}\(v[^[:space:]]\{1,\}\).*$|\1|p" go.mod | head -n 1)
fi
[ -n "$VERSION" ] || fail "无法从 go.mod 解析 ${MODULE_PATH} 的版本（可用 NORMA_VERSION=... 指定）"

GOMODCACHE="$(go env GOMODCACHE)"
[ -n "$GOMODCACHE" ] || fail "go env GOMODCACHE 返回空"

# 模块缓存目录名把大写字母编码成 !小写（github.com/Autumn-27 → github.com/!autumn-27）。
escaped_path=$(printf '%s' "$MODULE_PATH" | awk '{
	s = ""
	for (i = 1; i <= length($0); i++) {
		c = substr($0, i, 1)
		if (c ~ /[A-Z]/) s = s "!" tolower(c); else s = s c
	}
	print s
}')
SRC_DIR="$GOMODCACHE/$escaped_path@$VERSION"
if [ ! -d "$SRC_DIR" ]; then
	# 模块缓存里没有就自己取。注意这里必须带显式版本：go.mod 的 replace 指向
	# ./third_party/norma，而那个目录此刻还不存在 ⇒ 不带版本的模块解析会先撞上
	# 「replacement directory does not exist」。带显式版本的下载按上游原版取，不受
	# replace 影响（CI 的干净环境里缓存是空的，这一步是必需的）。
	printf 'prepare-norma: 模块缓存里没有 %s@%s，正在下载…\n' "$MODULE_PATH" "$VERSION" >&2
	go mod download "${MODULE_PATH}@${VERSION}" >&2 || fail "下载 ${MODULE_PATH}@${VERSION} 失败"
fi
[ -d "$SRC_DIR" ] || fail "模块缓存里仍然没有 ${MODULE_PATH}@${VERSION}（期望目录：$SRC_DIR）"

# 从原版重新复制：补丁永远是打在干净的一份上，避免上一次留下的半成品。
rm -rf "$TARGET_DIR"
mkdir -p "$(dirname "$TARGET_DIR")"
cp -a "$SRC_DIR" "$TARGET_DIR"
chmod -R u+w "$TARGET_DIR"

apply_patch() {
	# $1 = 补丁绝对路径
	local patch_abs="$1"
	# git apply 在仓库子目录里会把补丁路径当成相对「仓库根目录」的路径，命中不到就
	# 静默跳过（退出码仍是 0）。所以统一从仓库根目录跑，并用 --directory 指到目标树。
	if command -v git >/dev/null 2>&1; then
		if git apply --check -p1 --directory="$TARGET_DIR" "$patch_abs" >/dev/null 2>&1; then
			git apply -p1 --directory="$TARGET_DIR" "$patch_abs"
			return $?
		fi
	fi
	# 兜底：patch 只认当前目录，没有 git 的仓库语义。
	if command -v patch >/dev/null 2>&1; then
		if (cd "$TARGET_DIR" && patch -p1 --dry-run --forward < "$patch_abs") >/dev/null 2>&1; then
			(cd "$TARGET_DIR" && patch -p1 --forward < "$patch_abs" >/dev/null)
			return $?
		fi
	fi
	return 1
}

for p in "${PATCHES[@]}"; do
	rel="${p#"$ROOT"/}"
	if ! apply_patch "$p"; then
		rm -rf "$TARGET_DIR"
		cp -a "$SRC_DIR" "$TARGET_DIR"
		chmod -R u+w "$TARGET_DIR"
		fail "补丁 $rel 没有干净地应用到 ${MODULE_PATH}@${VERSION}；已把 $TARGET_DIR 还原成未打补丁的原版"
	fi
	printf 'prepare-norma: 已应用补丁 %s\n' "$rel" >&2
done

# 补丁确实落到树上的标志：降权 helper 在，五处 spawn 点都接上了它。
[ -f "$TARGET_DIR/tool/privdrop/privdrop.go" ] || fail "补丁应用后仍缺 tool/privdrop/privdrop.go，补丁内容不对？"
for site in tool/bash.go tool/shell_session.go tool/task.go tool/ripgrep.go mcp/stdio.go; do
	grep -q 'privdrop.ProcAttr()' "$TARGET_DIR/$site" || fail "补丁应用后 $site 里没有 privdrop.ProcAttr()，补丁内容不对？"
done

printf 'prepare-norma: %s@%s 已就位 → %s（已应用补丁：%s）\n' "$MODULE_PATH" "$VERSION" "$TARGET_DIR" "${PATCHES[*]#$ROOT/}"
