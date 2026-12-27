package shellcmd

// C-RO-1（0.18.113）：只读判定器。两层谓词，用途不同：
//   - ReadOnly：严格白名单。用于「能否跳过破坏性硬拒扫描」——不明形态一律 false。
//   - NoWriteSurface：已知只读头走白名单；未知头回退到写指示符正则（保守）。
//     用于「出界路径是否只是看一眼」的豁免。
//
// 两者共享硬前提：解析失败、含命令替换/heredoc、输出重定向到非 /dev/null 且
// 非 fd 复制，一律拒绝豁免。

import (
	"path"
	"regexp"
	"strings"
)

// cmdWriteIndicator 是写指示符的保守扫描（与判定语义同源的最小副本：
// 本包不能依赖 internal/sod，否则成环）。
var cmdWriteIndicator = regexp.MustCompile(`(?:^|[;&|]\s*|sudo\s+|nohup\s+)(?:>{1,2}|tee|mv|cp|ln|rm|shred|dd|chmod|chown|truncate)|(?:rm|shred|dd|chmod|chown)`)

// pureReadOnly 是无需附加条件即只读的命令（含常见包装后的 argv[0]）。
var pureReadOnly = map[string]bool{
	"ls": true, "cat": true, "head": true, "tail": true, "wc": true, "stat": true,
	"file": true, "strings": true, "od": true, "hexdump": true, "md5sum": true,
	"sha1sum": true, "sha256sum": true, "sha512sum": true, "cut": true, "tr": true,
	"nl": true, "column": true, "paste": true, "join": true, "comm": true, "cmp": true,
	"diff": true, "rev": true, "tac": true, "fold": true, "expand": true,
	"unexpand": true, "fmt": true, "jq": true, "grep": true, "egrep": true,
	"fgrep": true, "rg": true, "pwd": true, "echo": true, "printf": true,
	"true": true, "false": true, "test": true, "[": true, "expr": true,
	"id": true, "whoami": true, "uname": true, "hostname": true,
	"env": true, "printenv": true, "which": true, "type": true, "cd": true,
	"pushd": true, "popd": true, "dirname": true, "basename": true,
	"realpath": true, "readlink": true, "seq": true, "tty": true, "sleep": true,
	"ps": true, "ss": true, "netstat": true, "lsof": true, "dig": true,
	"host": true, "nslookup": true, "whois": true,
}

// shellWrappers 是剥掉后继续判定内层命令的包装器（与 actionpolicy 同口径的最小集）。
var shellWrappers = map[string]bool{
	"sudo": true, "env": true, "command": true, "nohup": true, "time": true, "timeout": true, "nice": true,
}

