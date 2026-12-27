package actionpolicy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/internal/shellcmd"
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

	if text, ok := textField(input, shellTextKeys); ok {
		// Shell 形态覆盖判定：能解析按完整操作识别，不能解析按 execute。
		cls, ts := classifyShell(text)
		if cls != "" {
			class = cls
			targets = ts
		}
		return finalize(class, targets)
	}
	if text, ok := textField(input, sqlTextKeys); ok {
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

// textField 从输入 JSON 顶层取命令/查询文本字段，与执行侧
// third_party/norma/tool/bash.go 的 json.Unmarshal 到结构体口径对齐
// （结构体字段匹配 strings.EqualFold 大小写折叠、后值覆盖）。
// 与 internal/sodpolicy/baseline.go:381-436 commandField 同口径：用
// Token 流逐键解码（含 \uXXXX 转义等价键），按 strings.EqualFold 折叠
// 统计所有匹配 keys 的顶层键；重复折叠键（≥2）fail-closed 返回「原文 +
// 全部折叠键解码值」复合串交 classifyShell/classifySQL 严格识别，绝不
// 按执行侧规则挑后值或按精确小写键漏掉仅大写/转义形态的字段。
// 非 JSON / 无匹配键 / 单键非字符串或空白时返回 "", false（回落元数据）。
func textField(raw json.RawMessage, keys []string) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return "", false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return "", false
	}
	var values []string // 每个折叠键的解码字符串值（非字符串记空串，保留计数）
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return "", false
		}
		key, ok := kt.(string)
		if !ok {
			return "", false
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return "", false
		}
		for _, want := range keys {
			if !strings.EqualFold(key, want) {
				continue
			}
			var s string
			if json.Unmarshal(val, &s) != nil {
				s = ""
			}
			values = append(values, s)
			break
		}
	}
	if _, err := dec.Token(); err != nil { // 消费闭合 '}'
		return "", false
	}
	if len(values) == 0 {
		return "", false
	}
	if len(values) > 1 {
		// fail-closed：原文 + 每个大小写折叠键的解码值，保证所有命令段都进
		// 破坏扫描（覆盖键与值同时转义的情形）。
		var b strings.Builder
		b.Write(raw)
		for _, s := range values {
			if strings.TrimSpace(s) != "" {
				b.WriteByte('\n')
				b.WriteString(s)
			}
		}
		return b.String(), true
	}
	if strings.TrimSpace(values[0]) == "" {
		return "", false
	}
	return values[0], true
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

// shellControlKeywords 是命令链中的控制流/分组关键字：段首出现时其后才是
// 真命令（如 "do git branch -D x"、"if rm f; then ..."），剥掉后再按 argv 判。
var shellControlKeywords = map[string]bool{
	"!": true, "{": true, "}": true, "(": true, ")": true,
	"if": true, "then": true, "else": true, "elif": true, "fi": true,
	"for": true, "while": true, "until": true, "do": true, "done": true,
	"case": true, "esac": true, "select": true, "in": true,
}

// isShortFlag 报告 t 是否为可含合并短旗标的短旗（单个 "-" 开头且不是 "--"）。
func isShortFlag(t string) bool {
	return len(t) >= 2 && t[0] == '-' && t[1] != '-'
}

// cmdBase 取路径基名（shell 文本一律 POSIX 路径，/ 分隔），并剥掉子 Shell/
// 分组括号与语句结尾符（(git branch -D main) ≡ git branch -D main）。
func cmdBase(p string) string {
	if idx := strings.LastIndexByte(p, '/'); idx >= 0 {
		p = p[idx+1:]
	}
	return strings.Trim(p, "(){};!")
}

