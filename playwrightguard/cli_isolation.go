package playwrightguard

import (
	"fmt"
	"regexp"
	"strings"
)

// CLIIsolationGuidance 是 Bash 侧 Playwright CLI 隔离闸的 fail-closed 口径。
// MCP 通道（mcp__playwright-cli__*）由 server 侧 EnsureMCPIsolation + watchdog
// 统一装配 --isolated / storage-state / RSS 1.5GiB 整组强杀 / ≥1GB /dev/shm 告警；
// Bash 路径没有 watchdog/RSS/shm/整组回收装配，且词法闸可被 eval / 脚本文件 /
// 解释器内联 / xargs / 进程替换 / 深度嵌套绕过，故 Bash 一律禁止起浏览器 CLI
//（即使显式 --isolated 也不放行），浏览器自动化统一走 MCP 隔离通道。
const CLIIsolationGuidance = "Bash 禁止直起 Playwright CLI（含 --isolated）；" +
	"浏览器自动化请统一走 MCP 隔离通道 mcp__playwright-cli__*（--isolated + watchdog + " +
	"RSS 1.5GiB 整组强杀 + /dev/shm ≥1GB 告警）"

// CLIIsolationError 描述一次 Bash 侧 Playwright CLI 隔离违规。
type CLIIsolationError struct {
	Command    string
	Invocation string
	Reason     string // "bash-cli-forbidden"
}

func (e *CLIIsolationError) Error() string {
	return fmt.Sprintf("playwrightguard: Bash 调用 %q 禁止直起浏览器 CLI；%s", e.Invocation, CLIIsolationGuidance)
}

// bashBrowserTokenRe / bashReadOnlyInspect 支撑保守间接调用检测：
// 含浏览器 CLI 字面量且命令不是纯文本查看时，凡涉及解释器/eval/脚本/包装器/进程替换
// 一律 fail-closed，堵住 eval / bash <file> / python -c / xargs / <(...) / 深度嵌套等变形。
var bashBrowserTokenRe = regexp.MustCompile(`(?i)playwright(?:-cli|-mcp)?(?:\.(?:js|mjs|cjs|cmd|exe))?|chromium(?:-browser)?|google-chrome(?:-stable)?`)

func bashBrowserIndirection(command string) bool {
	if !bashBrowserTokenRe.MatchString(command) {
		return false
	}
	segments, subs := splitShellSegments(command)
	if len(subs) > 0 {
		return true
	}
	for _, seg := range segments {
		tokens := tokenizeShellWords(seg)
		if len(tokens) == 0 {
			continue
		}
		switch cliBaseName(tokens[0]) {
		case "cat", "grep", "rg", "head", "tail", "sed", "less", "more",
			"ls", "find", "echo", "printf", "git", "awk", "wc", "file", "stat", "npm":
			continue
		}
		return true
	}
	return false
}

// cliForbiddenFlagRe 在已判定存在 Playwright CLI 调用的整条命令上兜底扫描持久化标志：
// 拦住 `P=--persistent; playwright-cli open $P` 这类把标志塞进变量/引号的变形。
// 只在存在 CLI 调用时生效，避免误伤 grep/cat 等普通命令里的字面量。
var cliForbiddenFlagRe = regexp.MustCompile(`(?i)--(?:persistent|profile|user-data-dir)(?:=|[\s"';&|)]|$)`)

type cliInvocation struct {
	display string
	args    []string
}

// CheckCLIIsolation 检查一条 Bash 命令里的 Playwright CLI 调用是否满足会话隔离：
//   - 非 Playwright CLI 命令（含普通 npm install / npx 非 playwright 命令）直接放行；
//   - 含 --persistent / --profile= / --user-data-dir，或任一 CLI 调用缺少 --isolated
//     ⇒ 返回 *CLIIsolationError（fail-closed）。
//
// 解析覆盖：分号/管道/&&/||/换行分段、引号与转义、命令替换 $(...)/`...`、
// env/sudo/timeout 等包装器、npx/npm exec 的包参数、sh -c 嵌套脚本。
func CheckCLIIsolation(command string) error {
	if bashBrowserIndirection(command) {
		return &CLIIsolationError{Command: command, Invocation: command, Reason: "bash-cli-forbidden"}
	}
	invs := findPlaywrightCLIInvocations(command, 0)
	if len(invs) == 0 {
		return nil
	}
	// P1-8：Bash 侧一律禁止 Playwright CLI（含 --isolated），强制走 MCP 隔离通道。
	return &CLIIsolationError{Command: command, Invocation: invs[0].display, Reason: "bash-cli-forbidden"}
}