// isEnvAssignment 报告 token 形如 NAME=value。
func isEnvAssignment(tok string) bool {
	i := strings.IndexByte(tok, '=')
	if i <= 0 {
		return false
	}
	for _, r := range tok[:i] {
		if !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// stripWrappers 剥掉前置赋值与包装器，返回内层 argv。
func stripWrappers(argv []string) []string {
	for len(argv) > 0 {
		if isEnvAssignment(argv[0]) {
			argv = argv[1:]
			continue
		}
		if shellWrappers[argv[0]] && len(argv) > 1 {
			argv = argv[1:]
			// timeout 的第一个参数是时长。
			if len(argv) > 1 && regexp.MustCompile(`^\d+[smhd]?$`).MatchString(argv[0]) {
				argv = argv[1:]
			}
			continue
		}
		break
	}
	return argv
}

// hasFlag 报告 argv 里是否出现任一旗标（含 --x=y 形态的前缀匹配）。
func hasFlag(argv []string, flags ...string) bool {
	for _, a := range argv[1:] {
		for _, f := range flags {
			if a == f || strings.HasPrefix(a, f+"=") {
				return true
			}
		}
	}
	return false
}

// ReadOnly 报告整条命令是否严格只读。reason 说明拒绝原因（只用于日志）。
func ReadOnly(cmd string) (bool, string) {
	p := Parse(cmd)
	if !p.OK {
		return false, "parse_failed"
	}
	for _, seg := range p.Segments {
		// P0-1 词法层：ANSI-C 引用 $'...' 的解码与执行面 bash -c 对齐后，
		// 仍在词法层一律 fail-closed（ansi_c_quoting），不放宽任何既有只读形态。
		if seg.HasAnsiC {
			return false, "ansi_c_quoting"
		}
		argv := stripWrappers(seg.Argv)
		if len(argv) == 0 {
			// A14-P0：空 argv 段（未闭合引号/命令替换/heredoc）同样须过替换与
			// heredoc 硬前提，与 NoWriteSurface :309-311 同口径，避免假只读。
			if seg.HasSubst || seg.HasHeredoc {
				return false, "command_substitution"
			}
			if len(seg.Redirs) > 0 {
				if ok, why := redirsHarmless(seg.Redirs); !ok {
					return false, why
				}
			}
			continue
		}
		if seg.HasSubst {
			return false, "command_substitution"
		}
		if seg.HasHeredoc {
			return false, "heredoc"
		}
		if ok, why := redirsHarmless(seg.Redirs); !ok {
			return false, why
		}
		if ok, why := readonlyArgv(argv); !ok {
			return false, why
		}
	}
	return true, ""
}

// knownCommand 报告 argv[0] 是否是本判定器认识的命令（无论当前参数是否只读）。
func knownCommand(head string) bool {
	if pureReadOnly[head] {
		return true
	}
	switch head {
	case "date", "sort", "uniq", "tree", "xxd", "sed", "awk", "find", "git", "tar", "unzip":
		return true
	}
	return false
}

// jqDangerousFlags 是会让 jq 从文件/参数列表/库目录加载程序或数据的旗标；
// 出现任一即 fail-closed 非只读（P1-1：jq -n -f /dev/stdin 绕过；
// A-P1-3：补 --run-tests 执行 jq 测试文件与 -L 长别名 --library-path 加载模块）。
var jqDangerousFlags = []string{
	"--from-file", "--from_file", "--args", "--jsonargs", "--slurpfile", "--argfile", "--rawfile",
	"--run-tests", "--library-path",
}

// jqSafeLongFlags 是 jq 明确无执行/文件加载语义的长旗白名单；
// 名单外（含未知长旗与 getopt 唯一缩写）一律 fail-closed 视作危险旗标。
var jqSafeLongFlags = map[string]bool{
	"--compact-output": true, "--color-output": true, "--monochrome-output": true,
	"--ascii-output": true, "--raw-output": true, "--join-output": true,
	"--slurp": true, "--null-input": true, "--exit-status": true,
	"--sort-keys": true, "--tab": true, "--indent": true,
	"--unbuffered": true, "--seq": true, "--stream": true,
	"--raw-input": true, "--arg": true, "--argjson": true,
}

func jqSafeShortFlags(a string) bool {
	for _, r := range a[1:] {
		switch r {
		case 'n', 'e', 's', 'r', 'j', 'c', 'S', 'C', 'M', 'a', 'R':
		default:
			return false
		}
	}
	return true
}

// jqDangerousFlagsPresent 检查 jq 旗标（含 --flag=value、getopt 缩写与短旗组合 -nf/-Ldir）。
func jqDangerousFlagsPresent(argv []string) bool {
	for _, a := range argv[1:] {
		if !strings.HasPrefix(a, "-") || a == "-" {
			continue
		}
		if strings.HasPrefix(a, "--") {
			name := a
			if i := strings.IndexByte(a, '='); i >= 0 {
				name = a[:i]
			}
			for _, f := range jqDangerousFlags {
				if name == f || strings.HasPrefix(name, f) || strings.HasPrefix(f, name) {
					return true
				}
			}
			if !jqSafeLongFlags[name] {
				return true // 未知长旗：fail-closed
			}
			continue
		}
		// 短旗组合或紧贴参数：-f / -f/dev/stdin / -nf / -L / -Ldir。
		if !jqSafeShortFlags(a) {
			return true
		}
	}
	return false
}

// jqProgramDangerous 对 jq 程序体做 fail-closed 扫描：system/input/@uri/env/
// $ENV/load/source/include/import 等内建可执行命令、读文件或外联，以及
// -f/--from-file/--args/--jsonargs/--slurpfile/-L/--run-tests/--library-path
// 等外部程序输入旗标与未知长旗，命中即不判严格只读，交上层锁定基线与拦截规则
// 完整扫描（闭合 jq -n 'system("iptables -F")'、jq -n -f /dev/stdin 与
// jq --run-tests / --library-path 绕过）。
func jqProgramDangerous(argv []string) bool {
	if jqDangerousFlagsPresent(argv) {
		return true
	}
	danger := []string{
		"system", "input", "@uri", "@base64d", "env", "$ENV", "builtins",
		"load", "source", "include", "import", "debug", "stderr", "halt", "halt_error", "error",
		"getpath", "paths", "input_line_number", "input_filename",
	}
	for _, arg := range argv[1:] {
		// A-P1-3：已知无害选项名可跳过；`-` 开头的未知长旗不跳过，
		// 直接保守判危险（结合 jqDangerousFlagsPresent 的双重守门）。
		if strings.HasPrefix(arg, "--") {
			name := arg
			if i := strings.IndexByte(arg, '='); i >= 0 {
				name = arg[:i]
			}
			if !jqSafeLongFlags[name] {
				return true
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && len(arg) > 1 && jqSafeShortFlags(arg) {
			continue
		}
		low := strings.ToLower(arg)
		for _, word := range danger {
			if strings.Contains(low, word) {
				return true
			}
		}
	}
	return false
}

// scriptRuntimes 是能执行任意代码的解释器与 shell；对它们的内联代码参数做
// 写/执行面保守扫描，避免 ClassBenign 无写面快路径误放行（A-P2-2）。
var scriptRuntimes = map[string]bool{
	"sh": true, "bash": true, "dash": true, "zsh": true, "ksh": true, "csh": true, "tcsh": true, "fish": true,
	"python": true, "python2": true, "python2.7": true, "python3": true,
	"python3.9": true, "python3.10": true, "python3.11": true, "python3.12": true, "python3.13": true,
	"pypy": true, "pypy3": true,
	"ruby": true, "perl": true, "php": true, "node": true, "nodejs": true, "deno": true, "bun": true,
	"lua": true, "luajit": true, "tclsh": true, "rscript": true, "pwsh": true, "powershell": true,
}

// versionedScriptRuntimeRe 覆盖固定名单之外的版本化解释器（python3.14、
// ruby3.3、perl5.38、php8.4、node22、lua5.4、rscript4.4 等）：名单式枚举
// 无法穷尽补丁/未来版本，凡命中一律进入内联代码写面保守扫描（A-P2-3）。
// 纯读形态（python3.14 -c "print(1)"）仍按既有 scriptWriteRe 口径判无写面，
// 仅收紧不新增放行。
var versionedScriptRuntimeRe = regexp.MustCompile(
	`^(?:python|pypy|ruby|perl|php|node|nodejs|deno|bun|lua|luajit|tclsh|rscript|pwsh|powershell|sh|bash|dash|zsh|ksh|csh|tcsh|fish)[0-9.]*$`)

func isScriptRuntime(head string) bool {
	head = strings.ToLower(path.Base(head))
	return scriptRuntimes[head] || versionedScriptRuntimeRe.MatchString(head)
}

// scriptWriteRe 是解释器内联代码（-c/-e/-r）的写/执行面保守扫描：
// open(..., "w") / .write( / 文件删除改名 / 子进程与动态执行 API 命中即
// 判存在写面（fail-closed，不放宽任何既有只读放行）。
var scriptWriteRe = regexp.MustCompile(`(?i)(?:\bopen\s*\([^)]*["'][wax+]|` +
	`\.(?:write|writelines|write_text|write_bytes|writeFile|writeFileSync|appendFile|appendFileSync|truncate)\s*\(|` +
	`\b(?:file_put_contents|fopen|fwrite|unlink|rmtree|makedirs|symlink|os\.remove|os\.rename|os\.replace|` +
	`os\.chmod|os\.chown|os\.system|os\.popen|subprocess|Popen|exec|eval|__import__|importlib)\b)`)

// scriptCodeRedirectRe 对内联代码里的 shell 重定向（>/>>）、tee 与管道写
// 做保守识别：命中即判有写面（NoWriteSurface 返回 false，阻断误判为无写面），
// 只收紧、不新增放行（A-P2-2）。
var scriptCodeRedirectRe = regexp.MustCompile(`(?i)(?:>{1,2}|\btee\b|\|)`)

// scriptWriteSurface 报告解释器内联代码（含 -c/-e/-r 紧贴形态）是否含写/执行面。
func scriptWriteSurface(argv []string) bool {
	if len(argv) == 0 || !isScriptRuntime(argv[0]) {
		return false
	}
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		var code string
		switch {
		case a == "-c" || a == "-e" || a == "-r":
			if i+1 < len(argv) {
				code = argv[i+1]
			}
		case (strings.HasPrefix(a, "-c") || strings.HasPrefix(a, "-e") || strings.HasPrefix(a, "-r")) && len(a) > 2:
			code = a[2:]
		}
		if code == "" {
			continue
		}
		if scriptWriteRe.MatchString(code) || scriptCodeRedirectRe.MatchString(code) ||
			cmdWriteIndicator.MatchString("; "+strings.TrimSpace(code)) {
			return true
		}
	}
	return false
}

// NoWriteSurface 报告命令是否没有写面：已知只读头一律放行，已知命令但当前
// 参数不满足只读条件一律拒绝，未知头回退写指示符扫描。
func NoWriteSurface(cmd string) (bool, string) {
	p := Parse(cmd)
	if !p.OK {
		return false, "parse_failed"
	}
	for _, seg := range p.Segments {
		// 与 ReadOnly 同口径：HasAnsiC 段一律 fail-closed，不进只读 argv 快路径。
		if seg.HasAnsiC {
			return false, "ansi_c_quoting"
		}
		argv := stripWrappers(seg.Argv)
		if len(argv) == 0 {
			// P2-6：空 argv 段（纯重定向/替换/heredoc）同样过写面检查。
			if seg.HasSubst || seg.HasHeredoc {
				return false, "command_substitution"
			}
			if ok, why := redirsHarmless(seg.Redirs); !ok {
				return false, why
			}
			continue
		}
		if ok, _ := readonlyArgv(argv); ok {
			// A10-P2：只读 argv 快路径同样受替换/heredoc 硬前提约束（与 ReadOnly :106-111
			// 及本函数 :309-311 同口径），否则 `cat /etc/hosts $(touch /tmp/pwn)` 会被判
			// 无写面，使出界写绕过分类。
			if seg.HasSubst || seg.HasHeredoc {
				return false, "command_substitution"
			}
			// A9-P1：只读 argv 快路径不得绕过重定向写面检查（与 ReadOnly :112-114 同序），
			// 否则 `cat /etc/hosts >&/tmp/pwn` 等会先 continue 跳过 :334-339 的 redirsHarmless。
			if ok, why := redirsHarmless(seg.Redirs); !ok {
				return false, why
			}
			continue
		}
		if scriptWriteSurface(argv) {
			return false, "script_write_surface"
		}
		if knownCommand(argv[0]) {
			return false, "known_command_write_surface"
		}
		if seg.HasSubst || seg.HasHeredoc {
			return false, "command_substitution"
		}
		if ok, why := redirsHarmless(seg.Redirs); !ok {
			return false, why
		}
		if cmdWriteIndicator.MatchString("; " + strings.TrimSpace(seg.Raw)) {
			return false, "write_indicator"
		}
	}
	return true, ""
}

// redirsHarmless 只允许 /dev/null 与 fd 复制（>&N）；`>&file` 是真实写文件，
// 与 enhanced.go IsHarmlessRedirTarget 同口径，不豁免。
func redirsHarmless(redirs []Redir) (bool, string) {
	for _, rd := range redirs {
		switch rd.Op {
		case ">&":
			// 仅 fd 复制/关闭（2>&1 / >&2 / >&-）无害；>&/tmp/x 判非只读。
			if strings.TrimSpace(rd.Target) == "" || !IsHarmlessRedirTarget(rd.Op, rd.Target) {
				return false, "redirect_to_file"
			}
		case ">", ">>", "<":
			if rd.Target == "/dev/null" {
				continue
			}
			return false, "redirect_to_file"
		default:
			return false, "redirect_" + rd.Op
		}
	}
	return true, ""
}

// shortFlagHasO 报告短旗（含组合与 --output 的 getopt 唯一长旗缩写）是否带
// 输出文件旗标 -o。用于 sort/tree 的 -oFILE / --o=FILE / --out=FILE 形态；
// A-P2-1：长旗必须先剥 =value 再判 --output 前缀缩写（否则 --o=/tmp/pwn
// 因含 '/' 不匹配前缀而被判只读），保守拒绝，方向只收紧不新增放行。
func shortFlagHasO(argv []string) bool {
	for _, a := range argv[1:] {
		if strings.HasPrefix(a, "--") {
			name := a
			if i := strings.IndexByte(a, '='); i >= 0 {
				name = a[:i]
			}
			if len(name) >= len("--o") && strings.HasPrefix("--output", name) {
				return true
			}
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 && strings.ContainsRune(a[1:], 'o') {
			return true
		}
	}
	return false
}

// sortSafeLongFlags 是 GNU sort 明确无外部程序执行与出界写面的无值长旗白名单
// （精确匹配，不接受 =value 与 getopt 唯一缩写；未知长旗一律 fail-closed）。
var sortSafeLongFlags = map[string]bool{
	"--ignore-leading-blanks": true, "--dictionary-order": true,
	"--ignore-case": true, "--general-numeric-sort": true,
	"--ignore-nonprinting": true, "--month-sort": true,
	"--human-numeric-sort": true, "--numeric-sort": true,
	"--random-sort": true, "--reverse": true, "--check": true,
	"--stable": true, "--unique": true, "--zero-terminated": true,
	"--debug": true, "--help": true, "--version": true,
}

// sortSafeValueLongFlags 是 GNU sort 明确仅调内存/排序参数、无写面与执行面的
// 带值长旗白名单（A16-P2-2；精确匹配，= 贴值或空格分隔值，均正确消费一个值）。
// --compress-program / --temporary-directory / --output 及其缩写不在此列。
var sortSafeValueLongFlags = map[string]bool{
	"--buffer-size": true, "--parallel": true, "--batch-size": true,
	"--key": true,
}

// sortReadOnly 对 sort 做逐旗白名单判定（A15-P1-1 / A16-P2-2）：-o/--output
// 写文件、--compress-program=PROG 执行外部程序、-T/--temporary-directory=DIR
// 指定临时目录，连同 = 贴值与 getopt 缩写一律 fail-closed 非只读；仅放行明确的
// 纯只读带值旗（-S/--buffer-size、--parallel 等），保留 `sort file`、
// `sort -n file`、`sort -S 64M x` 等纯只读形态。
func sortReadOnly(argv []string) (bool, string) {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			name, _, hasVal := strings.Cut(a, "=")
			if sortSafeLongFlags[name] && !hasVal {
				continue
			}
			if sortSafeValueLongFlags[name] {
				if !hasVal {
					if i+1 >= len(argv) {
						return false, "sort_missing_value"
					}
					i++
				}
				continue
			}
			return false, "sort_unknown_flag"
		}
		if len(a) < 2 || a[0] != '-' {
			continue // 输入文件操作数
		}
		for j := 1; j < len(a); j++ {
			switch a[j] {
			case 'b', 'd', 'f', 'g', 'i', 'M', 'h', 'n', 'R', 'r', 'c', 'C', 's', 'u', 'z':
				continue
			case 'k', 't':
				j = len(a) // -kKEY / -tSEP 的剩余部分是选项值，不再按短旗解析
			case 'S':
				// -S SIZE / -SSIZE：仅内存缓冲大小，无写/执行面；
				// 紧贴值不再按短旗解析，空格分隔值消费下一 token。
				if j+1 < len(a) {
					j = len(a)
				} else {
					if i+1 >= len(argv) {
						return false, "sort_missing_value"
					}
					i++
				}
			default:
				// -o/-T 贴值或组合短旗、未知短旗：fail-closed。
				return false, "sort_unknown_flag"
			}
		}
	}
	return true, ""
}

// dateSafeLongFlags 是 date 明确无系统时钟写入语义的无值长旗白名单
// （精确匹配，不接受 =value 与 getopt 缩写；--set 及其缩写一律 fail-closed）。
var dateSafeLongFlags = map[string]bool{
	"--utc": true, "--universal": true, "--rfc-email": true,
	"--debug": true, "--help": true, "--version": true,
}

// dateSafeValueLongFlags 是 date 带值的只读长旗白名单（A16-P2-2；
// = 贴值或空格分隔值，--iso-8601 的值可选）。
var dateSafeValueLongFlags = map[string]bool{
	"--date": true, "--reference": true, "--file": true, "--iso-8601": true,
	"--rfc-3339": true, "--format": true,
}

// dateReadOnly 对 date 做逐旗白名单判定（A15-P2-3 / A16-P2-2）：-s/--set=
// 写系统时钟，连同缩写与贴值一律 fail-closed 非只读；`date`、`date -u`、
// `date --rfc-3339=seconds` 仍只读。
func dateReadOnly(argv []string) (bool, string) {
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			name, _, hasVal := strings.Cut(a, "=")
			if dateSafeLongFlags[name] && !hasVal {
				continue
			}
			if dateSafeValueLongFlags[name] {
				if !hasVal && name != "--iso-8601" {
					if i+1 >= len(argv) {
						return false, "date_missing_value"
					}
					i++
				}
				continue
			}
			// --set / --set= / --s 缩写等：fail-closed。
			return false, "date_unknown_flag"
		}
		if len(a) < 2 || a[0] != '-' {
			continue // +FORMAT 等操作数
		}
		for j := 1; j < len(a); j++ {
			switch a[j] {
			case 'u', 'R':
				continue
			case 'd', 'r', 'f':
				if j+1 == len(a) {
					if i+1 >= len(argv) {
						return false, "date_missing_value"
					}
					i++
				}
				j = len(a) // 紧贴值是日期串/文件名，不再按短旗解析
			case 'I':
				j = len(a) // -I[TIMESPEC] 的可选紧贴值
			default:
				// -s / -sSTRING / 组合短旗里的 s：写系统时钟，fail-closed。
				return false, "date_unknown_flag"
			}
		}
	}
	return true, ""
}

