package shellcmd

// C-RO-1（0.18.113）：只读判定器。两层谓词，用途不同：
//   - ReadOnly：严格白名单。用于「能否跳过破坏性硬拒扫描」——不明形态一律 false。
//   - NoWriteSurface：已知只读头走白名单；未知头回退到写指示符正则（保守）。
//     用于「出界路径是否只是看一眼」的豁免。
//
// 两者共享硬前提：解析失败、含命令替换/heredoc、输出重定向到非 /dev/null 且
// 非 fd 复制，一律拒绝豁免。

import (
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
	"date": true, "id": true, "whoami": true, "uname": true, "hostname": true,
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
		argv := stripWrappers(seg.Argv)
		if len(argv) == 0 {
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
	case "sort", "uniq", "tree", "xxd", "sed", "awk", "find", "git", "tar", "unzip":
		return true
	}
	return false
}

// jqDangerousFlags 是会让 jq 从文件/参数列表/库目录加载程序或数据的旗标；
// 出现任一即 fail-closed 非只读（P1-1：jq -n -f /dev/stdin 绕过）。
var jqDangerousFlags = []string{
	"--from-file", "--from_file", "--args", "--jsonargs", "--slurpfile", "--argfile", "--rawfile",
}

// jqDangerousFlagsPresent 检查 jq 旗标（含 --flag=value 与短旗组合 -nf/-Ldir）。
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
				if name == f {
					return true
				}
			}
			continue
		}
		// 短旗组合或紧贴参数：-f / -f/dev/stdin / -nf / -L / -Ldir。
		for _, r := range a[1:] {
			if r == 'f' || r == 'L' {
				return true
			}
		}
	}
	return false
}

// jqProgramDangerous 对 jq 程序体做 fail-closed 扫描：system/input/@uri/env/
// $ENV/load/source/include/import 等内建可执行命令、读文件或外联，以及
// -f/--from-file/--args/--jsonargs/--slurpfile/-L 等外部程序输入旗标，
// 命中即不判严格只读，交上层锁定基线与拦截规则完整扫描
// （闭合 jq -n 'system("iptables -F")' 与 jq -n -f /dev/stdin 绕过）。
func jqProgramDangerous(argv []string) bool {
	if jqDangerousFlagsPresent(argv) {
		return true
	}
	danger := []string{
		"system", "input", "@uri", "@base64d", "env", "$ENV", "builtins",
		"load", "source", "include", "import", "debug", "stderr", "halt", "halt_error", "error",
		"getpath", "paths", "input_line_number", "input_filename",
	}
	for i, arg := range argv[1:] {
		// 跳过纯选项名与文件名参数，只扫 jq 程序/参数文本。
		if strings.HasPrefix(arg, "-") {
			continue
		}
		low := strings.ToLower(arg)
		for _, word := range danger {
			if strings.Contains(low, word) {
				return true
			}
		}
		_ = i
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
			continue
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

// redirsHarmless 只允许 /dev/null 与 fd 复制（>&N）。
func redirsHarmless(redirs []Redir) (bool, string) {
	for _, rd := range redirs {
		switch rd.Op {
		case ">&":
			// fd 复制：2>&1 / >&2。
			continue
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
	case "sort":
		if hasFlag(argv, "-o", "--output") {
			return false, "sort_output"
		}
		return true, ""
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
		if hasFlag(argv, "-o") {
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
		for _, a := range argv[1:] {
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") {
				if strings.ContainsAny(a, "xcruA") {
					return false, "tar_mode"
				}
			}
			if a == "--extract" || a == "--create" || a == "--append" || a == "--update" || a == "--delete" {
				return false, "tar_mode"
			}
		}
		return true, ""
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
		"diff-index": true, "diff-files": true, "fsck": true, "reflog": true,
	}
	if allowed[sub] {
		return true, ""
	}
	switch sub {
	case "stash":
		if len(rest) > 0 && (rest[0] == "list" || rest[0] == "show") {
			return true, ""
		}
	case "branch":
		if gitShortFlagHas(rest, "dDmMcCfF") {
			return false, "git_branch_write"
		}
		for _, a := range rest {
			switch a {
			case "-d", "-D", "--delete", "-m", "-M", "--move", "-c", "-C", "--copy", "-f", "--force":
				return false, "git_branch_write"
			}
		}
		return true, ""
	case "tag":
		if gitShortFlagHas(rest, "dDamfF") {
			return false, "git_tag_write"
		}
		for _, a := range rest {
			switch a {
			case "-d", "--delete", "-a", "-m", "-f", "--force":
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