// envSplitBodies 抽出 env -S / --split-string 展开的命令串（可夹 VAR=value
// 与 sudo/nice 之外的已知包装前缀）。env -S 'git branch -D main' 仅剥 env
// 前缀会把命令留在字符串参数里，必须先把展开串按命令链递归判定（P1-4）。
func envSplitBodies(argv []string) []string {
	for j := 0; j < len(argv); j++ {
		base := cmdBase(argv[j])
		if isEnvAssignment(argv[j]) || shellControlKeywords[base] {
			continue
		}
		if base != "env" {
			break // 已到真实命令，不再向后找 env
		}
		for k := j + 1; k < len(argv); k++ {
			opt := argv[k]
			if opt == "--" {
				return nil
			}
			if opt == "-S" || (isShortFlag(opt) && strings.ContainsRune(opt[1:], 'S')) {
				if k+1 < len(argv) {
					return []string{strings.Join(argv[k+1:], " ")}
				}
				return nil
			}
			if opt == "--split-string" {
				if k+1 < len(argv) {
					return []string{strings.Join(argv[k+1:], " ")}
				}
				return nil
			}
			if strings.HasPrefix(opt, "--split-string=") {
				return []string{strings.TrimPrefix(opt, "--split-string=")}
			}
			if opt == "-u" || opt == "-C" || opt == "-P" ||
				opt == "--unset" || opt == "--chdir" {
				k++ // 带值选项
				continue
			}
			if strings.HasPrefix(opt, "--") && strings.ContainsRune(opt, '=') {
				continue
			}
			if !strings.HasPrefix(opt, "-") {
				break // env 之后的真实命令
			}
		}
		return nil
	}
	return nil
}

// classifyShell 解析命令链：按 ; && || | 换行 切分（引号感知），逐段取
// argv 判定。任一段删除 → 整条 delete（targets=删除段参数）；全部段可
// 执行但不删除 → execute（留在执行守卫）；引号不闭合=不能解析 → execute
// （卡面：不能解析的 shell 形态按 EffectExecute 留在执行守卫中处理）。
// STEP3 P1-4：命令替换 $(...) / 反引号内的命令同样会真实执行，抽出后递归
// 判定（echo "$(git branch -D main)" 不得落 ActionExec 直放行）。
// P0-2（A-16）：分段/词法归一改用与执行面一致的 shellcmd.Parse 解码 argv
// （P0-1 增加 ANSI-C $'...' 解码），消除「分类面见 $-D/$git、执行面见
// -D/git」造成的删除闸绕过；解析失败或存在无法安全归一形态时回退完整
// legacy 扫描，并对无法安全还原的 ANSI-C 引用 fail-closed 交删除审批，
// 绝不降级为可直放的 ActionExec。
// 返回 class=="" 表示文本不是可判定的 shell 形态（由调用方回落元数据）。
func classifyShell(text string) (ActionClass, []string) {
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	var targets []string
	deleted := false
	scanArgv := func(argv []string) {
		if len(argv) == 0 {
			return
		}
		if ts, del := classifyArgv(argv); del {
			deleted = true
			targets = append(targets, ts...)
		}
	}

	parsed := shellcmd.Parse(text)
	safe := parsed.OK
	if safe {
		for _, seg := range parsed.Segments {
			if seg.HasSubst || seg.HasHeredoc ||
				(strings.TrimSpace(seg.Raw) != "" && len(seg.Argv) == 0) {
				safe = false
				break
			}
		}
	}
	if parsed.OK {
		// 解码 argv 始终进判定，即使另有段带替换/heredoc 也不丢失已还原的删除腿。
		for _, seg := range parsed.Segments {
			scanArgv(seg.Argv)
		}
	}
	if !safe {
		// 解析失败或含无法安全归一的引用/替换形态：补跑完整 legacy 扫描不漏
		// 任何段；若存在词法层无法安全还原的 ANSI-C 引用，则 fail-closed
		// 交由删除审批（不降级为可被 Tier A 直放的 ActionExec）。
		if segments, ok := splitShellChain(text); ok {
			for _, seg := range segments {
				scanArgv(tokenizeArgv(seg))
			}
		}
		if unresolvedANSICQuote(text, parsed) {
			return ActionDelete, targets
		}
	}
	// 命令替换 / 反引号：外层可以是 echo 等无害命令，内部破坏动作仍真实执行。
	// 每个抽出的命令体严格短于 text，递归必然收敛。
	for _, sub := range extractCommandSubstitutions(text) {
		if cls, ts := classifyShell(sub); cls == ActionDelete {
			deleted = true
			targets = append(targets, ts...)
		}
	}
	if deleted {
		return ActionDelete, targets
	}
	return ActionExec, nil // 含不能解析形态：留在执行守卫
}