// readonlyArgv 判定单个 argv（已剥包装器）。
func readonlyArgv(argv []string) (bool, string) {
	head := argv[0]
	if head == "jq" && jqProgramDangerous(argv) {
		return false, "jq_exec"
	}
	if pureReadOnly[head] {
		return true, ""
	}
	switch head {
	case "date":
		return dateReadOnly(argv)
	case "sort":
		// A15-P1-1 / A16-P2-2：逐旗白名单；-o/--output、-T/--temporary-directory、
		// --compress-program 及其 = 贴值与 getopt 缩写均 fail-closed；
		// -S/--buffer-size、--parallel 等纯只读带值旗正常放行。
		return sortReadOnly(argv)
	case "uniq":
		// uniq [in [out]]：第二个操作数是输出文件。
		operands := 0
		for _, a := range argv[1:] {
			if !strings.HasPrefix(a, "-") {
				operands++
			}
		}
		if operands > 1 {
			return false, "uniq_output"
		}
		return true, ""
	case "tree":
		// A-P2-1：tree -oFILE（紧贴文件名）同样写输出文件。
		if hasFlag(argv, "-o") || shortFlagHasO(argv) {
			return false, "tree_output"
		}
		return true, ""
	case "xxd":
		if hasFlag(argv, "-r") {
			// xxd -r in out：第二个操作数会写 out。
			operands := 0
			for _, a := range argv[1:] {
				if !strings.HasPrefix(a, "-") {
					operands++
				}
			}
			if operands > 1 {
				return false, "xxd_reverse_output"
			}
		}
		return true, ""
	case "sed":
		return sedReadOnly(argv)
	case "awk":
		return awkReadOnly(argv)
	case "find":
		return findReadOnly(argv)
	case "git":
		return gitReadOnly(argv)
	case "tar":
		return tarReadOnly(argv)
	case "unzip":
		if hasFlag(argv, "-l", "-t") {
			return true, ""
		}
		return false, "unzip_mode"
	}
	return false, "unknown_command"
}

