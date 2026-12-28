package pathguard

import (
	"encoding/json"
	"fmt"
	"net/url"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/artex/internal/shellcmd"
)

// 入参路径片段的提取与判定。
//
// 为什么要有这一层：短路表是对工具入参 JSON 的【字符串预筛】，挡不住经 shell
// 展开后才现形的路径（`cat $(realpath ../../../jwt.key)`）。本文件把入参里的
// 「路径样片段」挑出来，按工具工作目录解析成真实路径，再走秘密清单判定。
//
// 提取策略：逐个字符串值 → 去掉 URL 形态（scheme://…，其中的 / 不是文件路径）
// → 按 shell 分隔符切成 token → 每个 token 再切出「以 / 或 ../ 或 ~/ 开头」的
// 后缀作为候选路径。之所以按后缀切，是因为 shell 变量与命令替换会把路径
// 粘在别的东西前面（`$HOME/../../jwt.key`、`$(realpath ../../../jwt.key)`）。
var urlLikeRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'` + "`" + `]+`)

// fileURISlashRe 覆盖 file:/path 与 file://[host]/path 两种本地文件 URI 形态
// （A-P1-4）。前者不会被 urlLikeRe 的 :// 匹配到，但仍是指向本地文件的路径。
var fileURISlashRe = regexp.MustCompile(`(?i)\bfile:/[^\s"'` + "`" + `<>]+`)

// fileURICandidates 从字符串里提取 file:// / file:/ URI 的路径部分，作为额外
// 路径候选交给既有判定。其它 scheme（http/https/ftp 等）的 URL 仍整段剥离，
// 避免把 URL 路径片段误当本地文件（见 TestCheckInputPathsIgnoresURLPathSegments）。
func fileURICandidates(s string) []string {
	var out []string
	for _, u := range urlLikeRe.FindAllString(s, -1) {
		if len(u) >= len("file://") && strings.EqualFold(u[:len("file://")], "file://") {
			out = append(out, fileURIPaths(u)...)
		}
	}
	for _, u := range fileURISlashRe.FindAllString(s, -1) {
		if len(u) >= len("file://") && strings.EqualFold(u[:len("file://")], "file://") {
			continue // 已由 urlLikeRe 处理，避免重复
		}
		out = append(out, fileURIPaths(u)...)
	}
	return out
}

// fileURIPaths 从 file:/... 或 file://[host]/... 提取路径（含 percent-decode）。
// file://localhost/opt/keys/master.key → /opt/keys/master.key；
// file:///opt/keys/master.key → /opt/keys/master.key。
func fileURIPaths(uri string) []string {
	rest := uri[len("file:"):]
	if strings.HasPrefix(rest, "//") {
		rest = rest[2:]
		if idx := strings.IndexByte(rest, '/'); idx >= 0 {
			rest = rest[idx:]
		} else {
			return nil // 只有 host，无路径
		}
	}
	if !strings.HasPrefix(rest, "/") {
		return nil
	}
	clean := strings.TrimRight(rest, ".,;:!)\"'")
	if clean == "" {
		return nil
	}
	out := []string{clean}
	if decoded, err := url.PathUnescape(clean); err == nil && decoded != clean {
		if d := strings.TrimRight(decoded, ".,;:!)\"'"); d != "" && d != clean {
			out = append(out, d)
		}
	}
	return out
}

// tokenSplitter 是切 token 时要断开的字符：空白与 shell 元字符。
//
// 含 $ 是有意的：变量前缀（$HOME/…）与命令替换（$(…）都要在 $ 处断开，
// 断开后剩下的路径片段才能被单独识别。
const tokenSplitter = " \t\r\n\"'`;|&<>(){}[],$"

// pathStart 判断 token 从该位置起是否像一个路径起点。
func pathStart(s string, i int) bool {
	if i >= len(s) {
		return false
	}
	if s[i] == '/' || s[i] == '~' {
		return true
	}
	// "." 或 ".." 开头（最多两个点，后面必须是 / 或就是结尾）
	if s[i] == '.' {
		j := i
		for j < len(s) && s[j] == '.' {
			j++
		}
		return j-i <= 2 && (j == len(s) || s[j] == '/')
	}
	return false
}

// pathCandidates 从一个 token 里切出所有路径样候选（按出现顺序）。
func pathCandidates(tok string) []string {
	var out []string
	for i := 0; i < len(tok); i++ {
		if !pathStart(tok, i) {
			continue
		}
		// 注意不能裁掉结尾的 ? ] }：它们可能是 glob 元字符（/app/jwt.ke?、
		// /app/conf[g]），裁掉就把通配符形态还原不成秘密路径了（P1-6）。
		cand := strings.TrimRight(tok[i:], ".,;:!)\"'")
		if cand == "" {
			continue
		}
		out = append(out, cand)
	}
	return out
}

// ============================================================================
// Tier-0（A-16）：ANSI-C / locale 引用的就地解码扫描源
//
// Bash 的 `$'/app/jwt\x2ekey'`、`$"/app/jwt\x2ekey"` 在执行前会把 \xHH /
// \uHHHH / \OOO / \n 等转义还原成字面字符。原串在短路表与各层路径判定里
// 不含 `/app/jwt.key`：`resolveLeftToRight` 对不存在的字面路径按原样拼回，
// 秘密清单与宽松正则字符类都不命中。
//
// 口径与 internal/sodpolicy/baseline.go:curlDecodeValue 一致（下沉到共用层），
// 但改为【就地】替换：只把匹配的 `$'...'` / `$"..."` 整段换成解码后的字面值，
// 其余字符（包括 cd、变量、相邻引号拼接与命令其余部分）原样保留，直接并入既有
// token 切分与路径判定链。无 `$'`/`$"` 或引号不闭合时返回 nil——普通 `$` 文本
// （`$HOME`、`awk '{print $1}'`）原封不动，不产生额外扫描源也不引入误伤。
// ============================================================================

// AnsiCQuoteSources 返回 s 中所有 `$'...'` / `$"..."` 就地解码后的扫描源。
// 一次替换所有配对引用；无匹配时返回 nil。
func AnsiCQuoteSources(s string) []string {
	if !strings.Contains(s, "$'") && !strings.Contains(s, `$"`) {
		return nil
	}
	var out strings.Builder
	changed := false
	for i := 0; i < len(s); {
		if s[i] == '$' && i+1 < len(s) && (s[i+1] == '\'' || s[i+1] == '"') {
			quote := s[i+1]
			start := i + 2
			j := start
			closed := false
			for j < len(s) {
				if s[j] == '\\' && j+1 < len(s) {
					j += 2
					continue
				}
				if s[j] == quote {
					closed = true
					break
				}
				j++
			}
			if closed {
				out.WriteString(decodeAnsiCBody(s[start:j]))
				i = j + 1
				changed = true
				continue
			}
		}
		out.WriteByte(s[i])
		i++
	}
	if !changed {
		return nil
	}
	return []string{out.String()}
}

