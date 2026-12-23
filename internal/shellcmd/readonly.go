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

func sedReadOnly(argv []string) (bool, string) {
	if hasFlag(argv, "-i", "--in-place") {
		return false, "sed_inplace"
	}
	if hasFlag(argv, "-f") {
		return false, "sed_script_file"
	}
	// 找脚本（第一个非旗标操作数）。
	script := ""
	for _, a := range argv[1:] {
		if !strings.HasPrefix(a, "-") {
			script = a
			break
		}
	}
	if strings.Contains(script, "e") && strings.Contains(script, "s/") {
		// s///e 会执行结果；保守拒绝任何含 e 旗标的替换。
		if regexp.MustCompile(`s[^a-zA-Z0-9].*[^\\]e$`).MatchString(script) {
			return false, "sed_exec"
		}
	}
	for _, bad := range []string{"w ", "W ", "e "} {
		if strings.Contains(script, bad) {
			return false, "sed_write_cmd"
		}
	}
	return true, ""
}

func awkReadOnly(argv []string) (bool, string) {
	if hasFlag(argv, "-i", "inplace") {
		return false, "awk_inplace"
	}
	prog := ""
	for _, a := range argv[1:] {
		if !strings.HasPrefix(a, "-") {
			prog = a
			break
		}
	}
	for _, bad := range []string{"system(", "print >", "printf >", "| getline", "close("} {
		if strings.Contains(prog, bad) {
			return false, "awk_" + bad
		}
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
		for _, a := range rest {
			switch a {
			case "-d", "-D", "--delete", "-m", "-M", "--move", "-c", "-C", "--copy", "-f", "--force":
				return false, "git_branch_write"
			}
		}
		return true, ""
	case "tag":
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