// ---------- sed：fail-closed 脚本词法/结构解析（P1-3 收紧）----------
//
// 旧实现只查子串与行尾 e 旗标，漏掉 s/^/id/e;p、e/r/w 命令、-e 多段脚本。
// 这里改为保守结构解析：逐条识别地址、命令与 s 旗标，只放行明确纯文本形态；
// 任何不确定、未知命令/旗标/定界符一律 false（由上层继续扫描破坏基线）。

func isSedSep(c byte) bool {
	return c == ';' || c == '\n' || c == '\r'
}

func isASCIIAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

func skipSedSpaces(s string, i *int) {
	for *i < len(s) && (s[*i] == ' ' || s[*i] == '\t') {
		*i++
	}
}

// skipSedContent 从内容起点扫描至未转义的 delim 并消费之；
// 定界符不闭合或含反斜杠续行即失败（fail-closed）。
func skipSedContent(s string, i *int, delim byte) bool {
	for *i < len(s) {
		c := s[*i]
		if c == '\n' || c == '\r' {
			return false
		}
		if c == '\\' {
			if *i+1 >= len(s) || s[*i+1] == '\n' || s[*i+1] == '\r' {
				return false
			}
			*i += 2
			continue
		}
		*i++
		if c == delim {
			return true
		}
	}
	return false
}