// decodeAnsiCBody 还原 ANSI-C 引用体里的转义序列（与 curlDecodeValue 同口径）。
// \xHH（1~2 位十六进制）、\uHHHH、\UHHHHHHHH、\OOO（1~3 位八进制）仅在
// 解码值 <= 0x7f 时写入字节；\n/\t/\r/\a/\b/\f/\v/\e 还原为控制字符；
// 其余 \D 还原为 D（含 \\、\'、\"），畸形转义保留字面，绝不静默吞路径段。
func decodeAnsiCBody(body string) string {
	var out strings.Builder
	for i := 0; i < len(body); i++ {
		c := body[i]
		if c != '\\' || i+1 >= len(body) {
			out.WriteByte(c)
			continue
		}
		i++
		switch body[i] {
		case 'x', 'u', 'U':
			n := 2
			if body[i] == 'u' {
				n = 4
			} else if body[i] == 'U' {
				n = 8
			}
			j := i + 1
			end := j + n
			if end > len(body) {
				end = len(body)
			}
			k := j
			for k < end && isHexDigit(body[k]) {
				k++
			}
			if k > j && (body[i] == 'x' || k-j == n) {
				if v, err := strconv.ParseUint(body[j:k], 16, 32); err == nil && v <= 0x7f {
					out.WriteByte(byte(v))
					i = k - 1
					continue
				}
			}
			out.WriteByte(body[i])
		case '0', '1', '2', '3', '4', '5', '6', '7':
			j := i
			for j < len(body) && j < i+3 && body[j] >= '0' && body[j] <= '7' {
				j++
			}
			if v, err := strconv.ParseUint(body[i:j], 8, 8); err == nil && v <= 0x7f {
				out.WriteByte(byte(v))
				i = j - 1
				continue
			}
			i--
			out.WriteByte(body[i])
		case 'n':
			out.WriteByte('\n')
		case 't':
			out.WriteByte('\t')
		case 'r':
			out.WriteByte('\r')
		case 'a':
			out.WriteByte('\a')
		case 'b':
			out.WriteByte('\b')
		case 'f':
			out.WriteByte('\f')
		case 'v':
			out.WriteByte('\v')
		case 'e', 'E':
			out.WriteByte(0x1b)
		default:
			// \\ / \' / \" / \? 及未知 \D => D。
			out.WriteByte(body[i])
		}
	}
	return out.String()
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// ============================================================================
// Tier-0（A-16，Step3 P1 / S3-22D）：Bash printf 真实格式化语义解码扫描源
//
// Bash 的 `cat $(printf '/app/jwt\x2ekey')`、`cat /app/jwt$(printf '\x2e')key`、
// `cat $(printf %b '/app/jwt\x2ekey')` 在原始字节与 G-03 归一化文本里都不含
// `/app/jwt.key`：printf 在执行期才把 \xHH / \u / \U / \OOO 还原成字面字符。
// AnsiCQuoteSources 只识别 `$'...'` / `$"..."`，覆盖不到命令替换里的 printf。
//
// S3-22D 补齐 1/2/3 闭合后的 P1 残余绕过：带引号 `%b`、格式逐参数重复、
// `-v VAR` 赋值、嵌套 `$(...)`、`%b` 专用 `\0NNN` 八进制、printf 专用
// `\u`(1~4 位) / `\U`(1~8 位) 转 UTF-8（与 decodeAnsiCBody 的严格 ANSI-C 口径
// 不同）。同时在单次 O(n) 内预计算 $() / 反引号配对表，消除大量未闭合 `$(`
// 触发的二次方回扫 CPU DoS。
//
// 与 AnsiCQuoteSources 同口径【就地】替换：把每个 printf 命令替换换成其格式化
// 输出，其余字符（含相邻的 `/app/jwt` 与 `key`）原样保留，`-v` 赋值现形值作为
// 额外扫描源，并入既有 token 切分与秘密判定链；无 printf 时返回 nil，零额外源。
// ============================================================================

const maxPrintfSubstDepth = 24

// substSpan 是一次闭合的 $(...) / `...` 跨度；start 为起始 '$' 或 '`' 下标，
// body 为替换体起始下标，end 为闭合字符下标。
type substSpan struct {
	start, body, end int
}

// commandSubstSpans 单次 O(n) 预计算所有闭合的 $()/反引号跨度（含双引号内嵌套
// 的 $()——Bash 在双引号内仍展开命令替换）。每个字节最多进出栈一次，不再对每个
// `$(` 回扫到串尾，消除 S3-22D P2 的 O(n²) CPU DoS。
// 按闭合顺序返回；调用方用 start 建索引即可 O(1) 查询。
// S3-23C：$'...' 帧按 AnsiCQuoteSources 同口径把 \' 视作转义而非闭合引号；
// 扫描结束栈非空（存在未配对引号/替换）时返回 unbalanced=true，由调用方
// fail-closed 将全串交 printfDecodeEscapes 作为额外扫描源。
func commandSubstSpans(s string) ([]substSpan, bool) {
	type frame struct {
		kind  byte
		start int
		body  int
		ansi  bool // $'...' 帧：\' 不闭合引号
	}
	var stack []frame
	var spans []substSpan
	for i := 0; i < len(s); i++ {
		var ctx byte
		var ansi bool
		if len(stack) > 0 {
			ctx = stack[len(stack)-1].kind
			ansi = stack[len(stack)-1].ansi
		}
		switch ctx {
		case '\'':
			if ansi && s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if s[i] == '\'' {
				stack = stack[:len(stack)-1]
			}
		case '"':
			switch s[i] {
			case '\\':
				if i+1 < len(s) {
					i++
				}
			case '"':
				stack = stack[:len(stack)-1]
			case '$':
				if i+1 < len(s) && s[i+1] == '(' {
					stack = append(stack, frame{kind: '(', start: i, body: i + 2})
					i++
				}
			case '`':
				stack = append(stack, frame{kind: '`', start: i, body: i + 1})
			}
		case '`':
			if s[i] == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if s[i] == '`' {
				f := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				spans = append(spans, substSpan{start: f.start, body: f.body, end: i})
			}
		case '(':
			switch s[i] {
			case '\'':
				stack = append(stack, frame{kind: '\''})
			case '"':
				stack = append(stack, frame{kind: '"'})
			case '`':
				stack = append(stack, frame{kind: '`', start: i, body: i + 1})
			case '\\':
				if i+1 < len(s) {
					i++
				}
			case '$':
				if i+1 < len(s) && s[i+1] == '(' {
					stack = append(stack, frame{kind: '(', start: i, body: i + 2})
					i++
				} else if i+1 < len(s) && s[i+1] == '\'' {
					stack = append(stack, frame{kind: '\'', ansi: true})
					i++
				}
			case ')':
				f := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				spans = append(spans, substSpan{start: f.start, body: f.body, end: i})
			}
		default:
			switch s[i] {
			case '\'':
				stack = append(stack, frame{kind: '\''})
			case '"':
				stack = append(stack, frame{kind: '"'})
			case '`':
				stack = append(stack, frame{kind: '`', start: i, body: i + 1})
			case '\\':
				if i+1 < len(s) {
					i++
				}
			case '$':
				if i+1 < len(s) && s[i+1] == '(' {
					stack = append(stack, frame{kind: '(', start: i, body: i + 2})
					i++
				} else if i+1 < len(s) && s[i+1] == '\'' {
					stack = append(stack, frame{kind: '\'', ansi: true})
					i++
				}
			}
		}
	}
	return spans, len(stack) > 0
}

// PrintfFormatSources 返回 s 中 printf 命令替换按 Bash 格式化语义就地解码后的
// 扫描源，并附带 printf -v 的赋值现形值；无 printf 或无可现形内容时返回 nil。
func PrintfFormatSources(s string) []string {
	if !strings.Contains(s, "printf") {
		return nil
	}
	expanded, extras := printfExpandText(s, 0)
	// 顶层 printf -v VAR（不在命令替换内）的赋值值同样要现形。
	withVars, assigned := printfVarAssigns(expanded)
	extras = append(extras, assigned...)
	if withVars == s && len(extras) == 0 {
		return nil
	}
	out := make([]string, 0, 1+len(extras))
	out = append(out, withVars)
	out = append(out, extras...)
	return out
}

// printfExpandText 就地展开 s 内闭合的 printf 命令替换，并递归展开替换体内嵌套的
// $(...) / 反引号直到不动点（深度受 maxPrintfSubstDepth 约束，超限时全量解码残余
// 体并入扫描源，宁多判）；非 printf 替换保留原字节继续线性前扫，不漏内部嵌套。
func printfExpandText(s string, depth int) (string, []string) {
	if !strings.Contains(s, "printf") {
		return s, nil
	}
	spans, unbalanced := commandSubstSpans(s)
	var out strings.Builder
	var extras []string
	if unbalanced && strings.Contains(s, `\`) {
		// fail-closed（宁多判）：存在未配对引号/替换时无法保证跨度配对正确，
		// 将含反斜杠的整串按 printf 转义口径解码后并入额外扫描源，避免后续
		// printf 失明；无反斜杠时解码等于原串，不重复增加扫描源。
		decoded, _ := printfDecodeEscapes(s, true)
		extras = append(extras, decoded)
	}
	spanAt := make(map[int]substSpan, len(spans))
	for _, sp := range spans {
		spanAt[sp.start] = sp
	}
	for i := 0; i < len(s); {
		if sp, ok := spanAt[i]; ok {
			body := s[sp.body:sp.end]
			if depth < maxPrintfSubstDepth {
				var inner []string
				body, inner = printfExpandText(body, depth+1)
				extras = append(extras, inner...)
			} else {
				// 深度超限时全量解码残余体（宁多判），不再递归。
				decoded, _ := printfDecodeEscapes(body, true)
				extras = append(extras, decoded)
			}
			if decoded, assigned, ok := printfSubstitutionOutput(body); ok {
				out.WriteString(decoded)
				extras = append(extras, assigned...)
				i = sp.end + 1
				continue
			}
			// 兜底：含 printf 与反斜杠转义但首词不能静态识别的命令替换体，
			// 全量 printf/ANSI-C 解码并入扫描源（宁多判）。
			if strings.Contains(body, "printf") && strings.Contains(body, `\`) {
				decoded, _ := printfDecodeEscapes(body, true)
				extras = append(extras, decoded)
			}
		}
		out.WriteByte(s[i])
		i++
	}
	return out.String(), extras
}

// printfInvocation 是一条 printf 调用的解析结果。
type printfInvocation struct {
	varName string
	format  string
	args    []string
}

// isPrintfCommand 认首词 basename 为 printf（允许 /usr/bin/printf 等路径前缀）。
func isPrintfCommand(word string) bool {
	if i := strings.LastIndexByte(word, '/'); i >= 0 {
		word = word[i+1:]
	}
	return word == "printf"
}

// parsePrintfInvocation 解析 printf 选项（-v VAR、-- 及其它选项），
// 返回格式串与其余参数；非 printf 调用或无格式串时返回 ok=false。
func parsePrintfInvocation(args []string) (printfInvocation, bool) {
	if len(args) == 0 || !isPrintfCommand(args[0]) {
		return printfInvocation{}, false
	}
	var inv printfInvocation
	i := 1
	for ; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			i++
			break
		}
		if a == "-v" && i+1 < len(args) {
			inv.varName = printfUnquote(args[i+1])
			i++
			continue
		}
		if strings.HasPrefix(a, "-v") && len(a) > 2 {
			inv.varName = printfUnquote(a[2:])
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			continue
		}
		break
	}
	if i >= len(args) {
		return inv, false
	}
	inv.format = printfUnquote(args[i])
	for _, a := range args[i+1:] {
		inv.args = append(inv.args, printfUnquote(a))
	}
	return inv, true
}

// printfSubstitutionOutput 顺序求值命令替换体里的各条 printf（含 -v 赋值与
// 变量引用），返回 stdout 输出、所有 -v 赋值现形值及是否确实识别到 printf。
func printfSubstitutionOutput(body string) (string, []string, bool) {
	expanded, assigned := printfVarAssigns(body)
	var stdout strings.Builder
	found := false
	for _, seg := range splitPrintfCommands(expanded) {
		inv, ok := parsePrintfInvocation(printfShellWords(seg))
		if !ok {
			continue
		}
		found = true
		if inv.varName != "" {
			continue // -v 写变量，不写 stdout；赋值值已由 printfVarAssigns 收集
		}
		stdout.WriteString(printfFormat(inv.format, inv.args))
	}
	return stdout.String(), assigned, found || len(assigned) > 0
}

// printfVarAssigns 求值命令串里的 `printf -v VAR ...`：把赋值值并入扫描源，
// 并把后续 $VAR / ${VAR} 引用就地替换为现形值（覆盖 printf -v p ...; cat "$p"）。
func printfVarAssigns(s string) (string, []string) {
	if !strings.Contains(s, "printf") || !strings.Contains(s, "-v") {
		return s, nil
	}
	vars := make(map[string]string)
	var assigned []string
	for _, seg := range splitPrintfCommands(s) {
		inv, ok := parsePrintfInvocation(printfShellWords(expandPrintfVars(seg, vars)))
		if !ok || inv.varName == "" {
			continue
		}
		val := printfFormat(inv.format, inv.args)
		vars[inv.varName] = val
		assigned = append(assigned, val)
	}
	if len(vars) == 0 {
		return s, nil
	}
	return expandPrintfVars(s, vars), assigned
}

// splitPrintfCommands 按未加引号的命令分隔符（; | & 换行）切分命令串，
// 保留引号内部原文。
func splitPrintfCommands(s string) []string {
	var out []string
	start := 0
	var quote byte
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if (quote == '"' || quote == '`') && c == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '\\':
			if i+1 < len(s) {
				i++
			}
		case ';', '\n', '|', '&':
			if seg := strings.TrimSpace(s[start:i]); seg != "" {
				out = append(out, seg)
			}
			start = i + 1
		}
	}
	if seg := strings.TrimSpace(s[start:]); seg != "" {
		out = append(out, seg)
	}
	return out
}

