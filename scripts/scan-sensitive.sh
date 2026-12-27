#!/bin/sh
# 敏感信息扫描闸 —— 本地 pre-push 钩子与 CI 的 secret-scan 门共用同一份规则。
#
# 为什么要有这道门：2026-10-26 ~ 11-02 期间，本机拓扑信息（内网网关地址、家目录
# 绝对路径、本地情报目录、本机计划路径）与私有工具的名字曾被推上公开仓库。当时的
# 钩子只扫「推送区间」（git diff 相对远端），看不见已经推上去的历史，也拦不住
# 「文件被改过但不在本次 diff 里」。现在这道门扫**整棵树 + 全部历史**，命中即失败。
#
# 用法：
#   scripts/scan-sensitive.sh all            # 所有 ref 的树 + 全部历史（CI 用）
#   scripts/scan-sensitive.sh tree <rev>     # 单个 ref 的整棵树
#   scripts/scan-sensitive.sh push <sha>...  # pre-push 用：每个待推 commit 的树 + 其祖先历史
#
# 退出码：0 = 干净；1 = 命中（打印位置与规则，敏感值本身打码）；
#         2 = 扫描器自身失败（模式不被引擎支持 / 语法错 / IO 错）⇒ 结果不可信，
#           绝不按"干净"放行。
#
# 规则分两层：
#   - 本文件只放**通用**规则（凭据形状、任何机器都可能出现但不该进库的路径形状）——
#     这份文件进版本库，写什么公开什么。
#   - **本机私有字面量**（具体网段、具体目录名、私有工具名）不进版本库：写在本地
#     secrets/scan-patterns.local（内容模式）与 secrets/scan-paths.local（路径模式），
#     两份都已 gitignore，本地钩子会一并加载；CI 侧可用仓库 secret
#     SCAN_EXTRA_PATTERNS 传入（可选，默认不设）。
#     私有字面量必须挪出本文件的原因：闸门提交自身曾被本闸拦下 —— 扫描器不能
#     成为它要拦的那类泄漏。
#
# 第三层：豁免（scripts/scan-exemptions.list，可选）。**内容钉定**的已知良性
# blob SHA（40-hex，一行一枚，# 注释）——blob 内容一变 SHA 即变、豁免自动失效。
# 开放面收得极窄：只允许「历史不可重写（推送纪律禁 force-push）+ 现行内容不可
# 改（build 管道依赖其逐字节预像，2026-11-27 实证）」双约束下的文档占位/上游
# 原件残留。每条豁免必须在清单注释里写明：哪个文件、什么形状、为什么不可清、
# 根治路径是什么。它不放松任何规则，只让这枚 SHA 的内容不再逐次打红。
#
# 实现注意（grep 兼容性，2026-11-05 修）：
#   - GNU grep 3.12 的 `-P` 只支持**单个模式**：`-f <多模式文件>` 与多个 `-e` 都会
#     报 "the -P option only supports a single pattern" 并以退出码 2 失败；若不处理，
#     错误会被当成「无命中」吞掉 —— **假阴性比误报更危险**。
#   - 因此内容扫描一律用 **git grep -P -f**（git grep 自己实现模式循环，多模式可用；
#     实测单次全树 ~0.25s），消息/历史 blob 这两处 grep 直接读文件的地方才逐模式
#     循环，且各自只 dump 一次（消息一次性导出、blob 一次性导出），循环次数 = 模式数，
#     与提交数/对象数无关。
#   - git grep -f 把模式文件的**每一行**都当模式（没有注释语法）⇒ 组装模式文件时
#     必须滤掉注释行与空行。

set -u

SCRIPT_DIR=$(cd "$(dirname "$0")" && pwd)
REPO_ROOT=$(cd "$SCRIPT_DIR/.." && pwd)
cd "$REPO_ROOT" || exit 1

# ---------------------------------------------------------------------
# 规则
# ---------------------------------------------------------------------

# 禁止出现在内容里的模式（PCRE；逐行一条）。仅通用规则；
# 本机私有字面量在 secrets/scan-patterns.local。
#
# 家目录那两条用负向断言排除通用占位用户名（测试夹具里的 /home/analyst 之类
# 不该被当成泄露）。上游基线上这些模式 0 命中。
#
# A-09（0.15.79）：dsn 值含 @（userinfo@host）即含口令的连接串——config.json
# 若被误提交即命中。不用 database.dsn 字面量：代码注释与设计文档里合法引用该
# 字段名，字面规则会把基线打红（闸门不能拦自己）。
FORBIDDEN_CONTENT='Bearer [0-9a-f]{32,}
/home/(?!analyst|user|nobody|root|opt|tmp)[a-z0-9._-]+/
/Users/(?!analyst|user|nobody|root|opt|tmp)[a-z0-9._-]+/
"dsn"\s*:\s*"[^"]*@'

