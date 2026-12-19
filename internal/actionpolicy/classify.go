package actionpolicy

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// ClassifyAction 把一次具体调用识别为语义动作类别（AUTO-22 核心入口）。
//
// 识别顺序（确定性，无模型参与）：
//  1. 元数据静态声明 Effect==EffectDelete → 直接 ActionDelete（专用删除
//     工具与 MCP 都走这条：MCP 不得只看工具名，同理专用工具也不看名字）；
//  2. 输入载荷命中已知执行形态时按形态解析：Shell（argv 命令链解析）/
//     SQL（前导关键字）/HTTP（方法+删除 endpoint）；Shell 形态覆盖判定
//     （任何 shell 文本都按 execute 或 delete 计）；
//  3. 其余情况回落元数据静态效果映射；Effect 未知/缺失 → ActionExecute
//     保守兜底（留在执行守卫中处理）。
//
// 返回 targets 是尽力提取的目标引用（路径/表名/URL/参数名）；解析失败
// 不报错——按保守类别兜底。唯一 error：元数据缺工具名（调用方装配错误，
// fail-closed）。
func ClassifyAction(meta ToolMeta, input json.RawMessage) (ActionClass, []string, error) {
	if strings.TrimSpace(meta.Name) == "" {
		return "", nil, errors.New("actionpolicy: 工具元数据缺名称（装配错误，fail-closed）")
	}
	if meta.Effect == EffectDelete {
		// 专用工具 / MCP 按元数据声明，不看名字也不看输入。
		return ActionDelete, metaTargets(meta, input), nil
	}

	var fields map[string]json.RawMessage
	if len(input) > 0 {
		if err := json.Unmarshal(input, &fields); err != nil {
			fields = nil // 模型产出坏 JSON：无形态信号，回落元数据
		}
	}

	class := effectToClass(meta.Effect)
	var targets []string

	if text, ok := textField(fields, shellTextKeys); ok {
		// Shell 形态覆盖判定：能解析按完整操作识别，不能解析按 execute。
		cls, ts := classifyShell(text)
		if cls != "" {
			class = cls
			targets = ts
		}
		return finalize(class, targets)
	}
	if text, ok := textField(fields, sqlTextKeys); ok {
		if ts, hit := classifySQL(text); hit {
			return finalize(ActionDelete, ts)
		}
		return finalize(class, nil)
	}
	if fields != nil {
		if _, hasURL := fields["url"]; hasURL {
			if _, hasMethod := fields["method"]; hasMethod {
				if ts, hit := classifyHTTP(fields); hit {
					return finalize(ActionDelete, ts)
				}
			}
		}
	}
	return finalize(class, targets)
}

// ClassifyBatch 批量逐项识别（AUTO-22：不允许把含删除步骤的 batch 当作
// 普通批量执行）。任一项删除 → 整批 ActionDelete；项识别失败透传 error
// （fail-closed，调用方决定拒绝）；空批按 read（无步骤无动作可闸）。
func ClassifyBatch(items []BatchItem) (ActionClass, [][]string, error) {
	all := make([][]string, 0, len(items))
	worst := ActionRead
	for _, it := range items {
		cls, ts, err := ClassifyAction(it.Meta, it.Input)
		if err != nil {
			return "", nil, fmt.Errorf("actionpolicy: 批量步骤 %q: %w", it.Meta.Name, err)
		}
		all = append(all, ts)
		if classSeverity(cls) > classSeverity(worst) {
			worst = cls
		}
	}
	return worst, all, nil
}

// finalize 统一出口：类别空值兜底为 execute（保守留在执行守卫）。
func finalize(class ActionClass, targets []string) (ActionClass, []string, error) {
	if class == "" {
		class = ActionExec
	}
	return class, targets, nil
}

// effectToClass 静态效果→动作类别；未知/缺失效果按 execute 兜底。
func effectToClass(e ToolEffect) ActionClass {
	switch e {
	case EffectRead:
		return ActionRead
	case EffectWrite:
		return ActionWrite
	case EffectExecute:
		return ActionExec
	case EffectDelete:
		return ActionDelete
	default:
		return ActionExec
	}
}

// classSeverity 类别严重度序：read < write < execute < delete。
func classSeverity(c ActionClass) int {
	switch c {
	case ActionDelete:
		return 4
	case ActionExec:
		return 3
	case ActionWrite:
		return 2
	case ActionRead:
		return 1
	default:
		return 3 // 未知类别按 execute 级保守
	}
}