// skipSedDelimited 消费一段以 delim 开头定界的 sed 区域（如 /re/）。
func skipSedDelimited(s string, i *int, delim byte) bool {
	if *i >= len(s) || s[*i] != delim {
		return false
	}
	*i++
	return skipSedContent(s, i, delim)
}

// skipSedAddresses 跳过 sed 地址前缀（行号、$、/re/、\crec、范围与 !）。
func skipSedAddresses(s string, i *int) bool {
	for {
		skipSedSpaces(s, i)
		if *i >= len(s) {
			return true
		}
		c := s[*i]
		switch {
		case c == '/':
			if !skipSedDelimited(s, i, '/') {
				return false
			}
		case c == '\\' && *i+2 < len(s) && !isASCIIAlnum(s[*i+1]) &&
			s[*i+1] != '\\' && s[*i+1] != '\n' && s[*i+1] != '\r':
			// GNU sed \cREGEXc 地址形态。
			*i += 2
			if !skipSedDelimited(s, i, s[*i-1]) {
				return false
			}
		case (c >= '0' && c <= '9') || c == '$' || c == '+' || c == '~':
			for *i < len(s) {
				d := s[*i]
				if !((d >= '0' && d <= '9') || d == '$' || d == '+' || d == '~') {
					break
				}
				*i++
			}
		default:
			return true
		}
		skipSedSpaces(s, i)
		if *i < len(s) && s[*i] == ',' {
			*i++
			continue
		}
		return true
	}
}