func findPlaywrightCLIInvocations(text string, depth int) []cliInvocation {
	if depth > 4 {
		return nil
	}
	segments, subs := splitShellSegments(text)
	var out []cliInvocation
	for _, sub := range subs {
		out = append(out, findPlaywrightCLIInvocations(sub, depth+1)...)
	}
	for _, seg := range segments {
		tokens := tokenizeShellWords(seg)
		if len(tokens) == 0 {
			continue
		}
		ok, args, nested := detectPlaywrightCLI(tokens)
		if ok {
			out = append(out, cliInvocation{display: strings.Join(tokens, " "), args: args})
		}
		for _, script := range nested {
			out = append(out, findPlaywrightCLIInvocations(script, depth+1)...)
		}
	}
	return out
}

// detectPlaywrightCLI 从一条命令的首个可执行位置识别 Playwright CLI；
// 只认「命令位置」，避免把 grep/cat SKILL.md 等正文里的字样当调用。
func detectPlaywrightCLI(tokens []string) (bool, []string, []string) {
	i := 0
	for i < len(tokens) && isShellAssignment(tokens[i]) {
		i++
	}
	var nested []string
	for steps := 0; i < len(tokens) && steps < 10; steps++ {
		base := cliBaseName(tokens[i])
		switch base {
		case "playwright-cli", "playwright", "playwright-cli.js", "playwright-cli.mjs", "playwright-cli.cjs",
			"playwright.cmd", "playwright-cli.cmd", "playwright.exe", "playwright-cli.exe":
			return true, tokens[i+1:], nested
		case "node", "bun", "deno":
			for j := i + 1; j < len(tokens); j++ {
				if strings.HasPrefix(tokens[j], "-") {
					continue
				}
				script := cliBaseName(tokens[j])
				if script == "playwright-cli" || script == "playwright" || strings.Contains(script, "playwright-cli") ||
					(strings.HasPrefix(script, "playwright") && strings.HasSuffix(script, ".js")) {
					return true, tokens[j+1:], nested
				}
				return false, nil, nested
			}
			return false, nil, nested
		case "npx":
			j := i + 1
			for j < len(tokens) {
				t := tokens[j]
				if t == "--" {
					j++
					break
				}
				if !strings.HasPrefix(t, "-") {
					break
				}
				if isNpxValueFlag(t) && j+1 < len(tokens) {
					j += 2
					continue
				}
				j++
			}
			if j < len(tokens) && isPlaywrightPackage(tokens[j]) {
				return true, tokens[j+1:], nested
			}
			return false, nil, nested
		case "npm":
			// 只管 npm exec（等价于 npx）；npm install / npm test 等不动。
			if i+1 < len(tokens) && tokens[i+1] == "exec" {
				return detectPlaywrightCLI(append([]string{"npx"}, tokens[i+2:]...))
			}
			return false, nil, nested
		case "env":
			i++
			for i < len(tokens) {
				t := tokens[i]
				if isShellAssignment(t) || strings.HasPrefix(t, "-") {
					if t == "-u" || t == "--unset" || t == "--chdir" || t == "-C" {
						i += 2
					} else {
						i++
					}
					continue
				}
				break
			}
			continue
		case "sudo", "nohup", "nice", "time", "command", "exec", "builtin":
			i++
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				i++
			}
			continue
		case "timeout", "stdbuf":
			i++
			for i < len(tokens) && strings.HasPrefix(tokens[i], "-") {
				i++
			}
			if base == "timeout" && i < len(tokens) && !strings.HasPrefix(tokens[i], "-") {
				i++ // 跳过时长参数（如 30s）
			}
			continue
		case "sh", "bash", "zsh", "dash", "ksh":
			for j := i + 1; j < len(tokens); j++ {
				t := tokens[j]
				if t == "-c" && j+1 < len(tokens) {
					nested = append(nested, tokens[j+1])
					break
				}
				if strings.HasPrefix(t, "-c=") {
					nested = append(nested, strings.TrimPrefix(t, "-c="))
					break
				}
				if strings.HasPrefix(t, "-") && len(t) > 2 && strings.HasSuffix(t, "c") {
					if j+1 < len(tokens) {
						nested = append(nested, tokens[j+1])
					}
					break
				}
				if !strings.HasPrefix(t, "-") {
					break
				}
			}
			return false, nil, nested
		default:
			return false, nil, nested
		}
	}
	return false, nil, nested
}

func isShellAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i, c := range tok[:eq] {
		if !(c == '_' || (i > 0 && c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')) {
			return false
		}
	}
	return true
}