// metaTargets 元数据删除工具的目标提取：输入里的常见目标字段，取不到则
// 以工具名本身为目标引用（审批面仍精确到工具）。
func metaTargets(meta ToolMeta, input json.RawMessage) []string {
	var fields map[string]json.RawMessage
	if len(input) == 0 || json.Unmarshal(input, &fields) != nil {
		return []string{meta.Name}
	}
	if ts, ok := targetFields(fields); ok {
		return ts
	}
	return []string{meta.Name}
}

// targetFields 从输入对象提取常见目标字段值（字符串型）。
func targetFields(fields map[string]json.RawMessage) ([]string, bool) {
	var out []string
	for _, key := range []string{"path", "file_path", "target", "resource", "name", "id", "url"} {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// textField 取第一个非空文本字段（按 keys 优先序）。
func textField(fields map[string]json.RawMessage, keys []string) (string, bool) {
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && strings.TrimSpace(s) != "" {
			return s, true
		}
	}
	return "", false
}

// shellTextKeys 是 shell 执行形态的输入字段（norma Bash 工具用 command）。
var shellTextKeys = []string{"command", "cmd", "script", "shell", "bash"}

// sqlTextKeys 是 SQL 执行形态的输入字段。
var sqlTextKeys = []string{"query", "sql", "statement"}

// ---------- Shell：argv 命令链解析（不是 strings.Contains 一把抓） ----------

// shellDeleteCommands 是无参形态即删除的命令（argv[0] 命中即删除）。
var shellDeleteCommands = map[string]bool{
	"rm":     true,
	"rmdir":  true,
	"unlink": true,
	"shred":  true,
}

// shellWrapperCommands 是可跳过的包装/提权命令前缀（其后才是真命令）。
// 保守集合：只收「其后紧跟命令、自身不携带会吞掉命令名的必选参数」的
// 词（nice/timeout 这类带参包装不收，避免吞错）。
var shellWrapperCommands = map[string]bool{
	"sudo":    true,
	"env":     true,
	"command": true,
	"nohup":   true,
	"time":    true,
}

// isEnvAssignment 报告 tok 是否 VAR=value 赋值前缀。只会在「命令前」的
// 位置被问到这里——shell 语法上该位置只能是赋值，= 出现即认。
func isEnvAssignment(tok string) bool {
	return strings.IndexByte(tok, '=') > 0
}

// cmdBase 取路径基名（shell 文本一律 POSIX 路径，/ 分隔）。
func cmdBase(p string) string {
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		return p[idx+1:]
	}
	return p
}

// classifyShell 解析命令链：按 ; && || | 换行 切分（引号感知），逐段取
// argv 判定。任一段删除 → 整条 delete（targets=删除段参数）；全部段可
// 执行但不删除 → execute（留在执行守卫）；引号不闭合=不能解析 → execute
// （卡面：不能解析的 shell 形态按 EffectExecute 留在执行守卫中处理）。
// 返回 class=="" 表示文本不是可判定的 shell 形态（由调用方回落元数据）。
func classifyShell(text string) (ActionClass, []string) {
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	segments, ok := splitShellChain(text)
	if !ok {
		return ActionExec, nil // 不能解析：留在执行守卫
	}
	var targets []string
	deleted := false
	for _, seg := range segments {
		argv := tokenizeArgv(seg)
		if len(argv) == 0 {
			continue
		}
		if ts, del := classifyArgv(argv); del {
			deleted = true
			targets = append(targets, ts...)
		}
	}
	if deleted {
		return ActionDelete, targets
	}
	return ActionExec, nil
}

// gitDeleteLegSubcommands 是本文件 case "git" 里**已有删除腿**的全部子命令名。
// 新增删除腿时必须同步补进来，否则全局参数前置形态会漏掉新腿。
var gitDeleteLegSubcommands = map[string]bool{
	"branch": true, "rm": true, "clean": true, "push": true, "update-ref": true,
	"tag": true, "stash": true, "worktree": true, "remote": true, "reset": true,
	"symbolic-ref": true, "replace": true, "notes": true, "submodule": true,
	"restore": true, "checkout": true, "switch": true, "gc": true,
	"prune": true, "reflog": true, "filter-branch": true, "filter-repo": true,
}