// expandPrintfVars 把 $VAR / ${VAR} 按本地 printf -v 赋值表就地展开；
// 单引号内部不展开（与 Bash 一致）。
func expandPrintfVars(s string, vars map[string]string) string {
	if len(vars) == 0 || !strings.ContainsRune(s, '$') {
		return s
	}
	var out strings.Builder
	for i := 0; i < len(s); {
		switch s[i] {
		case '\'':
			j := i + 1
			for j < len(s) && s[j] != '\'' {
				j++
			}
			if j < len(s) {
				j++
			}
			out.WriteString(s[i:j])
			i = j
		case '$':
			if i+1 < len(s) && s[i+1] == '{' {
				if end := strings.IndexByte(s[i+2:], '}'); end >= 0 {
					if val, ok := vars[s[i+2:i+2+end]]; ok {
						out.WriteString(val)
						i += end + 3
						continue
					}
				}
			} else if i+1 < len(s) && isPrintfVarStart(s[i+1]) {
				j := i + 1
				for j < len(s) && isPrintfVarCont(s[j]) {
					j++
				}
				if val, ok := vars[s[i+1:j]]; ok {
					out.WriteString(val)
					i = j
					continue
				}
			}
			out.WriteByte(s[i])
			i++
		default:
			out.WriteByte(s[i])
			i++
		}
	}
	return out.String()
}

func isPrintfVarStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}

func isPrintfVarCont(c byte) bool {
	return isPrintfVarStart(c) || c >= '0' && c <= '9'
}

// printfFormat/printfFormatConsumesArg 的预算上限（1MiB）：超过即放弃精确格式化，
// 转为对原始格式串与参数做保守转义解码，防止长格式串 × 多参数的 O(n²) CPU DoS。
const maxPrintfFormatBytes = 1 << 20

// printfSeg 是预编译后的一段格式：「字面段（已解码转义）」或「一条 % 指令」。
type printfSeg struct {
	lit      string // spec == 0 时有效
	spec     byte   // 转换字符；0 表示字面段
	argCount int    // 消费的参数个数（含 * 动态宽/精度）
	stop     bool   // 字面段中的 \c 终止输出
}

// printfFormat 按 Bash printf 语义格式化：先单次 O(|format|) 预编译格式为
// 字面段+指令片段（消除重复格式循环对 format 的反复重扫），每条 % 指令逐组参数
// 重复消费（参数不足即结束）；* 动态宽/精度先消费对应参数并继续解析 %b 等
// 转换字符，%b 走专用反斜杠解码器（含 \0NNN / \c）；\u(1~4 位) / \U(1~8 位)
// 转 UTF-8。输出/格式超预算时 fail-closed 保守解码所有原始参数（宁多判）。
func printfFormat(format string, args []string) string {
	segs, hasArg, ok := compilePrintfFormat(format)
	if !ok {
		return printfConservativeArgs(format, args)
	}
	var out strings.Builder
	ai := 0
	for {
		if out.Len() > maxPrintfFormatBytes {
			return printfConservativeArgs(format, args)
		}
		progress := false
		exhausted := false
		for _, seg := range segs {
			if seg.stop {
				return out.String()
			}
			if seg.spec == 0 {
				out.WriteString(seg.lit)
				if out.Len() > maxPrintfFormatBytes {
					return printfConservativeArgs(format, args)
				}
				continue
			}
			if seg.argCount <= 0 {
				continue // 防御：零/负 argCount 指令不得消费参数（避免 args[-1] 越界）
			}
			if ai+seg.argCount > len(args) {
				exhausted = true // 参数不足，结束输出
				break
			}
			// 动态宽/精度参数自身也按 printf 转义口径保守解码并入输出（宁多判）。
			for k := 0; k < seg.argCount-1; k++ {
				dec, _ := printfDecodeEscapes(args[ai+k], true)
				out.WriteString(dec)
			}
			arg := args[ai+seg.argCount-1]
			ai += seg.argCount
			progress = true
			if seg.spec == 'b' {
				dec, stop := printfDecodeBackslash(arg)
				out.WriteString(dec)
				if stop {
					return out.String()
				}
			} else {
				out.WriteString(arg)
			}
			if out.Len() > maxPrintfFormatBytes {
				return printfConservativeArgs(format, args)
			}
		}
		if exhausted || !progress || !hasArg {
			break
		}
	}
	return out.String()
}