func isNpxValueFlag(tok string) bool {
	switch tok {
	case "-p", "--package", "-c", "--call", "--userconfig", "--cache", "--prefix":
		return true
	}
	return false
}

func isPlaywrightPackage(pkg string) bool {
	base := cliBaseName(pkg)
	switch {
	case base == "playwright", base == "playwright-cli", base == "@playwright/cli":
		return true
	case strings.HasPrefix(base, "playwright@"), strings.HasPrefix(base, "playwright-cli@"), strings.HasPrefix(base, "@playwright/cli@"):
		return true
	}
	return false
}

func cliBaseName(s string) string {
	s = strings.Trim(s, `"'`)
	if i := strings.LastIndexAny(s, `/\\`); i >= 0 {
		s = s[i+1:]
	}
	return s
}

func hasForbiddenCLIFlag(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := strings.ToLower(args[i])
		switch {
		case a == "--persistent", a == "--profile", a == UserDataDirFlag,
			strings.HasPrefix(a, "--profile="), strings.HasPrefix(a, UserDataDirFlag+"="):
			return true
		}
	}
	return false
}

func hasIsolatedCLIFlag(args []string) bool {
	for _, a := range args {
		if a == IsolatedFlag {
			return true
		}
	}
	return false
}

// splitShellSegments 按 shell 控制符分段，并返回命令替换 $(...)/`...` 的内部脚本。
// 引号与转义内的分隔符不切分，避免把 --profile="/tmp/a; b" 之类截断误判。
func splitShellSegments(s string) ([]string, []string) {
	var segments, subs []string
	var cur strings.Builder
	var quote byte
	escaped := false
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			segments = append(segments, t)
		}
		cur.Reset()
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if quote == 0 && c == '\\' {
			escaped = true
			continue
		}
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			cur.WriteByte(c)
			continue
		}
		if quote == '"' {
			if c == '"' {
				quote = 0
				cur.WriteByte(c)
				continue
			}
			if c == '$' && i+1 < len(s) && s[i+1] == '(' {
				inner, end := extractCLIParen(s, i+2)
				subs = append(subs, inner)
				cur.WriteByte(' ')
				i = end - 1
				continue
			}
			cur.WriteByte(c)
			continue
		}
		if c == '`' {
			if end := strings.IndexByte(s[i+1:], '`'); end >= 0 {
				subs = append(subs, s[i+1:i+1+end])
				cur.WriteByte(' ')
				i += end + 1
				continue
			}
		}
		if c == '$' && i+1 < len(s) && s[i+1] == '(' {
			inner, end := extractCLIParen(s, i+2)
			subs = append(subs, inner)
			cur.WriteByte(' ')
			i = end - 1
			continue
		}
		if c == ';' || c == '\n' || c == '|' || c == '&' {
			flush()
			continue
		}
		if c == '\'' || c == '"' {
			quote = c
			cur.WriteByte(c)
			continue
		}
		cur.WriteByte(c)
	}
	flush()
	return segments, subs
}

func extractCLIParen(s string, start int) (string, int) {
	depth := 1
	var quote byte
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if quote == 0 && c == '\\' {
			escaped = true
			continue
		}
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			}
			continue
		}
		if quote == '"' {
			if c == '"' {
				quote = 0
			}
			continue
		}
		if c == '(' {
			depth++
		} else if c == ')' {
			depth--
			if depth == 0 {
				return s[start:i], i + 1
			}
		}
	}
	return s[start:], len(s)
}

func tokenizeShellWords(s string) []string {
	var toks []string
	var cur strings.Builder
	hasToken := false
	var quote byte
	escaped := false
	flush := func() {
		if hasToken {
			toks = append(toks, cur.String())
			cur.Reset()
			hasToken = false
		}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			hasToken = true
			continue
		}
		if quote == 0 && c == '\\' {
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
				continue
			}
			escaped = true
			hasToken = true
			continue
		}
		if quote == '\'' {
			if c == '\'' {
				quote = 0
			} else {
				cur.WriteByte(c)
				hasToken = true
			}
			continue
		}
		if quote == '"' {
			if c == '"' {
				quote = 0
			} else {
				cur.WriteByte(c)
				hasToken = true
			}
			continue
		}
		switch c {
		case ' ', '\t', '\r', '\n':
			flush()
		case '#':
			if !hasToken {
				return toks
			}
			cur.WriteByte(c)
			hasToken = true
		case '\'', '"':
			quote = c
			hasToken = true
		default:
			cur.WriteByte(c)
			hasToken = true
		}
	}
	flush()
	return toks
}