// skipSedS 消费 s 命令的两段定界内容与旗标串；只放行纯文本旗标，
// e（执行命令）、w（写文件）及任何未知旗标一律拒绝（如 s/^/id/e;p、s/a/b/ge）。
func skipSedS(s string, i *int) bool {
	skipSedSpaces(s, i)
	if *i >= len(s) {
		return false
	}
	delim := s[*i]
	if isASCIIAlnum(delim) || delim == '\\' || delim == ';' || delim == ' ' ||
		delim == '\t' || delim == '\n' || delim == '\r' {
		return false
	}
	if !skipSedDelimited(s, i, delim) {
		return false
	}
	if !skipSedContent(s, i, delim) {
		return false
	}
	for *i < len(s) && !isSedSep(s[*i]) {
		f := s[*i]
		*i++
		switch {
		case f == 'g' || f == 'i' || f == 'I' || f == 'p' || f == 'm' ||
			f == 'M' || f == 'l' || f == 'n' || (f >= '0' && f <= '9'):
		default:
			// e/w 及未知旗标：fail-closed。
			return false
		}
	}
	return true
}

// skipSedY 消费 y/src/dst/ 两段定界内容（纯字符映射）。
func skipSedY(s string, i *int) bool {
	skipSedSpaces(s, i)
	if *i >= len(s) {
		return false
	}
	delim := s[*i]
	if isASCIIAlnum(delim) || delim == '\\' || delim == ';' || delim == ' ' ||
		delim == '\t' || delim == '\n' || delim == '\r' {
		return false
	}
	if !skipSedDelimited(s, i, delim) {
		return false
	}
	if !skipSedContent(s, i, delim) {
		return false
	}
	skipSedSpaces(s, i)
	return *i >= len(s) || isSedSep(s[*i])
}

// sedScriptReadOnly 逐条解析单段 sed 脚本；命令白名单外的字符（含 e/r/w/R/W
// 与未知命令）一律拒绝。
func sedScriptReadOnly(script string) bool {
	i := 0
	for i < len(script) {
		if isSedSep(script[i]) || script[i] == ' ' || script[i] == '\t' {
			i++
			continue
		}
		if !skipSedAddresses(script, &i) {
			return false
		}
		skipSedSpaces(script, &i)
		for i < len(script) && script[i] == '!' {
			i++
			skipSedSpaces(script, &i)
		}
		if i >= len(script) || isSedSep(script[i]) {
			continue
		}
		cmd := script[i]
		i++
		switch cmd {
		case 's':
			if !skipSedS(script, &i) {
				return false
			}
		case 'y':
			if !skipSedY(script, &i) {
				return false
			}
		case '#':
			for i < len(script) && script[i] != '\n' {
				i++
			}
		case 'p', 'P', 'd', 'D', 'n', 'N', 'g', 'G', 'h', 'H', 'x', 'l', 'L',
			'b', 't', 'T', 'q', 'Q', '=', 'z', 'v', 'F', 'a', 'i', 'c', ':':
			for i < len(script) && !isSedSep(script[i]) {
				i++
			}
		default:
			// e/r/w/R/W 及任何未知命令可能执行命令或写文件：fail-closed。
			return false
		}
	}
	return true
}

func sedReadOnly(argv []string) (bool, string) {
	var scripts []string
	seenExpr := false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			if i+1 < len(argv) && !seenExpr {
				scripts = append(scripts, argv[i+1])
			}
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			if !seenExpr {
				scripts = append(scripts, a)
			}
			break
		}
		switch {
		case a == "-i" || strings.HasPrefix(a, "-i"),
			a == "--in-place" || strings.HasPrefix(a, "--in-place="):
			return false, "sed_inplace"
		case a == "-f" || strings.HasPrefix(a, "-f"),
			a == "--file" || strings.HasPrefix(a, "--file="):
			return false, "sed_script_file"
		case a == "-e" || strings.HasPrefix(a, "-e"),
			a == "--expression" || strings.HasPrefix(a, "--expression="):
			seenExpr = true
			switch {
			case strings.HasPrefix(a, "--expression="):
				scripts = append(scripts, strings.TrimPrefix(a, "--expression="))
			case a == "--expression" || a == "-e":
				if i+1 >= len(argv) {
					return false, "sed_no_expression"
				}
				i++
				scripts = append(scripts, argv[i])
			default: // -e<script>
				scripts = append(scripts, a[2:])
			}
		case a == "-n" || a == "--quiet" || a == "--silent" ||
			a == "-E" || a == "-r" || a == "--regexp-extended" ||
			a == "-b" || a == "--binary" || a == "-s" || a == "--separate" ||
			a == "-u" || a == "--unbuffered" || a == "-z" || a == "--null-data" ||
			a == "--posix" || a == "--follow-symlinks" ||
			strings.HasPrefix(a, "--line-length="):
			continue
		default:
			// 未知旗标（可能加载脚本/扩展）：保守拒绝。
			return false, "sed_unknown_flag"
		}
	}
	if len(scripts) == 0 {
		return false, "sed_no_script"
	}
	for _, script := range scripts {
		if !sedScriptReadOnly(script) {
			return false, "sed_unsafe_script"
		}
	}
	return true, ""
}

// ---------- awk：fail-closed 程序白名单（P1-3 收紧）----------
//
// 旧实现只查 "print >" 等子串，漏掉 print ... | "/bin/sh"、BEGIN/END 内的
// 外部命令形态。这里只保留词法上纯文本输出的最保守形态：显式 print/printf
// 动作块，禁止管道 |、输出/输入重定向 >/<、函数调用 (、@include/@load 等。