// compilePrintfFormat 单次线性扫描把 format 编成字面段+指令片段；
// 同时返回是否存在消费参数的指令；字面总量超预算时返回 ok=false。
func compilePrintfFormat(format string) ([]printfSeg, bool, bool) {
	var segs []printfSeg
	var lit strings.Builder
	litBytes := 0
	hasArg := false
	flush := func() bool {
		if lit.Len() > 0 {
			litBytes += lit.Len()
			if litBytes > maxPrintfFormatBytes {
				return false
			}
			segs = append(segs, printfSeg{lit: lit.String()})
			lit.Reset()
		}
		return true
	}
	for i := 0; i < len(format); i++ {
		c := format[i]
		if c == '\\' && i+1 < len(format) {
			dec, next, stop := printfDecodeEscapeAt(format, i+1, false)
			lit.WriteString(dec)
			i = next
			if stop {
				if !flush() {
					return nil, false, false
				}
				segs = append(segs, printfSeg{stop: true})
				return segs, hasArg, true
			}
		} else if c != '%' {
			lit.WriteByte(c)
		} else {
			spec, last, argCount := printfParseDirective(format, i+1)
			if spec == '%' {
				lit.WriteByte('%')
				i = last
			} else if spec == 0 || argCount <= 0 {
				// 非法转换字符（如 %p/%m）或末尾孤立 %：按字面保留整条 % 指令，
				// 不生成 argCount<=0 的消费参数 printfSeg（否则 printfFormat 取 args[-1] panic）。
				lit.WriteString(format[i : last+1])
				i = last
			} else {
				if !flush() {
					return nil, false, false
				}
				segs = append(segs, printfSeg{spec: spec, argCount: argCount})
				hasArg = true
				i = last
			}
		}
		if lit.Len() > maxPrintfFormatBytes {
			return nil, false, false
		}
	}
	if !flush() {
		return nil, false, false
	}
	return segs, hasArg, true
}

// printfConservativeArgs 预算超限时的 fail-closed 兜底：按 printf 转义口径
// 全量解码格式串与所有原始参数（宁多判），总开销 O(|format|+|args|)。
func printfConservativeArgs(format string, args []string) string {
	var out strings.Builder
	dec, _ := printfDecodeEscapes(format, true)
	out.WriteString(dec)
	for _, arg := range args {
		out.WriteByte(' ')
		d, _ := printfDecodeEscapes(arg, true)
		out.WriteString(d)
	}
	return out.String()
}

// printfParseDirective 解析 format[pos:] 起的一条 printf 格式指令，
// 返回转换字符、指令末字符下标及消费的参数个数（* 动态宽/精度各消费 1 个）。
func printfParseDirective(format string, pos int) (byte, int, int) {
	i := pos
	stars := 0
	for i < len(format) {
		c := format[i]
		if c == '%' {
			return '%', i, 0
		}
		if c == '*' {
			stars++
			i++
			continue // 动态宽/精度：先消费对应参数，继续解析转换字符与 %b
		}
		if (c >= '0' && c <= '9') || c == '\'' || strings.ContainsRune("-+ #.lhjztL", rune(c)) {
			i++
			continue
		}
		break
	}
	if i >= len(format) {
		return 0, len(format) - 1, stars
	}
	spec := format[i]
	if strings.IndexByte("bscdiuoxXfFeEgGaAq", spec) >= 0 {
		return spec, i, stars + 1
	}
	return spec, i, stars
}

// printfDecodeBackslash 对 %b 参数做专用反斜杠解码，返回 (解码文本, 是否遇 \c 截断)。
func printfDecodeBackslash(s string) (string, bool) {
	return printfDecodeEscapes(s, true)
}

// printfDecodeEscapes 解码 printf 格式串或 %b 参数里的反斜杠转义（argMode=true
// 用于 %b 的 \0NNN 口径），返回 (解码文本, 是否遇 \c 截断)。
// 与 decodeAnsiCBody 的差异：\u 1~4 位、\U 1~8 位十六进制且转 UTF-8。
func printfDecodeEscapes(s string, argMode bool) (string, bool) {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			dec, next, stop := printfDecodeEscapeAt(s, i+1, argMode)
			out.WriteString(dec)
			i = next
			if stop {
				return out.String(), true
			}
			continue
		}
		out.WriteByte(s[i])
	}
	return out.String(), false
}

// printfDecodeEscapeAt 解码 s[pos] 起的一条 printf 转义（pos 为 '\\' 后一字节），
// 返回 (解码文本, 该转义末字符下标, 是否 \c 终止)。
func printfDecodeEscapeAt(s string, pos int, argMode bool) (string, int, bool) {
	if pos >= len(s) {
		return `\`, pos - 1, false
	}
	c := s[pos]
	switch c {
	case 'x':
		j := pos + 1
		end := j + 2
		if end > len(s) {
			end = len(s)
		}
		k := j
		for k < end && isHexDigit(s[k]) {
			k++
		}
		if k > j {
			v, _ := strconv.ParseUint(s[j:k], 16, 8)
			return string([]byte{byte(v)}), k - 1, false
		}
	case 'u', 'U':
		n := 4
		if c == 'U' {
			n = 8
		}
		j := pos + 1
		end := j + n
		if end > len(s) {
			end = len(s)
		}
		k := j
		for k < end && isHexDigit(s[k]) {
			k++
		}
		if k > j {
			if v, err := strconv.ParseUint(s[j:k], 16, 32); err == nil &&
				v <= 0x10ffff && !(v >= 0xd800 && v <= 0xdfff) {
				return string(utf8.AppendRune(nil, rune(v))), k - 1, false
			}
		}
	case '0', '1', '2', '3', '4', '5', '6', '7':
		maxDigits := 3
		if argMode && c == '0' && pos+1 < len(s) && s[pos+1] >= '0' && s[pos+1] <= '7' {
			maxDigits = 4 // %b 的 \0NNN：0 后最多 3 位八进制
		}
		j := pos
		end := pos + maxDigits
		if end > len(s) {
			end = len(s)
		}
		for j < end && s[j] >= '0' && s[j] <= '7' {
			j++
		}
		v, _ := strconv.ParseUint(s[pos:j], 8, 16)
		return string([]byte{byte(v)}), j - 1, false
	case 'c':
		return "", pos, true
	case 'n':
		return "\n", pos, false
	case 't':
		return "\t", pos, false
	case 'r':
		return "\r", pos, false
	case 'a':
		return "\a", pos, false
	case 'b':
		return "\b", pos, false
	case 'f':
		return "\f", pos, false
	case 'v':
		return "\v", pos, false
	case 'e', 'E':
		return "\x1b", pos, false
	default:
		return string(c), pos, false
	}
	return string(c), pos, false // 畸形转义保留字面，绝不吞路径段
}

// printfShellWords 按 shell 引号规则切词，保留原始引号与反斜杠供后续解码处理。
func printfShellWords(s string) []string {
	var words []string
	var cur strings.Builder
	inWord := false
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '\\' && i+1 < len(s):
			cur.WriteByte(s[i])
			cur.WriteByte(s[i+1])
			i++
			inWord = true
		case s[i] == '\'':
			cur.WriteByte(s[i])
			for i++; i < len(s) && s[i] != '\''; i++ {
				cur.WriteByte(s[i])
			}
			if i < len(s) {
				cur.WriteByte(s[i])
			}
			inWord = true
		case s[i] == '"':
			cur.WriteByte(s[i])
			for i++; i < len(s); i++ {
				if s[i] == '\\' && i+1 < len(s) {
					cur.WriteByte(s[i])
					cur.WriteByte(s[i+1])
					i++
					continue
				}
				cur.WriteByte(s[i])
				if s[i] == '"' {
					break
				}
			}
			inWord = true
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r':
			if inWord {
				words = append(words, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(s[i])
			inWord = true
		}
	}
	if inWord {
		words = append(words, cur.String())
	}
	return words
}

// printfUnquote 剥掉 shell 引号；双引号内的 \\/\" /\$/\` 由 shell 去一层，
// \x2e 等序列保留给 printf（与 decodeAnsiCBody）继续解码。
func printfUnquote(word string) string {
	var b strings.Builder
	for i := 0; i < len(word); i++ {
		switch {
		case word[i] == '\'':
			for i++; i < len(word) && word[i] != '\''; i++ {
				b.WriteByte(word[i])
			}
		case word[i] == '"':
			for i++; i < len(word); i++ {
				if word[i] == '"' {
					break
				}
				if word[i] == '\\' && i+1 < len(word) {
					next := word[i+1]
					if next == '\\' || next == '"' || next == '$' || next == '`' {
						b.WriteByte(next)
						i++
						continue
					}
				}
				b.WriteByte(word[i])
			}
		case word[i] == '\\' && i+1 < len(word):
			i++
			b.WriteByte(word[i])
		default:
			b.WriteByte(word[i])
		}
	}
	return b.String()
}