// classifyArgv 判定单段 argv 是否删除语义，并尽力提取目标。
// Phase-0 旁路收口（AUTO-39，0.17.44）：先剥 env 赋值前缀与已知包装/提权
// 命令（FOO=1 rm x / sudo rm x / env FOO=1 /bin/rm x / nohup rm x…），头
// 命令按基名归一（/bin/rm ≡ rm）——路径与前缀不改变删除语义；多判只会
// 多等一次审批（fail-closed 方向），漏判才是删除直执行 bypass。
func classifyArgv(argv []string) ([]string, bool) {
	if len(argv) == 0 {
		return nil, false
	}
	i := 0
	for i < len(argv) && (isEnvAssignment(argv[i]) || shellWrapperCommands[argv[i]]) {
		i++
	}
	if i >= len(argv) {
		return nil, false
	}
	argv = argv[i:] // 剥前缀后沿用既有偏移约定（命令在 argv[0]）
	head := cmdBase(argv[0])
	if shellDeleteCommands[head] {
		return argvTargets(argv[1:]), true
	}
	switch head {
	case "bash", "sh", "zsh", "dash", "ksh":
		// 脚本包装形态（bash -c 'rm -rf x'，AUTO-27 验收⑦ 脚本包装形式）：
		// -c 之后的脚本体按命令链递归判定。只认独立的 -c 旗标；合并旗标
		// （-lc 等）或无脚本体时按非删除回落（留执行守卫，不宽松放行）。
		for i := 1; i < len(argv); i++ {
			if argv[i] != "-c" {
				continue
			}
			if i+1 >= len(argv) {
				return nil, false
			}
			if cls, ts := classifyShell(strings.Join(argv[i+1:], " ")); cls == ActionDelete {
				return ts, true
			}
			return nil, false
		}
		return nil, false
	case "git":
		// GITFLAG-1（0.18.79）：全局参数前置形态（git -C <path> / git -c k=v /
		// git --git-dir=… / git --work-tree=… / git --namespace=…）。既有腿一律只认
		// argv[1] 为子命令，这一形态下 argv[1] 是旗标，所有删除腿一起失效（删除直执行
		// bypass）。修法：在全部 token 上找「已有删除腿的子命令名」，找到就把 argv 从
		// 该位置重基成 [git, <子命令>, <其余…>] 再递归判定——既有腿逐字复用，且**不需要
		// 解析哪些全局参数吃值**（不解析就不会因参数边界误判而再次漏判）。
		// 误判面：某个全局参数的值恰好等于子命令名 ⇒ 多等一次审批（fail-closed 方向，
		// 与本文件 :249-252 既有口径一致）；未命中则照常落到下面既有腿（等价，不早退）。
		// 实现性质（classify_gitglobal_test.go 钉住）：
		//  1. 不会无限递归：重基后 rebased[1] 必为 gitDeleteLegSubcommands 里的非旗标名，
		//     再次进入 case "git" 时 argv[1] 不以 "-" 开头 ⇒ 不会再进这个前置块；
		//  2. 不早退：扫描未命中时不 return nil, false，继续落到下面既有腿；
		//  3. 扫描起点 i := 2（argv[1] 已知是旗标）；
		//  4. 精确性：条件腿（push/tag/update-ref/reset/branch/stash/worktree/remote/
		//     symbolic-ref/replace/notes/submodule）按重基后的参数正常求值；只有无条件腿
		//     （rm / clean）会在「参数值恰好等于子命令名」时产生误判（已知且接受，fail-closed）。
		if len(argv) >= 3 && strings.HasPrefix(argv[1], "-") && argv[1] != "-" {
			for i := 2; i < len(argv); i++ {
				if !gitDeleteLegSubcommands[argv[i]] {
					continue
				}
				rebased := append([]string{"git"}, argv[i:]...)
				if ts, ok := classifyArgv(rebased); ok {
					return ts, true
				}
			}
		}
		// git branch 的删除形态只有三种：-d <name>、-D <name>、--delete <name>
		// （短旗标可与其它短旗组合成 bundle，如 -vd、-dD）。
		// 短旗标腿（行为与收窄前逐字一致）：单个 "-" 开头且不是 "--" 的旗标
		// （len(t) >= 2 && t[0] == '-' && t[1] != '-'），t[1:] 含 d 或 D 即判删除。
		// 长旗标腿（收窄）：git 长旗标支持唯一前缀缩写，而 git branch 中唯一以
		// "--d" 开头的长旗标就是 "--delete"，故 "--delete" 本身、它的任意前缀
		// 缩写（--d/--de/--del/--dele/--delet）以及一切以 "--delete" 开头的形态
		// （--delete=… 这类 git 不接受但按删除处理更保守）判删除。
		// 可证明不漏任何真实删除：git branch 的删除只有 -d/-D/--delete 三种形态，
		// 短旗标腿原样覆盖前两种，长旗标腿覆盖第三种及其全部合法缩写；
		// --merged / --no-merged / --edit-description / --sort=… 不属于任何删除
		// 形态，它们本身不删除任何东西，收窄后落到「非删除」。
		if len(argv) >= 3 && argv[1] == "branch" {
			for i, t := range argv[2:] {
				shortDelete := len(t) >= 2 && t[0] == '-' && t[1] != '-' && strings.ContainsAny(t[1:], "dD")
				longDelete := strings.HasPrefix(t, "--") &&
					(strings.HasPrefix(t, "--delete") || (len(t) >= 3 && strings.HasPrefix("--delete", t)))
				if shortDelete || longDelete {
					// -D / -d / 组合短旗标 / --delete 及其缩写；旗标之后的非旗标参数是分支名。
					return argvTargets(argv[3+i:]), true
				}
			}
		}
		// 子命令删除腿（0.18.74，GITDELETE-1 补齐）：只收紧不放松（fail-closed）。
		// 以下形态都会真实删除本地/远端引用或文件，全部纳入删除审批闸；
		// 未列出的形态维持既有判定（ActionExec）。
		// 统一约定：短旗标 = 单个 "-" 开头且不是 "--" 的旗标；长旗标支持 git
		// 唯一前缀缩写（全写本身或 name 的前缀，且 token 必须以 "--" 开头）。
		isShortFlag := func(t string) bool {
			return len(t) >= 2 && t[0] == '-' && t[1] != '-'
		}
		hasLongFlag := func(t, name string) bool {
			return strings.HasPrefix(t, "--") &&
				(strings.HasPrefix(t, name) || (len(t) >= 3 && strings.HasPrefix(name, t)))
		}
		// git rm / git clean：无条件判删除（rm 从工作区与索引移除文件，--cached
		// 只移除索引仍是删除跟踪状态；clean 真删未跟踪文件，无 -f 是否执行取决于
		// clean.requireForce 配置，不能靠 -f 判定；-n/--dry-run 演练形态按删除处理
		// 更保守）。
		if len(argv) >= 2 && argv[1] == "rm" {
			return argvTargets(argv[2:]), true
		}
		if len(argv) >= 2 && argv[1] == "clean" {
			return argvTargets(argv[2:]), true
		}
		// git push：-d/--delete、--prune/--mirror、以及空源 refspec（以 ":" 开头
		// 的非旗标参数，如 :branch）都会删除远端 ref。
		if len(argv) >= 2 && argv[1] == "push" {
			for _, t := range argv[2:] {
				if isShortFlag(t) && strings.ContainsAny(t[1:], "dD") {
					return argvTargets(argv[2:]), true
				}
				if hasLongFlag(t, "--delete") || hasLongFlag(t, "--prune") || hasLongFlag(t, "--mirror") {
					return argvTargets(argv[2:]), true
				}
				if strings.HasPrefix(t, ":") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git update-ref：-d / --delete 删除引用。
		if len(argv) >= 2 && argv[1] == "update-ref" {
			for _, t := range argv[2:] {
				if t == "-d" || hasLongFlag(t, "--delete") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git tag：-d/-D 或 --delete 删除标签。
		if len(argv) >= 2 && argv[1] == "tag" {
			for _, t := range argv[2:] {
				if isShortFlag(t) && strings.ContainsAny(t[1:], "dD") {
					return argvTargets(argv[2:]), true
				}
				if hasLongFlag(t, "--delete") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git stash drop/clear/pop：丢弃 stash 条目（pop 丢弃该条目本身）。
		if len(argv) >= 3 && argv[1] == "stash" {
			switch argv[2] {
			case "drop", "clear", "pop":
				return argvTargets(argv[3:]), true
			}
		}
		// git worktree remove/prune：删除工作树目录或清理失效工作树元数据。
		if len(argv) >= 3 && argv[1] == "worktree" {
			switch argv[2] {
			case "remove", "prune":
				return argvTargets(argv[3:]), true
			}
		}
		// git remote remove/rm/prune：删除远端配置或清理失效远端跟踪分支。
		if len(argv) >= 3 && argv[1] == "remote" {
			switch argv[2] {
			case "remove", "rm", "prune":
				return argvTargets(argv[3:]), true
			}
		}
		// git reset：--hard 及其长度 >= 4 的唯一前缀缩写（--ha/--har）销毁
		// 未提交的工作区与索引内容（--h 与 --help 歧义、git 直接报错，不判）。
		if len(argv) >= 2 && argv[1] == "reset" {
			for _, t := range argv[2:] {
				if t == "--hard" || (len(t) >= 4 && strings.HasPrefix("--hard", t)) {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// 子命令删除腿（0.18.75，GITDELETE-2 补齐）：只收紧不放松（fail-closed）。
		// 以下形态同样会真实删除引用/notes/子模块内容，全部纳入删除审批闸；
		// 未列出的形态维持既有判定（ActionExec）。
		// git update-ref --stdin：stdin 中可能出现 "delete <ref>" 行，argv 无法判定
		// 是否删除，按删除处理是唯一不漏判的保守选择（--stdin 及其唯一前缀缩写命中）。
		if len(argv) >= 2 && argv[1] == "update-ref" {
			for _, t := range argv[2:] {
				if hasLongFlag(t, "--stdin") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git symbolic-ref -d/--delete：删除符号引用。
		if len(argv) >= 2 && argv[1] == "symbolic-ref" {
			for _, t := range argv[2:] {
				if t == "-d" || hasLongFlag(t, "--delete") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git replace -d/-D/--delete：删除 replace 引用。
		if len(argv) >= 2 && argv[1] == "replace" {
			for _, t := range argv[2:] {
				if isShortFlag(t) && strings.ContainsAny(t[1:], "dD") {
					return argvTargets(argv[2:]), true
				}
				if hasLongFlag(t, "--delete") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git notes remove/prune：删除 notes。
		if len(argv) >= 3 && argv[1] == "notes" {
			switch argv[2] {
			case "remove", "prune":
				return argvTargets(argv[3:]), true
			}
		}
		// git submodule deinit：移除子模块工作区内容。
		if len(argv) >= 3 && argv[1] == "submodule" {
			if argv[2] == "deinit" {
				return argvTargets(argv[3:]), true
			}
		}
		// git remote set-head -d/-D/--delete：删除远端 HEAD 引用（既有 remote
		// remove/rm/prune 腿在上方逐字保持，本腿只新增 set-head 的删除形态）。
		if len(argv) >= 3 && argv[1] == "remote" && argv[2] == "set-head" {
			for _, t := range argv[2:] {
				if isShortFlag(t) && strings.ContainsAny(t[1:], "dD") {
					return argvTargets(argv[2:]), true
				}
				if hasLongFlag(t, "--delete") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// 子命令删除腿（0.18.80，GITDISCARD-1 补齐）：只收紧不放松（fail-closed）。
		// 覆盖会不可恢复地丢弃工作区改动、或立即清理/改写历史的 git 形态。
		// 明确不做（本卡边界，避免漂移）：不放松既有 branch -d/-D/--delete（含组合
		// 短旗标）；不把 rebase / commit --amend / tag -f|--force / push --force|
		// --force-with-lease|+refspec 纳入（历史/远端改写通常可由 ORIG_HEAD/reflog
		// 回滚或属正常高频操作，push --force 若要管控应另立远端历史改写规则，不并入
		// 删除闸）；不纳入 config --unset/--remove-section（配置键变更非数据/对象
		// 删除）；不纳入 stash apply/save/push/list/show/branch/create/store、repack -d、
		// update-index（非删除/无数据丢失/索引可重建）。
		// 已知残余缺口（未覆盖，不在文档里伪装成已覆盖）：bfg（通常经 java -jar
		// bfg.jar 调用）、git lfs prune（嵌套二进制/缓存维护）、无 "--" 的
		// git checkout <path>（argv 无法可靠区分分支名与路径名）、命令替换/反引号
		// 内的 git（未做 shell 展开解析）、git alias 间接调用。
		// git restore：默认形态、--worktree/-W、--source/-s 及组合形态覆盖工作区
		// 内容 ⇒ 判删除；唯一例外是「纯索引」形态（只取消暂存，不丢工作区内容）：
		// 仅当存在 --staged 或含大写 S 的短旗标 bundle，且不存在 --worktree 或含
		// 大写 W 的短旗标 bundle、也不存在 --source/-s（小写 s 是 --source 不是
		// --staged）时才放行；任何拿不准的形态一律判删除（fail-closed）。
		// GITDISCARD-2（0.18.81）：旗标扫描必须在第一个 "--" 处停止——git 语义是
		// "--" 之后的全部 token 都是 pathspec，不是旗标。误把 "--" 之后的 token
		// 当旗标，会让「恢复名为 -S/--staged 的工作区文件」（git restore -- -S /
		// git restore -- --staged）被误判成纯索引形态而绕过删除闸（真实行为是用
		// 索引覆盖工作区同名文件，未提交改动不可恢复丢失）。也不能「出现 -- 就
		// 无条件判删除」：git restore --staged -- x 仍是纯索引形态（只取消暂存，
		// 不丢工作区内容），必须继续放行，故截断旗标扫描区间而非整体判删除。
		// 目标提取沿用 argvTargets(argv[2:])（含 "--" 之后的 pathspec，保持不变）。
		if len(argv) >= 2 && argv[1] == "restore" {
			staged, worktree, source := false, false, false
			flagArgs := argv[2:]
			for idx, t := range argv[2:] {
				if t == "--" {
					flagArgs = argv[2 : 2+idx]
					break
				}
			}
			for _, t := range flagArgs {
				if isShortFlag(t) {
					if strings.ContainsRune(t[1:], 'S') {
						staged = true
					}
					if strings.ContainsRune(t[1:], 'W') {
						worktree = true
					}
					if strings.ContainsRune(t[1:], 's') {
						source = true
					}
					continue
				}
				if hasLongFlag(t, "--staged") {
					staged = true
				}
				if hasLongFlag(t, "--worktree") {
					worktree = true
				}
				if hasLongFlag(t, "--source") {
					source = true
				}
			}
			if !(staged && !worktree && !source) {
				return argvTargets(argv[2:]), true
			}
		}
		// git checkout：只认三种丢弃工作区/强制的形态——任一 token 恰为 "--"
		// （git checkout -- <path> / git checkout HEAD -- <path>）、任一 token 恰为
		// -f / --force、或任一位置参数（非旗标）恰为 "."（git checkout .）。普通切
		// 分支绝不判删除；不对短旗标做含 f 的宽泛匹配（-bfeature 的分支名可能含 f），
		// 位置参数扫描避开 -b/-B/--orphan 等带值旗标吃掉的取值。
		if len(argv) >= 2 && argv[1] == "checkout" {
			for _, t := range argv[2:] {
				if t == "--" || t == "-f" || t == "--force" {
					return argvTargets(argv[2:]), true
				}
			}
			for i := 2; i < len(argv); i++ {
				t := argv[i]
				if t == "--" {
					break
				}
				if strings.HasPrefix(t, "-") && t != "-" {
					if t == "-b" || t == "-B" || t == "--orphan" || t == "--conflict" || t == "--pathspec-from-file" {
						i++ // 跳过带值旗标的取值
					}
					continue
				}
				if t == "." {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git switch：仅 -f / --force / --discard-changes 判删除（强制切换/丢弃
		// 工作区改动）；普通 switch <branch> 与 switch -c <new> 不判删除。
		if len(argv) >= 2 && argv[1] == "switch" {
			for _, t := range argv[2:] {
				if t == "-f" || hasLongFlag(t, "--force") || hasLongFlag(t, "--discard-changes") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git gc：只闸「立即清理」形态——出现 --prune 长旗标本身、--prune=… 或其
		// 唯一前缀缩写时判删除；git gc / git gc --auto / git gc --aggressive 默认
		// 受 gc.pruneExpire 宽限期保护，属常规维护，不判删除（避免把常规维护全拦下）。
		if len(argv) >= 2 && argv[1] == "gc" {
			for _, t := range argv[2:] {
				if hasLongFlag(t, "--prune") {
					return argvTargets(argv[2:]), true
				}
			}
		}
		// git prune：无条件判删除（与 clean 同款口径；显式对象清理，agent 极少
		// 用于常规维护，-n 演练形态也按删除处理更保守）。
		if len(argv) >= 2 && argv[1] == "prune" {
			return argvTargets(argv[2:]), true
		}
		// git reflog expire/delete：无条件判删除。reflog 是找回旧提交的唯一恢复
		// 路径，expire 的日期解析正是漏判藏身处；代价是 reflog expire --expire=90.days
		// 这类维护也要走一次审批（接受该取舍）。其它 reflog 子命令（如 show）不判删除。
		if len(argv) >= 3 && argv[1] == "reflog" {
			switch argv[2] {
			case "expire", "delete":
				return argvTargets(argv[3:]), true
			}
		}
		// git filter-branch / filter-repo：无条件判删除（历史重写工具）。
		// filter-branch 默认保留 refs/original，filter-repo 会移除备份引用，风险更高；
		// 两者都会重写历史，故一律纳入删除审批闸。
		if len(argv) >= 2 && (argv[1] == "filter-branch" || argv[1] == "filter-repo") {
			return argvTargets(argv[2:]), true
		}
	case "git-filter-repo":
		// 独立二进制 git-filter-repo（cmdBase 按路径基名归一，/usr/local/bin/
		// git-filter-repo 同样命中）：与 git filter-repo 是两条不同调用路径，
		// 只补前者会留等价绕过，无条件判删除。
		return argvTargets(argv[1:]), true
	case "kubectl":
		if len(argv) >= 2 && argv[1] == "delete" {
			return argvTargets(argv[2:]), true
		}
	case "terraform":
		if len(argv) >= 2 && argv[1] == "destroy" {
			return argvTargets(argv[2:]), true
		}
	case "helm":
		if len(argv) >= 2 && (argv[1] == "uninstall" || argv[1] == "delete") {
			return argvTargets(argv[2:]), true
		}
	case "docker":
		if len(argv) >= 2 && (argv[1] == "rm" || argv[1] == "rmi") {
			return argvTargets(argv[2:]), true
		}
	}
	return nil, false
}

// argvTargets 提取目标参数：跳过旗标（-x / --xx），"--" 之后的全部算目标
// （rm -- -f 这类以连字符开头的文件名）。
func argvTargets(args []string) []string {
	var out []string
	past := false
	for _, a := range args {
		if !past {
			if a == "--" {
				past = true
				continue
			}
			if strings.HasPrefix(a, "-") && a != "-" {
				continue
			}
		}
		if strings.TrimSpace(a) != "" {
			out = append(out, a)
		}
	}
	return out
}

// splitShellChain 按 ; && || | 换行 切分命令链；引号内的分隔符不算。
// 引号不闭合 → ok=false（不能解析）。
func splitShellChain(s string) ([]string, bool) {
	var segments []string
	var cur strings.Builder
	sq, dq := false, false // 单引号 / 双引号状态
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '\'' && !dq:
			sq = !sq
			cur.WriteRune(r)
		case r == '"' && !sq:
			dq = !dq
			cur.WriteRune(r)
		case r == '\\' && i+1 < len(runes) && dq:
			// 双引号内的转义：原样保留两个字符。
			cur.WriteRune(r)
			i++
			cur.WriteRune(runes[i])
		case !sq && !dq && r == ';':
			segments = append(segments, cur.String())
			cur.Reset()
		case !sq && !dq && r == '|':
			// | 或 ||（下一个也是 | 时吞掉第二个）。
			if i+1 < len(runes) && runes[i+1] == '|' {
				i++
			}
			segments = append(segments, cur.String())
			cur.Reset()
		case !sq && !dq && r == '&':
			// && 或单独 &（后台执行，也算分隔）。
			if i+1 < len(runes) && runes[i+1] == '&' {
				i++
			}
			segments = append(segments, cur.String())
			cur.Reset()
		case !sq && !dq && (r == '\n' || r == '\r'):
			segments = append(segments, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	if sq || dq {
		return nil, false
	}
	segments = append(segments, cur.String())
	return segments, true
}

// tokenizeArgv 把一段命令切成 argv（引号感知：引号内空白不切分；引号
// 本身不进入 token）。返回 nil 表示引号不闭合（不能解析）。
func tokenizeArgv(seg string) []string {
	var out []string
	var cur strings.Builder
	started := false
	sq, dq := false, false
	runes := []rune(seg)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '\'' && !dq:
			sq = !sq
			started = true
		case r == '"' && !sq:
			dq = !dq
			started = true
		case r == '\\' && i+1 < len(runes) && !sq:
			cur.WriteRune(runes[i+1])
			i++
			started = true
		case !sq && !dq && isSpaceRune(r):
			if started {
				out = append(out, cur.String())
				cur.Reset()
				started = false
			}
		default:
			cur.WriteRune(r)
			started = true
		}
	}
	if sq || dq {
		return nil
	}
	if started {
		out = append(out, cur.String())
	}
	return out
}

func isSpaceRune(r rune) bool {
	return r == ' ' || r == '\t' || r == '\v' || r == '\f'
}

// ---------- SQL：前导关键字（剥注释/空白后取首词） ----------

// sqlDeleteKeywords 是前导关键字即删除/销毁的 SQL 语句。
var sqlDeleteKeywords = []string{"DELETE", "TRUNCATE", "DROP"}

// classifySQL 剥掉前导注释与空白后按首词识别 DELETE/TRUNCATE/DROP，
// 并尽力提取表/对象名。hit=false 表示非删除语句（调用方回落元数据）。
func classifySQL(text string) ([]string, bool) {
	stmt := stripSQLLeading(text)
	if stmt == "" {
		return nil, false
	}
	upper := strings.ToUpper(stmt)
	for _, kw := range sqlDeleteKeywords {
		if !strings.HasPrefix(upper, kw) {
			continue
		}
		rest := strings.TrimSpace(stmt[len(kw):])
		if rest == "" {
			return nil, true // DELETE（无 FROM 的形态罕见，仍按删除）
		}
		return sqlTargets(rest), true
	}
	return nil, false
}

// stripSQLLeading 剥掉语句前导空白与 -- / /* */ 注释，返回实语句起点。
func stripSQLLeading(text string) string {
	s := strings.TrimSpace(text)
	for {
		switch {
		case strings.HasPrefix(s, "--"):
			if idx := strings.IndexByte(s, '\n'); idx >= 0 {
				s = strings.TrimSpace(s[idx+1:])
				continue
			}
			return ""
		case strings.HasPrefix(s, "/*"):
			if idx := strings.Index(s, "*/"); idx >= 0 {
				s = strings.TrimSpace(s[idx+2:])
				continue
			}
			return ""
		default:
			return s
		}
	}
}

// sqlTargets 尽力提取 SQL 目标：跳过 TABLE/INDEX/DATABASE 等 DDL 关键字
// 与 FROM，取首个标识符；DELETE FROM users 取 users。
func sqlTargets(rest string) []string {
	fields := strings.Fields(rest)
	skip := map[string]bool{
		"FROM": true, "TABLE": true, "INDEX": true, "DATABASE": true,
		"SCHEMA": true, "VIEW": true, "ONLY": true, "IF": true, "EXISTS": true,
	}
	for _, f := range fields {
		fu := strings.ToUpper(strings.Trim(f, "\"'`;(),"))
		if skip[fu] {
			continue
		}
		name := strings.Trim(f, "\"'`;(),")
		if name != "" && !strings.HasPrefix(name, "-") {
			return []string{name}
		}
	}
	return nil
}

// ---------- HTTP：方法 + 语义等价删除 endpoint ----------

// httpDeletePathMarkers 是 URL 路径/查询上语义等价删除的标记（结构性
// 匹配：路径段或查询键等于标记，不是全文 strings.Contains）。
var httpDeletePathMarkers = []string{"delete", "force_delete", "destroy", "purge"}

// classifyHTTP 识别 DELETE 方法与语义等价删除 endpoint。hit=false 表示
// 非删除（调用方回落元数据）。
func classifyHTTP(fields map[string]json.RawMessage) ([]string, bool) {
	var method, url string
	if raw, ok := fields["method"]; ok {
		_ = json.Unmarshal(raw, &method)
	}
	if raw, ok := fields["url"]; ok {
		_ = json.Unmarshal(raw, &url)
	}
	if strings.EqualFold(strings.TrimSpace(method), "DELETE") {
		return []string{url}, true
	}
	// 语义等价 endpoint：路径段或查询键精确等于删除标记（POST /users/delete）。
	lower := strings.ToLower(url)
	if lower == "" {
		return nil, false
	}
	path := lower
	if idx := strings.IndexAny(path, "?#"); idx >= 0 {
		query := path[idx+1:]
		path = path[:idx]
		for _, kv := range strings.FieldsFunc(query, func(r rune) bool { return r == '&' || r == ';' }) {
			for _, p := range httpDeletePathMarkersMatch() {
				if strings.HasPrefix(kv, p) {
					return []string{url}, true
				}
			}
		}
	}
	for _, seg := range strings.FieldsFunc(path, func(r rune) bool { return r == '/' }) {
		for _, m := range httpDeletePathMarkers {
			if seg == m {
				return []string{url}, true
			}
		}
	}
	return nil, false
}

// httpDeletePathMarkersMatch 返回查询键前缀匹配用的 "delete=" 形态标记。
func httpDeletePathMarkersMatch() []string {
	out := make([]string, 0, len(httpDeletePathMarkers))
	for _, m := range httpDeletePathMarkers {
		out = append(out, m+"=")
	}
	return out
}