# 禁止出现在版本库里的路径（相对仓库根；逐行一条，shell case 语义）。
# 仅通用规则；本机私有路径在 secrets/scan-paths.local。
FORBIDDEN_PATHS='docker-compose.override.yml
docker-compose.override.yml.bak-*
secrets/
.omo/
.env
data/
jwt.key
*.db
*.db-wal
*.db-shm'

CONTENT_PATTERNS_FILE="secrets/scan-patterns.local"
PATH_PATTERNS_FILE="secrets/scan-paths.local"

PATFILE=$(mktemp) || exit 1
PATHFILE=$(mktemp) || exit 1
HITS=$(mktemp) || exit 1
OBJFILE=$(mktemp) || exit 1
BLOBFILE=$(mktemp) || exit 1
MSGFILE=$(mktemp) || exit 1
EXEMPTFILE=$(mktemp) || exit 1
ERRFILE=$(mktemp) || exit 1
SHALIST=$(mktemp) || exit 1
COMMITFILE=$(mktemp) || exit 1
trap 'rm -f "$PATFILE" "$PATHFILE" "$HITS" "$OBJFILE" "$BLOBFILE" "$MSGFILE" "$EXEMPTFILE" "$ERRFILE" "$SHALIST" "$COMMITFILE"' EXIT

# 扫描器自身失败必须看得见。
#
# grep / git grep 的退出码约定一致：0 = 有命中；1 = 无命中（放行）；
# ≥2 = 扫描器自身失败（模式不被引擎支持 / 语法错 / IO 错误）—— 这一类**不能**
# 当成"无命中"，否则整仓敏感扫描静默全绿（假阴性比误报危险得多）。
#
# 为什么用文件回传：下面这些 while 循环跑在管道子 shell 里，变量赋值传不回父
# shell，只能把失败记进同一个文件，最后统一判失败、非零退出。
# 诊断只写命令名与退出码（不写模式原文：本地私有规则不能进日志）。
note_scan_failure() {
	msg="$1"
	# 同类失败只报一次：几十个 ref 各报一行会把 CI 日志淹掉。键取消息里
	# 命令名那段（"扫描器失败：<命令> (<rev>) ..." ⇒ 键 = 命令名）。
	key=${msg%% (*}
	if /usr/bin/grep -qF "$key" "$ERRFILE" 2>/dev/null; then
		return 0
	fi
	printf '%s\n' "$msg" >> "$ERRFILE"
}

# 豁免清单（可选）：scripts/scan-exemptions.list，每行一个 40-hex blob SHA（#
# 注释行/空行忽略）。语义：**内容钉定**的已知良性命中——blob 内容一变 SHA 即变、
# 豁免自动失效回到受管状态，所以这只对「历史不可重写 + 内容不可改（build 管道
# 依赖其逐字节预像）」的极少数占位/文档残留开放。它绝不放松任何规则：模式文件、
# 路径规则、消息扫描全部照常；豁免的只是这枚 SHA 的内容不再重复打红。
{
	if [ -f "$SCRIPT_DIR/scan-exemptions.list" ]; then
		cat "$SCRIPT_DIR/scan-exemptions.list"
	fi
} | grep -v '^#' | grep -v '^[[:space:]]*$' > "$EXEMPTFILE"

# blob_sha_exempt <sha>：豁免判定。
blob_sha_exempt() {
	[ -s "$EXEMPTFILE" ] || return 1
	/usr/bin/grep -qxF "$1" "$EXEMPTFILE"
}

# 组装模式文件：合并各来源后滤掉注释行与空行（git grep -f 无注释语法，
# 注释行会被当成模式 —— 而模式说明文字自己就会命中自己）。
{
	printf '%s\n' "$FORBIDDEN_CONTENT"
	if [ -f "$CONTENT_PATTERNS_FILE" ]; then
		cat "$CONTENT_PATTERNS_FILE"
	fi
	if [ -n "${SCAN_EXTRA_PATTERNS:-}" ]; then
		printf '%s\n' "$SCAN_EXTRA_PATTERNS"
	fi
} | grep -v '^#' | grep -v '^[[:space:]]*$' > "$PATFILE"

{
	printf '%s\n' "$FORBIDDEN_PATHS"
	if [ -f "$PATH_PATTERNS_FILE" ]; then
		cat "$PATH_PATTERNS_FILE"
	fi
} | grep -v '^#' | grep -v '^[[:space:]]*$' > "$PATHFILE"

# ---------------------------------------------------------------------
# 打码：命中内容不能原样进 CI 日志（那本身又是一处泄露）
# ---------------------------------------------------------------------
# DSN/URL 用户信息 scheme://user:password@ 的口令不限字符集（混合大小写字母数字
# 等），整段打码，避免命中行把明文口令原样带进 CI 日志（C-P1-6）。
mask() {
	sed -E -e 's#([A-Za-z][A-Za-z0-9+.-]*://[^:/@[:space:]]*:)[^[:space:]]*@#\1***@#g' \
		-e 's/Bearer [0-9a-f]{32,}/Bearer ***/g' \
		-e 's/[0-9a-f]{32,}/***/g' \
		-e 's#(/home|/Users)/[A-Za-z0-9._-]+/#\1/***/#g'
}

# ---------------------------------------------------------------------
# 扫描：路径（本地路径模式逐条 case 比对，语义与原 case 版本一致）
# ---------------------------------------------------------------------
scan_paths() {
	rev="$1"
	# git ls-tree：0 = 成功；非 0 = 扫描器失败（rev 不存在 / 仓库异常）。
	# 不能用管道让下游 while 盖掉退出码 —— 那样失败会被当成"没有文件 ⇒ 无命中"。
	ls_names=$(git ls-tree -r --name-only "$rev" 2>/dev/null)
	rc=$?
	if [ "$rc" -ne 0 ]; then
		note_scan_failure "扫描器失败：git ls-tree ($rev) 退出码 $rc"
		return 0
	fi
	printf '%s\n' "$ls_names" | while IFS= read -r f; do
		[ -n "$f" ] || continue
		hit=""
		while IFS= read -r p; do
			[ -n "$p" ] || continue
			case "$f" in $p) hit=1; break ;; esac
		done < "$PATHFILE"
		[ -n "$hit" ] && echo "路径命中 [$rev]: $f" >>"$HITS"
	done
}