// stringValues 递归取出 JSON 里的所有字符串值。
func stringValues(v any, out *[]string) {
	switch t := v.(type) {
	case string:
		*out = append(*out, t)
	case []any:
		for _, e := range t {
			stringValues(e, out)
		}
	case map[string]any:
		for _, e := range t {
			stringValues(e, out)
		}
	}
}

// joinWithBaseChecked 把候选路径按工作目录展开成可判定的绝对路径（P0-2）。
//
// 相对路径必须相对工具的工作目录解释：入参里的 `../../../jwt.key` 里的 .. 层数
// 就是按工作目录算的（工作目录 = <data>/sessions/<key>，三层 .. 才回到 /app）。
// 与旧版不同，不再先 filepath.Join/Clean 词法消解 .. 再 EvalSymlinks，而是逐段
// 从左到右现形（遇软链先 EvalSymlinks 已解析前缀，再处理后续 ..）；解析失败报错
// 由调用方 fail-closed。stopAtGlob 让 glob 元字符段及其后续保持字面形态。
func joinWithBaseChecked(p, base string) (string, error) {
	return resolveLeftToRight(rawAbs(p, base), true)
}

// joinWithBase 保留既有签名（供 shellBases 等复用）：成功时与 joinWithBaseChecked
// 同口径逐段解析；失败退回词法归一，真正打开文件时仍由 resolveReal fail-closed。
func joinWithBase(p, base string) string {
	if out, err := joinWithBaseChecked(p, base); err == nil {
		return out
	}
	return lexicalAbs(p, base)
}

// CheckInputPaths 判定工具入参里是否携带指向平台秘密的路径。
//
// workingDir 是工具进程的工作目录（norma 的 permission.Context.WorkingDir）；
// 为空时按进程 CWD 处理。
//
// 两段判定：
//  1. 字符串层：把候选路径按工作目录展开并 Clean 后，直接比对秘密清单。
//     命中即拒 —— 这一段不碰文件系统，所以大内容块上也不产生 syscall。
//  2. 真实路径层：统一走 resolveReal（A-11），抓「软链指向密钥」「父目录是软链」
//     「悬空符号链接」这几种字符串层看不出来的形态；不存在路径按最深已存在
//     父目录解析后判定，不再「不存在就跳过」。
func CheckInputPaths(toolName string, input []byte, workingDir string) error {
	var v any
	if err := json.Unmarshal(input, &v); err != nil {
		return nil // 解析不了交给工具自己报错，不因格式问题误伤
	}
	var strs []string
	stringValues(v, &strs)

	// A-P1-4：file:// / file:/ URI 的路径段是本地文件路径，不能与 http:// 等
	// 出网 URL 一并整段剥离；提取路径作为额外扫描源走完整判定。
	var uriPaths []string
	for _, s := range strs {
		uriPaths = append(uriPaths, fileURICandidates(s)...)
	}
	strs = append(strs, uriPaths...)
	// Tier-0（A-16）：`$'...'` / `$"..."` 就地解码后的扫描源并入现形判定，
	// 覆盖 `cat $'/app/jwt\x2ekey'` 等 ANSI-C 引用形态；无此类引用零开销。
	var ansiSources []string
	for _, s := range strs {
		ansiSources = append(ansiSources, AnsiCQuoteSources(s)...)
	}
	strs = append(strs, ansiSources...)
	// Tier-0（A-16，Step3 P1）：`$(printf ...)` / `` `printf ...` `` 的格式串
	// 转义解码后并入扫描源，覆盖 `cat $(printf '/app/jwt\x2ekey')` 等现形形态。
	var printfSources []string
	for _, s := range strs {
		printfSources = append(printfSources, PrintfFormatSources(s)...)
	}
	strs = append(strs, printfSources...)
	// A-P0-3：Grep/Glob 的 path 与通配位组合后才现形为秘密，补进扫描源。
	// A-P0-1：map 取值统一按 EqualFold 折叠归一，≥2 折叠键（含转义等价）
	// fail-closed 拒绝，不得照执行侧 json.Unmarshal 结构体挑后值。
	in, dup := FoldedInputMap(input)
	if dup {
		return fmt.Errorf("拒绝 %s: 工具入参存在 ≥2 个大小写折叠/转义等价键——按拒绝处理", toolName)
	}
	if in != nil {
		strs = append(strs, searchComboCandidates(toolName, in)...)
		if err := checkRecursiveSearchRoot(toolName, in, workingDir); err != nil {
			return fmt.Errorf("拒绝 %s: %w", toolName, err)
		}
	}
	// A7-P2-1：根目录 "/" 的保守拒只在无文件过滤位时生效；带过滤位的
	// Grep/Glob 由 checkRecursiveSearchRoot 按过滤位命中判定，候选路径判定
	// 同步沿用该口径，避免同一入参两层判定漂移。
	hasFilter := hasRecursiveFileFilter(toolName, in)

	seen := make(map[string]bool)
	judge := func(cand, base string) error {
		key := cand + "\x00" + base
		if seen[key] {
			return nil
		}
		seen[key] = true
		return checkCandidate(toolName, cand, base, hasFilter)
	}
	for _, s := range strs {
		s = urlLikeRe.ReplaceAllString(s, " ")
		// A1（0.18.4）：命令串里的 cd/pushd 与变量赋值会改变路径候选的落点，
		// 裸名与相对路径不能只按 workingDir 解析。赋值表先展开成一个额外扫描源，
		// 每个扫描源各自算自己的 cd 目标（`cd $p` 展开后才知道是哪）。
		vars := shellVars(s)
		sources := []string{s}
		if len(vars) > 0 {
			if expanded := expandVars(s, vars); expanded != s {
				sources = append(sources, expanded)
			}
		}
		for _, src := range sources {
			cdDirs := shellBases(src, workingDir)
			hasVarRef := strings.ContainsAny(src, "$`")
			bases := append([]string{workingDir}, cdDirs...)
			// P1-6：tokenSplitter 含 [ ] { } ,，直接切 token 会把
			// /app/[c]onfig.json、/app/{conf,other}ig.json 拆成无害碎片。
			// 切分前先按「不切开 glob」的分隔符取完整片段，再做有界花括号展开，
			// 然后按各基目录走 glob 保守判定。
			for _, chunk := range GlobPathChunks(src) {
				// STEP3 A-P1-1：对所有含 glob 元字符的片段按各 base 做拒绝模式匹配
				//（不执行 filepath.Glob，避免 SQL count(*) 误伤），再对真实路径形态
				// 追加展开校验；cd /app && cat jwt.ke? 这类裸名通配也被覆盖。
				if !HasGlobMeta(chunk) {
					continue
				}
				for _, variant := range BraceVariants(chunk) {
					cands := pathCandidates(variant)
					// P0-2：pathCandidates 会从首个路径起点切后缀，丢掉 `s/../jwt.ke?`
					// 的前导 `s`（软链）；整段相对路径也必须是候选，才能逐段现形。
					if strings.ContainsRune(variant, '/') && !pathStart(variant, 0) {
						cands = append(cands, variant)
					}
					for _, cand := range cands {
						for _, base := range bases {
							if err := judgeGlobCandidate(cand, base, hasFilter); err != nil {
								return err
							}
						}
					}
				}
			}
			for _, tok := range roleFilteredTokens(src) {
				for _, cand := range tokenCandidates(tok) {
					for _, base := range bases {
						if err := judge(cand, base); err != nil {
							return err
						}
					}
					// 被 $ / ` 切断出来的绝对后缀：前缀不可静态确定（$PWD、$(pwd)、
					// 未赋值的变量），按各基目录再拼一次。
					if hasVarRef && strings.HasPrefix(cand, "/") {
						rel := strings.TrimPrefix(cand, "/")
						for _, base := range bases {
							if err := judge(filepath.Join(base, rel), ""); err != nil {
								return err
							}
						}
					}
				}
			}
		}
	}
	return nil
}