// awkSafeLexRe 允许出现在 awk 程序位的最小词法集合；刻意排除
// | > < ( ) @ # 与反引号（管道、重定向、函数调用、扩展加载）；
// 花括号与分号仅由 awkProgramReadOnly 按 print 语句结构严格约束。
var awkSafeLexRe = regexp.MustCompile(`^[A-Za-z0-9_$\s.,'"+*/%^~!?:=&\[\]{};\\-]+$`)

var awkPreludeRe = regexp.MustCompile(`^(?:(?:BEGIN|END)\b\s*)?`)

func isIdentChar(c byte) bool {
	return c == '_' || isASCIIAlnum(c)
}

// awkProgramReadOnly 只放行可选 BEGIN/END 前导 + 可选模式 + 纯 print/printf 动作块。
func awkProgramReadOnly(prog string) bool {
	if !awkSafeLexRe.MatchString(prog) {
		return false
	}
	s := strings.TrimSpace(prog)
	if loc := awkPreludeRe.FindStringIndex(s); loc != nil {
		s = strings.TrimSpace(s[loc[1]:])
	}
	open := strings.IndexByte(s, '{')
	close := strings.LastIndexByte(s, '}')
	if open < 0 || close <= open || strings.TrimSpace(s[close+1:]) != "" {
		return false
	}
	pattern := strings.TrimSpace(s[:open])
	if strings.ContainsAny(pattern, "{};") {
		return false
	}
	action := strings.TrimSpace(s[open+1 : close])
	if strings.ContainsAny(action, "{}") {
		// 多条规则或嵌套块：保守拒绝。
		return false
	}
	stmts := strings.FieldsFunc(action, func(r rune) bool {
		return r == ';' || r == '\n' || r == '\r'
	})
	if len(stmts) == 0 {
		return false
	}
	for _, raw := range stmts {
		stmt := strings.TrimSpace(raw)
		if stmt == "" {
			continue
		}
		var rest string
		switch {
		case strings.HasPrefix(stmt, "print") && (len(stmt) == 5 || !isIdentChar(stmt[5])):
			rest = stmt[5:]
		case strings.HasPrefix(stmt, "printf") && (len(stmt) == 6 || !isIdentChar(stmt[6])):
			rest = stmt[6:]
		default:
			// 非纯文本输出语句（system/getline/close/赋值块等）：fail-closed。
			return false
		}
		if rest := strings.TrimSpace(rest); rest != "" && !awkSafeLexRe.MatchString(rest) {
			return false
		}
	}
	return true
}

func awkReadOnly(argv []string) (bool, string) {
	prog := ""
	afterOpts := false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if afterOpts || !strings.HasPrefix(a, "-") || a == "-" {
			prog = a
			break
		}
		switch {
		case a == "--":
			afterOpts = true
		case a == "-F":
			i++
			if i >= len(argv) {
				return false, "awk_missing_fs"
			}
		case strings.HasPrefix(a, "-F"): // -F: 形态
		default:
			// -f/-i/-l/--include/--load/--file 等可加载任意代码：一律拒绝。
			return false, "awk_unknown_flag"
		}
	}
	if prog == "" {
		return false, "awk_no_program"
	}
	if !awkProgramReadOnly(prog) {
		return false, "awk_unsafe_program"
	}
	return true, ""
}

// ---------- tar：fail-closed 只读模式与旗标白名单（A13-P1-2）----------
//
// 旧实现只拒 xcruA 与 7 个写长旗，漏掉 -I / --use-compress-program /
// --to-command 及未知长旗（可调用外部程序执行命令）。这里与 sedReadOnly /
// awkReadOnly 同口径：仅放行明确只读的 -t / --list 与已知无害旗；
// 凡 -I、外部程序长旗、写模式、未知短旗/长旗（含 getopt 缩写）一律 false。

// tarSafeLongFlags 是不带值且明确无执行/写语义的 tar 长旗白名单（精确匹配）。
var tarSafeLongFlags = map[string]bool{
	"--list":               true,
	"--verbose":            true,
	"--gzip":               true,
	"--bzip2":              true,
	"--xz":                 true,
	"--auto-compress":      true,
	"--to-stdout":          true,
	"--ignore-zeros":       true,
	"--ignore-failed-read": true,
	"--numeric-owner":      true,
	"--absolute-names":     true,
	"--block-number":       true,
}

func tarReadOnly(argv []string) (bool, string) {
	readMode := false
	for i := 1; i < len(argv); i++ {
		a := argv[i]
		if a == "--" {
			break
		}
		if strings.HasPrefix(a, "--") {
			name, _, hasVal := strings.Cut(a, "=")
			if name == "--file" {
				if !hasVal {
					if i+1 >= len(argv) {
						return false, "tar_missing_file"
					}
					i++
				}
				continue
			}
			if hasVal || !tarSafeLongFlags[name] {
				// --use-compress-program / --to-command / --catenate 等及未知长旗、
				// getopt 唯一缩写：fail-closed。
				return false, "tar_unknown_flag"
			}
			if name == "--list" {
				readMode = true
			}
			continue
		}
		if len(a) < 2 || a[0] != '-' {
			continue // 归档名/成员名等操作数
		}
		chars := a[1:]
		for j := 0; j < len(chars); j++ {
			switch chars[j] {
			case 't':
				readMode = true
			case 'f':
				if j+1 == len(chars) {
					if i+1 >= len(argv) {
						return false, "tar_missing_file"
					}
					i++
				}
				j = len(chars) // -f 后紧贴的部分是归档名，不再当短旗解析
			case 'v', 'z', 'j', 'J', 'Z', 'a', 'O', 'R', 'P':
			default:
				// -I（外部压缩程序）、-x/-c/-r/-u/-A 写模式与未知短旗：fail-closed。
				return false, "tar_unknown_flag"
			}
		}
	}
	if !readMode {
		return false, "tar_no_read_mode"
	}
	return true, ""
}