# ---------------------------------------------------------------------
# 扫描：某棵树的内容（git grep -P -f 一次跑全部模式）
# ---------------------------------------------------------------------
scan_tree_content() {
	rev="$1"
	# git grep：0 = 有命中；1 = 无命中（放行）；≥2 = 扫描器失败（必须判失败）。
	# 先取退出码再排序：管道里 sort 的 0 会盖掉 git grep 的 1 / 2。
	out=$(git grep -I -n -P -f "$PATFILE" "$rev" -- 2>/dev/null)
	rc=$?
	if [ "$rc" -ge 2 ]; then
		note_scan_failure "扫描器失败：git grep ($rev) 退出码 $rc（模式不被引擎支持或语法错）"
		return 0
	fi
	if [ "$rc" -eq 1 ]; then
		return 0
	fi
	out=$(printf '%s\n' "$out" | sort -u)
	# 空输出（无命中）不写行 —— 否则会把空行当命中。
	[ -n "$out" ] || return 0
	# 豁免过滤：命中行格式 <rev>:<path>:<line>:<内容>，逐行取 path 解析 blob SHA，
	# 钉定豁免的 blob 不算命中（见 scan-exemptions.list 头注释）。
	filtered=$(printf '%s\n' "$out" | while IFS= read -r line; do
		[ -n "$line" ] || continue
		rev_part=${line%%:*}
		rest=${line#*:}
		path_part=${rest%%:*}
		if b=$(git rev-parse "${rev_part}:${path_part}" 2>/dev/null) && blob_sha_exempt "$b"; then
			continue
		fi
		printf '%s\n' "$line"
	done)
	[ -n "$filtered" ] || return 0
	printf '%s\n' "$filtered" | mask | sed "s|^|内容命中 [$rev]: |" >>"$HITS"
}

# ---------------------------------------------------------------------
# 扫描：提交信息（一次性导出全部消息，再逐模式 grep 导出文件；
# 循环次数 = 模式数，与提交数无关）
# ---------------------------------------------------------------------
scan_messages() {
	# git rev-list：非 0 = 扫描器失败（rev 参数坏了），不能当成"没有提交信息"。
	git rev-list "$@" > "$SHALIST" 2>/dev/null
	rc=$?
	if [ "$rc" -ne 0 ]; then
		note_scan_failure "扫描器失败：git rev-list 退出码 $rc"
		return 0
	fi
	while IFS= read -r sha; do
		[ -n "$sha" ] || continue
		git cat-file commit "$sha" > "$COMMITFILE" 2>/dev/null
		rc=$?
		if [ "$rc" -ne 0 ]; then
			note_scan_failure "扫描器失败：git cat-file commit ($sha) 退出码 $rc"
			continue
		fi
		sed '1,/^$/d' < "$COMMITFILE" | sed "s|^|$sha |"
	done < "$SHALIST" > "$MSGFILE"
	[ -s "$MSGFILE" ] || return 0
	pat_idx=0
	while IFS= read -r p; do
		[ -n "$p" ] || continue
		pat_idx=$((pat_idx + 1))
		/usr/bin/grep -n -P -e "$p" "$MSGFILE" 2>/dev/null
		rc=$?
		# grep：0 = 有命中；1 = 无命中（放行）；≥2 = 扫描器失败（模式不被引擎支持 / 语法错）。
		if [ "$rc" -ge 2 ]; then
			note_scan_failure "扫描器失败：提交信息 grep 第 $pat_idx 条模式退出码 $rc（模式不被引擎支持或语法错）"
		fi
	done < "$PATFILE" | mask | sed -E 's/^([0-9]+):([0-9a-f]{40}) /\2 提交信息: /' >>"$HITS"
}

# ---------------------------------------------------------------------
# 扫描：历史 blob（不只当前树）
#
# 为什么单独扫：泄漏最初是出现在**历史**里的（内容后来被从 tree 里删掉，历史还在）。
# 只扫 tip 的树看不见它。一次性导出全部对象，再逐模式 grep 导出文件。
# ---------------------------------------------------------------------
scan_history_blobs() {
	# 带参数 = 只扫这些 rev 可达的对象（push 模式用：待推内容及其祖先）；
	# 不带参数 = 扫全部 ref 可达对象（all 模式用）。
	#
	# 为什么 push 模式必须扫到祖先 blob：只扫待推 commit 的**树**看不见祖先里的
	# 泄漏（内容后来从 tree 删了，历史还在）。2026-11-11 实测：本地 main 这条线
	# 的 tip 树是干净的，但祖先历史里有 13 处本机拓扑字面量（内网网关地址 + 家目录
	# 绝对路径）—— 旧版 push 模式放行 ⇒ 泄漏可被推出去。这是**漏检**，比误报危险得多。
	# （注释里刻意不写具体字面量：扫描器不能成为它要拦的那类泄漏。）
	if [ "$#" -gt 0 ]; then
		git rev-list --objects "$@" > "$OBJFILE" 2>/dev/null
	else
		git rev-list --objects --all > "$OBJFILE" 2>/dev/null
	fi
	rc=$?
	if [ "$rc" -ne 0 ]; then
		note_scan_failure "扫描器失败：git rev-list --objects 退出码 $rc"
		return 0
	fi
	awk '{print $1}' < "$OBJFILE" > "${OBJFILE}.t" && mv "${OBJFILE}.t" "$OBJFILE"
	# 豁免 blob 直接从对象清单剔除（其内容根本不进扫描面）。
	if [ -s "$EXEMPTFILE" ]; then
		/usr/bin/grep -vxF -f "$EXEMPTFILE" "$OBJFILE" > "${OBJFILE}.f"
		rc=$?
		# grep：≥2 = 扫描器失败（豁免清单本身坏了）；0 = 还有剩余（mv 生效）；
		# 1 = 全被豁免（保留原语义：不 mv）。
		if [ "$rc" -ge 2 ]; then
			note_scan_failure "扫描器失败：豁免过滤 grep 退出码 $rc"
		fi
		[ "$rc" -eq 0 ] && mv "${OBJFILE}.f" "$OBJFILE"
	fi
	git cat-file --batch < "$OBJFILE" > "$BLOBFILE" 2>/dev/null
	rc=$?
	if [ "$rc" -ne 0 ]; then
		note_scan_failure "扫描器失败：git cat-file --batch 退出码 $rc（对象缺失或仓库损坏）"
		return 0
	fi
	pat_idx=0
	while IFS= read -r p; do
		[ -n "$p" ] || continue
		pat_idx=$((pat_idx + 1))
		/usr/bin/grep -a -n -P -e "$p" "$BLOBFILE" 2>/dev/null
		rc=$?
		# grep：0 = 有命中；1 = 无命中（放行）；≥2 = 扫描器失败（模式不被引擎支持 / 语法错）。
		if [ "$rc" -ge 2 ]; then
			note_scan_failure "扫描器失败：历史内容 grep 第 $pat_idx 条模式退出码 $rc（模式不被引擎支持或语法错）"
		fi
	done < "$PATFILE" | mask | sed 's/^/历史内容命中: /' >>"$HITS"
}

# 历史命中时补一次定位（唯一 tree 逐个 git grep -f，拿到 file:line）。
attribute_history_hits() {
	if [ "$#" -gt 0 ]; then
		trees=$(git rev-list "$@" --format=%T 2>/dev/null)
	else
		trees=$(git rev-list --all --format=%T 2>/dev/null)
	fi
	rc=$?
	if [ "$rc" -ne 0 ]; then
		note_scan_failure "扫描器失败：git rev-list --format=%T 退出码 $rc"
		return 0
	fi
	printf '%s\n' "$trees" | grep -v '^commit' | sort -u | while IFS= read -r t; do
		[ -n "$t" ] || continue
		out=$(git grep -I -n -P -f "$PATFILE" "$t" -- 2>/dev/null)
		rc=$?
		# git grep：0 = 有命中；1 = 无命中（放行）；≥2 = 扫描器失败。
		if [ "$rc" -ge 2 ]; then
			note_scan_failure "扫描器失败：git grep (tree $t) 退出码 $rc（模式不被引擎支持或语法错）"
			continue
		fi
		if [ "$rc" -eq 1 ]; then
			continue
		fi
		out=$(printf '%s\n' "$out" | sort -u)
		[ -n "$out" ] || continue
		filtered=$(printf '%s\n' "$out" | while IFS= read -r line; do
			[ -n "$line" ] || continue
			rev_part=${line%%:*}
			rest=${line#*:}
			path_part=${rest%%:*}
			if b=$(git rev-parse "${rev_part}:${path_part}" 2>/dev/null) && blob_sha_exempt "$b"; then
				continue
			fi
			printf '%s\n' "$line"
		done)
		[ -n "$filtered" ] || continue
		printf '%s\n' "$filtered" | mask | sed "s|^|历史内容定位 [$t]: |" >>"$HITS"
	done
}

refs_tips() {
	# git for-each-ref：非 0 = 扫描器失败（列不出 ref ⇒ 整仓其实根本没被扫）。
	ref_list=$(git for-each-ref --format='%(objectname) %(refname)' refs/heads refs/tags refs/remotes 2>/dev/null)
	rc=$?
	if [ "$rc" -ne 0 ]; then
		note_scan_failure "扫描器失败：git for-each-ref 退出码 $rc"
	fi
	printf '%s\n' "$ref_list" |
		while IFS=' ' read -r sha ref; do
			[ -n "$sha" ] || continue
			# 附注 tag 指向的是 tag 对象；取它解引用后的 commit。
			c=$(git rev-parse "$sha^{commit}" 2>/dev/null || echo "$sha")
			[ -n "$c" ] && echo "$c"
		done | sort -u
}

mode="${1:-all}"
shift 2>/dev/null || true

case "$mode" in
all)
	for c in $(refs_tips); do
		scan_paths "$c"
		scan_tree_content "$c"
	done
	scan_messages --all
	scan_history_blobs
	if [ -s "$HITS" ]; then
		attribute_history_hits
	fi
	;;
tree)
	rev="${1:-HEAD}"
	scan_paths "$rev"
	scan_tree_content "$rev"
	;;
push)
	for sha in "$@"; do
		case "$sha" in
		0000000000000000000000000000000000000000) continue ;;
		esac
		scan_paths "$sha"
		scan_tree_content "$sha"
	done
	scan_messages "$@"
	scan_history_blobs "$@"
	if [ -s "$HITS" ]; then
		attribute_history_hits "$@"
	fi
	;;
*)
	echo "用法: $0 all | tree <rev> | push <sha>..." >&2
	exit 2
	;;
esac

if [ -s "$HITS" ]; then
	echo "敏感信息扫描：命中" >&2
	cat "$HITS" >&2
	if [ -s "$ERRFILE" ]; then
		echo "敏感信息扫描：另有扫描器失败，本次结果不可信" >&2
		cat "$ERRFILE" >&2
		exit 2
	fi
	exit 1
fi

# 扫描器自身失败 ⇒ 不能按"干净"放行（静默全绿比误报危险得多）。
if [ -s "$ERRFILE" ]; then
	echo "敏感信息扫描：扫描器失败，无法判定是否干净" >&2
	cat "$ERRFILE" >&2
	exit 2
fi

echo "敏感信息扫描：干净"
exit 0