// roleFilteredTokens 把命令串切成 token，并按 argv 角色剔除「搜索模式/脚本/
// 程序位」（C-PG-1，0.18.118）：读秘密正是要拦的，所以不做只读豁免；只剔除
// 不会被当作文件路径消费的参数位。解析失败退回整串切分（宁多判）。
//
// A7-P0-1：parseSegment 会把重定向目标从 Argv 剥离进 Redirs，而输入/输出
// 重定向都是真实文件访问（`cat </opt/artex/master.key`、`echo x >/opt/...`）。
// 因此把非无害设备目标一并并入候选，走既有 checkCandidate → denyReason(real)，
// 覆盖 ARTEX_MASTER_KEY_FILE 等动态登记秘密与软链现形；仅排除 /dev/null 等
// 无害设备与 heredoc/here-string/fd 复制目标，不新增误伤。
func roleFilteredTokens(s string) []string {
	split := func(v string) []string {
		return strings.FieldsFunc(v, func(r rune) bool { return strings.ContainsRune(tokenSplitter, r) })
	}
	p := shellcmd.Parse(s)
	if !p.OK {
		return split(s)
	}
	var out []string
	for _, seg := range p.Segments {
		skip := make([]bool, len(seg.Argv))
		skipRoleArgs(seg.Argv, skip)
		for i, arg := range seg.Argv {
			if skip[i] {
				continue
			}
			out = append(out, split(arg)...)
		}
		for _, rd := range seg.Redirs {
			if shellcmd.IsHarmlessRedirTarget(rd.Op, rd.Target) {
				continue
			}
			out = append(out, split(rd.Target)...)
		}
	}
	return out
}

// skipRoleArgs 标记不会被当作文件路径消费的参数位：grep 家族的首个模式位、
// sed 脚本位、awk 程序位、find 的模式参数值。未知命令不跳过（宁多判）。
//
// P2：`-f FILE`（grep/rg/sed/awk 从文件读模式或脚本）的 FILE 是【文件操作数】，
// 不是可以跳过的内容模式；此前首个非旗标位被一律跳过会漏判
// `grep -f /opt/keys/master.key target.txt`。遇到 -f/--file 即停止跳过后续位置参数，
// 让所有文件操作数都进入路径判定（宁多判，不新增放行）。
func skipRoleArgs(argv []string, skip []bool) {
	if len(argv) == 0 {
		return
	}
	switch argv[0] {
	case "grep", "egrep", "fgrep", "rg", "sed", "awk":
		for i := 1; i < len(argv); i++ {
			arg := argv[i]
			if arg == "--" {
				// 选项结束，下一个位置参数是模式/脚本位（除非已由 -f 提供）。
				continue
			}
			if strings.HasPrefix(arg, "-") {
				if arg == "-f" || arg == "--file" ||
					strings.HasPrefix(arg, "-f") && len(arg) > 2 ||
					strings.HasPrefix(arg, "--file=") {
					return // -f 的操作数是文件，不得跳过任何后续位置参数
				}
				continue
			}
			skip[i] = true
			return
		}
	case "find":
		for i := 1; i < len(argv); i++ {
			switch argv[i] {
			case "-name", "-iname", "-path", "-ipath", "-regex", "-iregex", "-lname", "-ilname", "-wholename":
				if i+1 < len(argv) {
					skip[i+1] = true
					i++
				}
			}
		}
	}
}

// checkCandidate 对单个候选按给定基目录做「字符串层 + 真实路径层」两段判定
// （A-11 口径；0.18.4 起供 workingDir 与各 cd 目标复用，报错文案不变）。
// judgeGlobCandidate 对含 glob 元字符的候选做「模式层拒绝 + 真实路径展开」。
// 模式层按 base 拼接后只做 globCouldMatch（不展开目录），既覆盖 cd 后的裸名
// 通配符（jwt.ke?），也不把 SQL count(*) 等非路径片段误当 glob。
func judgeGlobCandidate(cand, base string, hasFileFilter bool) error {
	joined, err := joinWithBaseChecked(cand, base)
	if err != nil {
		return err
	}
	if err := denyGlobPattern(joined); err != nil {
		return err
	}
	if looksLikePathWithGlob(cand) {
		return checkGlobPath(cand, base, hasFileFilter)
	}
	return nil
}

func checkCandidate(toolName, cand, base string, hasFileFilter bool) error {
	if HasGlobMeta(cand) {
		if err := judgeGlobCandidate(cand, base, hasFileFilter); err != nil {
			return fmt.Errorf("拒绝 %s 的路径 %q: %w", toolName, cand, err)
		}
		return nil
	}
	cleaned, err := joinWithBaseChecked(cand, base)
	if err != nil {
		return fmt.Errorf("拒绝 %s 的路径 %q: %w", toolName, cand, err)
	}
	if err := denyReason(cleaned, hasFileFilter); err != nil {
		return fmt.Errorf("拒绝 %s 的路径 %q: %w", toolName, cand, err)
	}
	real, err := resolveReal(cand, base)
	if err != nil {
		return fmt.Errorf("拒绝 %s 的路径 %q: %w", toolName, cand, err)
	}
	if err := denyReason(real, hasFileFilter); err != nil {
		return fmt.Errorf("拒绝 %s 的路径 %q（真实路径 %s）: %w", toolName, cand, real, err)
	}
	return nil
}

// tokenCandidates 给出单个 token 的全部路径候选。
//
// 有路径起点（/ ~/ ../ ..）的 token 按后缀切出候选（见 pathCandidates）；
// 完全没有路径起点的裸 token 整体作为一个候选（A-11）：`cd /app && cat jwt.key`
// 里的 jwt.key 单独成 token，此前整段被漏掉。裸候选收紧上限——它本质是文件名，
// 超长 token 是压缩文本之类的杂物，不值得为它逐层爬文件系统。
func tokenCandidates(tok string) []string {
	cands := tokenCandidatesPlain(tok)
	for _, src := range AnsiCQuoteSources(tok) {
		cands = append(cands, tokenCandidatesPlain(src)...)
	}
	for _, src := range PrintfFormatSources(tok) {
		cands = append(cands, tokenCandidatesPlain(src)...)
	}
	return cands
}

// tokenCandidatesPlain 对单个（已解码或不含 ANSI-C 引用的）token 提取路径候选。
func tokenCandidatesPlain(tok string) []string {
	cands := pathCandidates(tok)
	bare := strings.TrimRight(tok, ".,;:!)\"'")
	// 0.18.4：含 / 但无路径起点的 token（`data/traffic/_ca/x.pem`）此前只取「从
	// 第一个 / 起的后缀」，前缀段被丢掉——整段相对路径也必须是一个候选，否则
	// 按子目录相对路径读秘密仍然漏判。
	if bare != "" && len(bare) <= 96 && strings.ContainsRune(bare, '/') && !pathStart(bare, 0) {
		cands = append(cands, bare)
	}
	if len(cands) > 0 {
		return cands
	}
	if bare == "" || len(bare) > 96 || strings.ContainsRune(bare, '/') {
		return nil
	}
	return []string{bare}
}

// ============================================================================
// P1-6：glob 通配符保守判定
//
// `cat /app/conf?g.json` 在入参里没有 /app/config.json 这个字面子串，Bash
// 路径名展开后才现形；resolveReal 对不存在的模式只会回退到父目录锚点，
// 得到字面的 `/app/conf?g.json`，两段字符串判定都会漏掉。
//
// 口径（宁多判不漏判）：
//  1. 模式层：模式能否展开命中任何已登记秘密（含仅凭字面前缀的保守命中）；
//  2. 展开层：filepath.Glob 实际展开后的每一项再走 resolveReal + denyReason，
//     抓「glob 命中指向秘密的软链」。
// ============================================================================