func findReadOnly(argv []string) (bool, string) {
	for _, a := range argv[1:] {
		switch a {
		case "-delete", "-exec", "-execdir", "-ok", "-okdir", "-fls":
			return false, "find_" + a
		}
		if strings.HasPrefix(a, "-fprint") || strings.HasPrefix(a, "-fprintf") {
			return false, "find_output"
		}
	}
	return true, ""
}

// gitShortFlagHas 报告组合短旗（如 branch -vd / tag -fd）是否含任一写语义字母。
// 逐个精确比对短旗会漏掉组合形态 ⇒ fail-closed 拒绝。
func gitShortFlagHas(args []string, letters string) bool {
	for _, a := range args {
		if len(a) < 2 || a[0] != '-' || a[1] == '-' {
			continue
		}
		for _, r := range a[1:] {
			if strings.ContainsRune(letters, r) {
				return true
			}
		}
	}
	return false
}

// gitReadOnly 只放行明确的只读子命令；全局旗标允许 -C、拒绝 -c（可定义别名执行命令）。
func gitReadOnly(argv []string) (bool, string) {
	i := 1
	for i < len(argv) && strings.HasPrefix(argv[i], "-") {
		switch argv[i] {
		case "-C", "--git-dir", "--work-tree", "--no-pager", "--no-optional-locks":
			i++
			if i < len(argv) && !strings.HasPrefix(argv[i], "-") && argv[i-1] == "-C" {
				i++
			}
		case "-c", "--exec-path":
			return false, "git_global_c"
		default:
			return false, "git_global_flag"
		}
	}
	if i >= len(argv) {
		return false, "git_no_subcommand"
	}
	sub := argv[i]
	rest := argv[i+1:]
	for _, a := range rest {
		if a == "--output" || strings.HasPrefix(a, "--output=") {
			return false, "git_output"
		}
	}
	allowed := map[string]bool{
		"log": true, "show": true, "diff": true, "status": true, "blame": true,
		"grep": true, "rev-parse": true, "ls-files": true, "ls-tree": true,
		"cat-file": true, "describe": true, "shortlog": true, "show-ref": true,
		"for-each-ref": true, "merge-base": true, "name-rev": true, "diff-tree": true,
		"diff-index": true, "diff-files": true, "fsck": true,
	}
	if allowed[sub] {
		return true, ""
	}
	switch sub {
	case "reflog":
		// A-P2-1：expire/delete 改写恢复历史，非只读；只放行无子命令与 show/exists。
		if len(rest) == 0 || rest[0] == "show" || rest[0] == "exists" {
			return true, ""
		}
		return false, "git_reflog_write"
	case "stash":
		if len(rest) > 0 && (rest[0] == "list" || rest[0] == "show") {
			return true, ""
		}
	case "branch":
		// A-P2-1：-u / --set-upstream-to / --unset-upstream 写上游配置。
		if gitShortFlagHas(rest, "dDmMcCfFuU") {
			return false, "git_branch_write"
		}
		for _, a := range rest {
			switch {
			case a == "-d" || a == "-D" || a == "--delete" || a == "-m" || a == "-M" ||
				a == "--move" || a == "-c" || a == "-C" || a == "--copy" || a == "-f" || a == "--force" ||
				a == "--set-upstream" || a == "--unset-upstream":
				return false, "git_branch_write"
			case strings.HasPrefix(a, "--set-upstream-to") || strings.HasPrefix(a, "--unset-upstream-to"):
				return false, "git_branch_write"
			}
		}
		return true, ""
	case "tag":
		// A-P2-1：-s / --sign 创建签名标签，写语义。
		if gitShortFlagHas(rest, "dDamfFsSuU") {
			return false, "git_tag_write"
		}
		for _, a := range rest {
			switch {
			case a == "-d" || a == "--delete" || a == "-a" || a == "-m" || a == "-f" ||
				a == "--force" || a == "-s" || a == "--sign":
				return false, "git_tag_write"
			case strings.HasPrefix(a, "--sign"):
				return false, "git_tag_write"
			}
		}
		return true, ""
	case "remote":
		if len(rest) == 0 {
			return true, ""
		}
		switch rest[0] {
		case "add", "remove", "rm", "set-url", "set-head", "prune", "update":
			return false, "git_remote_write"
		}
		return true, ""
	case "config":
		for _, a := range rest {
			if strings.HasPrefix(a, "--get") || a == "--list" || a == "-l" {
				return true, ""
			}
		}
		return false, "git_config_write"
	case "worktree":
		if len(rest) > 0 && rest[0] == "list" {
			return true, ""
		}
	case "submodule":
		if len(rest) > 0 && (rest[0] == "status" || rest[0] == "summary") {
			return true, ""
		}
	case "notes":
		if len(rest) > 0 && (rest[0] == "list" || rest[0] == "show") {
			return true, ""
		}
	case "replace":
		if len(rest) > 0 && (rest[0] == "-l" || rest[0] == "--list") {
			return true, ""
		}
	}
	return false, "git_subcommand"
}