// unresolvedANSICQuote 报告文本含 ANSI-C 引用起始 $' 但 shellcmd.Parse 未能
// 安全归一（如 $'...' 不闭合）。执行面可能将其解释成真实的删除旗标或命令名，
// 此时分类面 fail-closed 交删除审批，不降级为可直放类别；Parse 成功则所有
// $'...' 已按执行面同一解码器还原，按解码 argv 判定即可（不误伤双引号内的
// 字面 $'...'）。
func unresolvedANSICQuote(text string, parsed shellcmd.Parsed) bool {
	return !parsed.OK && strings.Contains(text, "$'")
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
	// 与执行面同源的词法归一：对残留的 ANSI-C 引用 token 调用 shellcmd.Parse
	// 取解码词，防止递归/回放路径上的 $'-D' / $'git' 绕过既有删除腿。
	argv = normalizeArgv(argv)
	if len(argv) == 0 {
		return nil, false
	}
	// env -S 字符串展开：展开串中的删除命令真实执行，先按命令链递归判定。
	for _, body := range envSplitBodies(argv) {
		if cls, ts := classifyShell(body); cls == ActionDelete {
			return ts, true
		}
	}
	i := 0
	for i < len(argv) && (isEnvAssignment(argv[i]) ||
		shellWrapperCommands[cmdBase(argv[i])] || shellControlKeywords[cmdBase(argv[i])]) {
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
		// -c 之后的脚本体按命令链递归判定。独立 -c 与合并短旗标（-lc/-xc/
		// -euc 等含 c 的短旗）都真实执行脚本体（STEP3 P1-4）；无脚本体时
		// 按非删除回落（留执行守卫，不宽松放行）。
		for i := 1; i < len(argv); i++ {
			t := argv[i]
			if t != "-c" && !(isShortFlag(t) && strings.ContainsRune(t[1:], 'c')) {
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
	case "eval":
		// eval 把参数重新按 shell 命令链执行，递归判定。
		if len(argv) >= 2 {
			if cls, ts := classifyShell(strings.Join(argv[1:], " ")); cls == ActionDelete {
				return ts, true
			}
		}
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
		// 统一约定：短旗标 = isShortFlag（单个 "-" 开头且不是 "--"）；长旗标支持
		// git 唯一前缀缩写（全写本身或 name 的前缀，且 token 必须以 "--" 开头）。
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

// normalizeArgv 在删除腿判定前对每个含 "$'" 的 token 复用 shellcmd.Parse
// 做词法归一（P0-1 ANSI-C 解码），只替换为单个解码词、不重新按空白切分；
// 解析失败或形态不确定时原样保留 token（交由完整扫描与 fail-closed 兜底），
// 绝不把删除旗标抹平成无害词。
func normalizeArgv(argv []string) []string {
	out := make([]string, len(argv))
	copy(out, argv)
	for i, tok := range out {
		if !strings.Contains(tok, "$'") {
			continue
		}
		p := shellcmd.Parse(tok)
		if !p.OK || len(p.Segments) != 1 {
			continue
		}
		seg := p.Segments[0]
		if seg.HasSubst || seg.HasHeredoc || len(seg.Redirs) != 0 || len(seg.Argv) != 1 {
			continue
		}
		out[i] = seg.Argv[0]
	}
	return out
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
//
// C-SHL-1（0.18.111）：实现已抽到 internal/shellcmd 的 legacy 入口，行为逐字
// 不变；删除语义判定继续用这里，保证零漂移。
func splitShellChain(s string) ([]string, bool) {
	return shellcmd.SplitChainLegacy(s)
}

// tokenizeArgv 把一段命令切成 argv（引号感知：引号内空白不切分；引号
// 本身不进入 token）。返回 nil 表示引号不闭合（不能解析）。
func tokenizeArgv(seg string) []string {
	return shellcmd.TokenizeArgvLegacy(seg)
}

// extractCommandSubstitutions 抽出 shell 文本中运行时会执行的命令替换
// $(...) 与反引号 `...` 的命令体。单引号内是字面文本（不展开，跳过）；
// 双引号内会展开，照常提取。嵌套命令体由 classifyShell 递归调用本函数，
// 每个体严格短于输入，递归收敛（STEP3 P1-4）。
func extractCommandSubstitutions(text string) []string {
	runes := []rune(text)
	var out []string
	sq, dq := false, false
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '\'' && !dq:
			sq = !sq
		case r == '"' && !sq:
			dq = !dq
		case r == '\\' && !sq && i+1 < len(runes):
			i++
		case !sq && r == '$' && i+1 < len(runes) && runes[i+1] == '(':
			if end, body := scanCommandSubstitution(runes, i+2); end > i+1 {
				out = append(out, body)
				i = end
			}
		case !sq && r == '`':
			if end := scanBacktick(runes, i+1); end > i {
				out = append(out, string(runes[i+1:end]))
				i = end
			}
		}
	}
	return out
}

// scanCommandSubstitution 从 "(" 之后找匹配的 ")"（括号/引号感知），
// 返回右括号位置与内部命令体；不闭合返回 -1。
func scanCommandSubstitution(runes []rune, start int) (int, string) {
	depth := 1
	sq, dq := false, false
	for i := start; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == '\'' && !dq:
			sq = !sq
		case r == '"' && !sq:
			dq = !dq
		case r == '\\' && !sq && i+1 < len(runes):
			i++
		case !sq && !dq && r == '(':
			depth++
		case !sq && !dq && r == ')':
			depth--
			if depth == 0 {
				return i, string(runes[start:i])
			}
		}
	}
	return -1, ""
}

// scanBacktick 从反引号之后找配对的闭合反引号（引号外转义跳过）。
func scanBacktick(runes []rune, start int) int {
	for i := start; i < len(runes); i++ {
		if runes[i] == '\\' && i+1 < len(runes) {
			i++
			continue
		}
		if runes[i] == '`' {
			return i
		}
	}
	return -1
}

// ---------- SQL：语句级关键字 + 破坏动词（注释/引号感知） ----------

// sqlDeleteKeywords 是前导关键字即删除/销毁的 SQL 语句。
var sqlDeleteKeywords = []string{"DELETE", "TRUNCATE", "DROP"}

// sqlDMLDDLKeywords 是写改数据的 DDL/DML 前导关键字：出现在多语句的后续
// 语句或 WITH CTE 主语句中时保守升级为删除审批（fail-closed）。
var sqlDMLDDLKeywords = map[string]bool{
	"DELETE": true, "TRUNCATE": true, "DROP": true, "ALTER": true,
	"UPDATE": true, "INSERT": true, "MERGE": true, "REPLACE": true,
	"CREATE": true, "GRANT": true, "REVOKE": true, "CALL": true,
	"VACUUM": true, "COPY": true, "LOAD": true, "ATTACH": true, "DETACH": true,
}

// sqlDestructiveKeywords 是语句任意位置（引号/注释外）出现即判删除的动词。
var sqlDestructiveKeywords = map[string]bool{
	"DELETE": true, "TRUNCATE": true, "DROP": true,
}

// isSQLDeleteKeyword 报告 w 是否为前导即删除的关键字（复用既有清单）。
func isSQLDeleteKeyword(w string) bool {
	for _, kw := range sqlDeleteKeywords {
		if w == kw {
			return true
		}
	}
	return false
}

type sqlToken struct {
	word  string // 大写关键字/标识符（或 ","）
	start int    // 原语句字节偏移
	end   int
	depth int // 括号深度
}

// classifySQL 逐语句识别删除/破坏语义（STEP3 P1-4）：
//  1. 按 ; 切分语句（引号与注释感知，字面量里的 "DROP TABLE" 不算）；
//  2. 任语句首关键字为 DELETE/TRUNCATE/DROP → 删除（保留既有目标提取口径）；
//  3. WITH ... CTE 后主语句为 DDL/DML（含 WITH ... DELETE）→ 删除；
//  4. 语句内引号/注释外出现破坏动词（如 ALTER TABLE t DROP COLUMN c）→ 删除；
//  5. 多语句中 ';' 后的 DDL/DML（如 SELECT 1; DROP TABLE users）→ 删除。
//
// 纯只读查询（SELECT/SHOW/EXPLAIN/WITH ... SELECT）不命中，回落元数据。
func classifySQL(text string) ([]string, bool) {
	var targets []string
	hit, unclosed := false, false
	for idx, raw := range splitSQLStatements(text) {
		stmt := stripSQLLeading(raw)
		if stmt == "" {
			continue
		}
		masked, bad := sqlMask(stmt, true)
		unclosed = unclosed || bad
		toks := sqlTokenize(masked)
		if len(toks) == 0 {
			continue
		}
		first := toks[0].word
		if isSQLDeleteKeyword(first) {
			targets = append(targets, sqlTargets(stmt[toks[0].end:])...)
			hit = true
			continue
		}
		if first == "WITH" {
			if kw, pos, ok := sqlMainAfterCTE(toks); ok && sqlDMLDDLKeywords[kw] {
				targets = append(targets, sqlTargets(stmt[pos:])...)
				hit = true
				continue
			}
		}
		if tok, ok := sqlDestructiveToken(toks); ok {
			targets = append(targets, sqlTargets(stmt[tok.end:])...)
			hit = true
			continue
		}
		if idx > 0 && sqlDMLDDLKeywords[first] {
			targets = append(targets, sqlTargets(stmt[toks[0].end:])...)
			hit = true
			continue
		}
	}
	if hit {
		return targets, true
	}
	if unclosed {
		// 引号/块注释不闭合（跨方言转义歧义，如 MySQL 反斜杠 vs 标准 SQL）：
		// fail-closed 只剥注释后按 word token 再扫破坏动词，宁可多等一次审批。
		masked, _ := sqlMask(text, false)
		if tok, ok := sqlDestructiveToken(sqlTokenize(masked)); ok {
			return sqlTargets(text[tok.end:]), true
		}
	}
	return nil, false
}

// splitSQLStatements 按分号切分 SQL 语句；引号/注释内的分号不切。
func splitSQLStatements(text string) []string {
	masked, _ := sqlMask(text, true)
	var out []string
	start := 0
	for i := 0; i < len(masked); i++ {
		if masked[i] == ';' {
			out = append(out, text[start:i])
			start = i + 1
		}
	}
	return append(out, text[start:])
}

// sqlMask 把字符串字面量、引号标识符与注释内容替换为等长空格，保留原字节
// 偏移——关键字扫描只认掩码后的 token，避免误伤 SELECT 'DROP TABLE' 等文本。
// blankQuotes=false 时只剥注释（用于引号边界不闭合时的 fail-closed 兜底）；
// 返回值第二项报告是否遇到不闭合的引号或块注释。
func sqlMask(s string, blankQuotes bool) (string, bool) {
	b := []byte(s)
	out := make([]byte, len(b))
	copy(out, b)
	blank := func(from, to int) {
		for j := from; j < to && j < len(b); j++ {
			out[j] = ' '
		}
	}
	unclosed := false
	for i := 0; i < len(b); {
		switch {
		case blankQuotes && (b[i] == '\'' || b[i] == '"' || b[i] == '`'):
			q := b[i]
			start := i
			i++
			closed := false
			for i < len(b) {
				if b[i] == '\\' && q != '`' && i+1 < len(b) {
					i += 2
					continue
				}
				if b[i] == q {
					if i+1 < len(b) && b[i+1] == q && q != '`' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				unclosed = true
			}
			blank(start, i)
		case b[i] == '-' && i+1 < len(b) && b[i+1] == '-':
			start := i
			for i += 2; i < len(b) && b[i] != '\n'; i++ {
			}
			blank(start, i)
		case b[i] == '/' && i+1 < len(b) && b[i+1] == '*':
			start := i
			for i += 2; i+1 < len(b) && !(b[i] == '*' && b[i+1] == '/'); i++ {
			}
			if i+1 < len(b) {
				i += 2
			} else {
				unclosed = true
				i = len(b)
			}
			blank(start, i)
		default:
			i++
		}
	}
	return string(out), unclosed
}

// sqlTokenize 从掩码后的 SQL 提取 word token 及原串偏移/括号深度（顶层的 ","
// 单独成 token，供 CTE 列表切分）。
func sqlTokenize(masked string) []sqlToken {
	var out []sqlToken
	depth := 0
	for i := 0; i < len(masked); {
		c := masked[i]
		switch {
		case c == '(':
			depth++
			i++
		case c == ')':
			if depth > 0 {
				depth--
			}
			i++
		case c == ',' && depth == 0:
			out = append(out, sqlToken{word: ",", start: i, end: i + 1, depth: 0})
			i++
		case isSQLWordByte(c):
			start := i
			for i < len(masked) && isSQLWordByte(masked[i]) {
				i++
			}
			out = append(out, sqlToken{word: strings.ToUpper(masked[start:i]), start: start, end: i, depth: depth})
		default:
			i++
		}
	}
	return out
}

func isSQLWordByte(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '$'
}

// sqlMainAfterCTE 跳过 WITH [RECURSIVE] cte AS (...) 列表，返回主语句首个
// 顶层关键字及其结束偏移（CTE 体内 depth>0 的 token 全跳过）。
func sqlMainAfterCTE(toks []sqlToken) (string, int, bool) {
	i := 0
	if i >= len(toks) || toks[i].word != "WITH" {
		return "", 0, false
	}
	i++
	if i < len(toks) && toks[i].word == "RECURSIVE" {
		i++
	}
	for i < len(toks) && toks[i].depth == 0 {
		i++ // CTE 名（列名清单在 depth>0 已跳过）
		for i < len(toks) && toks[i].depth > 0 {
			i++ // 列名清单 / AS (...) 查询体
		}
		for i < len(toks) && toks[i].depth == 0 &&
			(toks[i].word == "AS" || toks[i].word == "NOT" || toks[i].word == "MATERIALIZED") {
			i++
		}
		for i < len(toks) && toks[i].depth > 0 {
			i++
		}
		if i < len(toks) && toks[i].depth == 0 && toks[i].word == "," {
			i++
			continue
		}
		break
	}
	if i < len(toks) && toks[i].depth == 0 {
		return toks[i].word, toks[i].end, true
	}
	return "", 0, false
}

// sqlDestructiveToken 返回首个破坏性动词 token（引号/注释外）。
func sqlDestructiveToken(toks []sqlToken) (sqlToken, bool) {
	for _, t := range toks {
		if sqlDestructiveKeywords[t.word] {
			return t, true
		}
	}
	return sqlToken{}, false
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
		"COLUMN": true, "CONSTRAINT": true, "KEY": true, "TEMPORARY": true,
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