// globChunkSplitter 比 tokenSplitter 更窄：刻意不切开 [ ] { } ,，
// 以便 /app/[c]onfig.json、/app/{conf,other}ig.json 在切 token 之前保持完整。
const globChunkSplitter = " \t\r\n\"'`;|&<>()$"

// GlobPathChunks 按 shell 分隔符切出保留 glob 元字符的片段（供 guard 预筛复用）。
func GlobPathChunks(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return strings.ContainsRune(globChunkSplitter, r) })
}

// HasGlobMeta 判断路径片段是否含 shell 路径名展开元字符。
func HasGlobMeta(p string) bool {
	return strings.ContainsAny(p, "*?[{")
}

// looksLikePathWithGlob 判定候选是否真是「带通配符的文件路径」。
// 真实路径层只对含路径分隔符的片段做 filepath.Glob；否则 SQL 里的 count(*)、
// 正则 `SELECT *`、JSON 表达式 `(*)` 会被误当 glob 模式展开当前目录并误拒。
func looksLikePathWithGlob(p string) bool {
	if !HasGlobMeta(p) || !strings.Contains(p, "/") {
		return false
	}
	if strings.HasPrefix(p, "/*") || strings.ContainsAny(p, " \t\n\r();\"'") {
		return false
	}
	return true
}

const (
	maxGlobMatches   = 256
	maxBraceVariants = 32
)

// BraceVariants 对 {a,b} / {1..3} 做有界展开（保持导出签名供 guard 预筛复用）。
// 超过 maxBraceVariants 时不再静默截断前 32 项：overflow 时返回「原模式」与
// 「把各花括号组压成 * 的保守模式」，令调用方走 globCouldMatch 保守拒绝（P1-2）。
func BraceVariants(s string) []string {
	out, _ := BraceVariantsBounded(s)
	return out
}

// BraceVariantsBounded 返回有界展开结果及是否超限/超深度。
// overflow=true 时 out 只含保守模式形态（原串 + 花括号压成 *），
// 调用方必须 fail-closed 或走保守 globCouldMatch，不得按 32 项子集放行。
func BraceVariantsBounded(s string) ([]string, bool) {
	var out []string
	overflow := false
	var expand func(string, int)
	expand = func(cur string, depth int) {
		if overflow || len(out) >= maxBraceVariants {
			overflow = true
			return
		}
		if depth > 4 {
			overflow = true
			return
		}
		start := strings.IndexByte(cur, '{')
		if start < 0 {
			out = append(out, cur)
			return
		}
		end := matchingBraceEnd(cur, start)
		if end < 0 {
			out = append(out, cur)
			return
		}
		alts, ovf := braceAlts(cur[start+1 : end])
		if ovf {
			overflow = true
			return
		}
		if len(alts) < 2 {
			out = append(out, cur)
			return
		}
		for _, alt := range alts {
			expand(cur[:start]+alt+cur[end+1:], depth+1)
			if overflow {
				return
			}
		}
	}
	expand(s, 0)
	if overflow {
		return []string{s, braceCollapse(s)}, true
	}
	if len(out) == 0 {
		return []string{s}, false
	}
	return out, false
}

// matchingBraceEnd 找与 start 处 { 配对的 } 下标，找不到返回 -1。
func matchingBraceEnd(s string, start int) int {
	end, level := -1, 0
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '{':
			level++
		case '}':
			level--
			if level == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	return end
}

// braceCollapse 把每个平衡花括号组压成 *（不跨 /），供 globCouldMatch 做
// 保守模式命中判定：`/app/{a1..a8,j}{wt,b1..b3}.key` → `/app/**.key`，
// 可命中 `/app/jwt.key`。
func braceCollapse(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == '{' {
			if end := matchingBraceEnd(s, i); end >= 0 {
				b.WriteByte('*')
				i = end + 1
				continue
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// braceAlts 展开单个平衡花括号组的内容；无法安全有界展开时返回 overflow=true
// （A-P0-4）。尤其 `{a..z}` 这类非整数范围在旧版返回 nil ⇒ overflow=false，
// `cat /{a..z}pp/jwt.key` 静默忽略花括号从而绕过 P1-2；现在一律标记 overflow，
// 由 BraceVariantsBounded 返回保守模式并 fail-closed 拒绝。
func braceAlts(inner string) ([]string, bool) {
	if strings.Contains(inner, "..") {
		parts := strings.Split(inner, "..")
		if len(parts) == 2 && !strings.ContainsAny(inner, "{},") {
			lo, e1 := strconv.Atoi(parts[0])
			hi, e2 := strconv.Atoi(parts[1])
			if e1 == nil && e2 == nil && hi >= lo && hi-lo < 16 {
				var out []string
				for n := lo; n <= hi; n++ {
					out = append(out, strconv.Itoa(n))
				}
				return out, false
			}
		}
		return nil, true // 非整数/多段/嵌套范围：不得静默忽略
	}
	if strings.ContainsAny(inner, "{}") {
		return nil, true // 复杂嵌套：外层无法安全展平，交保守模式
	}
	var out []string
	last := 0
	for i := 0; i < len(inner); i++ {
		if inner[i] == ',' {
			out = append(out, inner[last:i])
			last = i + 1
		}
	}
	out = append(out, inner[last:])
	if len(out) > 16 {
		// A12-P1：逗号备选超过 16 项时不得返回 (nil,false) 静默丢弃花括号
		// （与整数范围超限返回 (nil,true) 矛盾，会令 `cat /app/{a,b,...,q}wt.key`
		// 的双门放行）；改标 overflow=true，交 BraceVariantsBounded 返回保守
		// 模式并 fail-closed 拒绝。
		return nil, true
	}
	if len(out) < 2 {
		return nil, false
	}
	return out, false
}

// globLiteralPrefix 取首个 glob 元字符之前的字面前缀。
func globLiteralPrefix(pattern string) string {
	if i := strings.IndexAny(pattern, "*?[{"); i >= 0 {
		return pattern[:i]
	}
	return pattern
}

// lastPathSegment 取路径最后一段（末段通配判定用）。
func lastPathSegment(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

// globCouldMatch 判断一个 glob 模式是否可能展开出 literal（含字面前缀保守兜底）。
// path.Match 与 Bash 路径名展开同口径：* / ? / [...] 均不跨 /。
// A-P2-5：前缀覆盖不等于模式可能命中秘密——再要求模式末段与 literal 末段
// 可能匹配（且模式字面不在秘密项之下），让 /app/**/*.go 这类宽根源码检索恢复，
// 同时 /app/**/*.key、/app/**/jwt.key 等命中秘密的组合仍必拒（P0-3 不放松）。
func globCouldMatch(pattern, literal string) bool {
	if ok, err := path.Match(pattern, literal); err == nil && ok {
		return true
	}
	// 模式非法（如未闭合 [）或前缀已经覆盖秘密时仍按「可能命中」拒绝（fail-closed）。
	prefix := globLiteralPrefix(pattern)
	if prefix == "" || prefix == "/" {
		return false
	}
	// A-P2-1：模式字面前缀切入秘密项自身的路径段（如 /run/sec* 对 /run/secrets、
	// /app/data/traffic/_* 对 /app/data/traffic/_ca）时，无论末段新文件名是什么
	// 都保守判命中，与旧版 HasPrefix(literal, prefix) 拒绝面对齐，闭合「秘密目录
	// 前段通配 + 新文件名」写面。要求 prefix 不以 "/" 结尾，避免把 /app/**/*.go
	// 这类仅共享祖先目录的宽根源码检索误拒（不回退 A-P2-5 的收窄）。
	if strings.HasPrefix(literal+"/", prefix) && !strings.HasSuffix(prefix, "/") {
		return true
	}
	if !strings.HasPrefix(literal, prefix) && !strings.HasPrefix(prefix, literal+"/") {
		return false
	}
	// 模式字面落在秘密项之下（如 /run/secrets/**/*.txt 对 /run/secrets）：必拒。
	if strings.HasPrefix(pattern, literal+"/") {
		return true
	}
	if ok, err := path.Match(lastPathSegment(pattern), lastPathSegment(literal)); err == nil {
		return ok
	}
	return true // 末段模式非法：保守按命中处理
}

// hasGlobBeforeDotdot 判断路径模式是否在 glob 段之后仍有 .. 回溯段（A-P1-1）。
// 内核对软链+.. 从左到右现形，而 filepath.Clean / filepath.Glob 只做词法消解，
// 两者语义不一致（`ln -s /app/data s; cat s*/../jwt.key` 会绕过）——这类模式一律
// fail-closed，不交给 Clean/Glob。
func hasGlobBeforeDotdot(p string) bool {
	seenGlob := false
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." && seenGlob {
			return true
		}
		if HasGlobMeta(seg) {
			seenGlob = true
		}
	}
	return false
}

// procSegmentCouldBe 保守判断通配符路径段是否可能等于字面段（非法模式按可能命中）。
func procSegmentCouldBe(seg, literal string) bool {
	if ok, err := path.Match(seg, literal); err == nil {
		return ok
	}
	return true
}

// globCouldHitProc 判断通配符模式是否可能落到 /proc/<pid>/{environ,cmdline,...}、
// /proc/<pid>/task/<tid>/{environ,cmdline,...}，或覆盖 /proc/<pid>/{task,fd}
// 这类可经软链读明文文件的递归根（A-P1-1）。
func globCouldHitProc(pattern string) bool {
	if !strings.HasPrefix(pattern, "/proc/") {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(pattern, "/proc/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[0] == "." || parts[0] == ".." {
		return false
	}
	// 祖先段覆盖 /proc/<pid>/task、/proc/<pid>/fd、
	// /proc/<pid>/task/<tid> 与 /proc/<pid>/task/<tid>/fd。
	if len(parts) == 2 && (procSegmentCouldBe(parts[1], "fd") || procSegmentCouldBe(parts[1], "task")) ||
		len(parts) == 3 && procSegmentCouldBe(parts[1], "task") ||
		len(parts) == 4 && procSegmentCouldBe(parts[1], "task") && procSegmentCouldBe(parts[3], "fd") {
		return true
	}
	idxs := []int{1}
	if len(parts) >= 4 {
		idxs = append(idxs, 3) // 覆盖 task/<tid>/<entry> 与 */../*/<entry> 通配形态
	}
	for _, idx := range idxs {
		for _, s := range procSecrets {
			if ok, err := path.Match(parts[idx], s); err == nil && ok {
				return true
			}
		}
	}
	return false
}

// ConservativeGlobHitsSecret 对花括号展开溢出的模式按保守 globCouldMatch
// 判定是否可能命中已登记秘密或 /proc 保护段，供 guard 短路表与
// denyGlobPattern 保持同一纵深口径（A-P2-6）。
func ConservativeGlobHitsSecret(pattern string) bool {
	if hasGlobBeforeDotdot(pattern) {
		return true
	}
	for _, p := range []string{filepath.Clean(pattern), filepath.Clean(braceCollapse(pattern))} {
		for _, e := range secretEntries() {
			if globCouldMatch(p, e) {
				return true
			}
		}
		if globCouldHitProc(p) {
			return true
		}
	}
	return false
}

// GlobHitsPlatformSecret 保守判断 glob 模式是否可能命中已登记的平台秘密。
// 供 guard/shortcircuit.go 的字符串预筛复用；不判 /proc 段（那里由短路表按既有
// 本地侦察豁免口径专门处理，例如 /proc/*/cmdline 仍放行）。
func GlobHitsPlatformSecret(pattern string) bool {
	// A-P1-1：glob 段后含 .. 的词法清洗不可信，保守判命中（短路表据此 fail-closed）。
	if hasGlobBeforeDotdot(pattern) {
		return true
	}
	entries := secretEntries()
	for _, variant := range BraceVariants(pattern) {
		if hasGlobBeforeDotdot(variant) {
			return true
		}
		p := filepath.Clean(variant)
		for _, e := range entries {
			if globCouldMatch(p, e) {
				return true
			}
		}
	}
	return false
}

func denyGlobPattern(pattern string) error {
	// Tier-0（A-16）：ANSI-C 引用与 printf 格式串里的 \xHH 等转义解码后才现形为 glob 秘密模式。
	for _, src := range AnsiCQuoteSources(pattern) {
		if err := denyGlobPatternPlain(src); err != nil {
			return err
		}
	}
	for _, src := range PrintfFormatSources(pattern) {
		if err := denyGlobPatternPlain(src); err != nil {
			return err
		}
	}
	return denyGlobPatternPlain(pattern)
}

func denyGlobPatternPlain(pattern string) error {
	// A-P1-1：不把 glob+.. 模式交给 filepath.Clean / 模式匹配。
	if hasGlobBeforeDotdot(pattern) {
		return fmt.Errorf("glob 模式 %q 在通配符段后含 .. 回溯——按拒绝处理", pattern)
	}
	entries := secretEntries()
	variants, overflow := BraceVariantsBounded(pattern)
	// P1-2：超限不得静默按前 maxBraceVariants 项放行；路径形态直接 fail-closed，
	// 非路径形态（SQL count(*) 等）继续只走保守模式匹配，不扩大误伤面。
	if overflow && looksLikePathWithGlob(pattern) {
		return fmt.Errorf("花括号路径模式 %q 展开超过 %d 项——按拒绝处理", pattern, maxBraceVariants)
	}
	for _, variant := range variants {
		if hasGlobBeforeDotdot(variant) {
			return fmt.Errorf("glob 模式 %q 在通配符段后含 .. 回溯——按拒绝处理", variant)
		}
		p := filepath.Clean(variant)
		for _, e := range entries {
			if globCouldMatch(p, e) {
				return fmt.Errorf("通配符路径可能命中 ARTEX 平台自身的凭据/控制面文件 (%s)", e)
			}
		}
		if globCouldHitProc(p) {
			return fmt.Errorf("通配符路径可能命中进程环境入口 (%s)", p)
		}
	}
	return nil
}

// checkGlobPath 是含 glob 元字符候选的统一判定入口（Check 与 tokens 层共用）。
func checkGlobPath(cand, base string, hasFileFilter bool) error {
	// Tier-0（A-16）：解码后的 ANSI-C 引用与 printf 格式串候选同样走 glob 现形与秘密根判定。
	for _, src := range AnsiCQuoteSources(cand) {
		if err := checkGlobPathPlain(src, base, hasFileFilter); err != nil {
			return err
		}
	}
	for _, src := range PrintfFormatSources(cand) {
		if err := checkGlobPathPlain(src, base, hasFileFilter); err != nil {
			return err
		}
	}
	return checkGlobPathPlain(cand, base, hasFileFilter)
}

func checkGlobPathPlain(cand, base string, hasFileFilter bool) error {
	// A-P1-1：含 glob 且余段含 .. 的模式一律 fail-closed，不进 Clean/Glob。
	if hasGlobBeforeDotdot(cand) {
		return fmt.Errorf("glob 模式 %q 在通配符段后含 .. 回溯——按拒绝处理", cand)
	}
	variants, overflow := BraceVariantsBounded(cand)
	if overflow && looksLikePathWithGlob(cand) {
		return fmt.Errorf("花括号路径模式 %q 展开超过 %d 项——按拒绝处理", cand, maxBraceVariants)
	}
	for _, variant := range variants {
		if hasGlobBeforeDotdot(variant) {
			return fmt.Errorf("glob 模式 %q 在通配符段后含 .. 回溯——按拒绝处理", variant)
		}
		joined, err := joinWithBaseChecked(variant, base)
		if err != nil {
			return err
		}
		if err := denyGlobPattern(joined); err != nil {
			return err
		}
		matches, err := filepath.Glob(joined)
		if err != nil {
			return fmt.Errorf("glob 模式 %q 无法解析（%v）——按拒绝处理", joined, err)
		}
		if len(matches) > maxGlobMatches {
			return fmt.Errorf("glob 模式 %q 展开超过 %d 项——按拒绝处理", joined, maxGlobMatches)
		}
		for _, m := range matches {
			real, err := resolveReal(m, "")
			if err != nil {
				return fmt.Errorf("展开为 %s: %w", m, err)
			}
			if err := denyReason(real, hasFileFilter); err != nil {
				return fmt.Errorf("展开为 %s: %w", m, err)
			}
		}
	}
	return nil
}
