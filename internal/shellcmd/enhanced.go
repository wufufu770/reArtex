package shellcmd

// C-SHL-2（0.18.112）：增强解析入口。与 legacy 入口并存：
//   - Parse 处理引号外转义、$()/反引号/进程替换、heredoc 正文、重定向与 2>&1；
//   - legacy 入口（parse.go）逐字不变，删除语义判定继续用它。
//
// 解析是保守的：任何不闭合/无法确定的形态返回 OK=false；含命令替换或
// heredoc 的段由 HasSubst/HasHeredoc 显式标记，只读判定据此一律拒绝
// （宁可少豁免，不可放行）。

import "strings"

// Redir 是一个重定向（Op 如 ">", ">>", "<", ">&", "<<", "<<<"；Target 是目标）。
type Redir struct {
	Op     string
	Target string
}

// Segment 是命令链里的一段。
type Segment struct {
	Raw        string
	Argv       []string
	Redirs     []Redir
	HasSubst   bool // 含 $() / 反引号 / <() / >()
	HasHeredoc bool // 含 << 或 <<< 的正文形态
	HasAnsiC   bool // 含 $'...' ANSI-C 引用（解码后一律 fail-closed）
}

// Parsed 是 Parse 的结果。OK=false 表示无法解析（引号/替换不闭合等）。
type Parsed struct {
	Segments []Segment
	OK       bool
}

// Parse 解析命令链。
func Parse(cmd string) Parsed {
	cleaned, heredoc := blankHeredocBodies(cmd)
	segs, ok := splitSegments(cleaned)
	if !ok {
		return Parsed{OK: false}
	}
	out := make([]Segment, 0, len(segs))
	for _, raw := range segs {
		out = append(out, parseSegment(raw, heredoc))
	}
	return Parsed{Segments: out, OK: true}
}

// blankHeredocBodies 把 heredoc 正文（<<DELIM 之后到 DELIM 行）从命令串里挖掉，
// 避免正文行被当成命令段。返回处理后的串与是否发现过 heredoc。
func blankHeredocBodies(cmd string) (string, bool) {
	r := []rune(cmd)
	var out strings.Builder
	has := false
	sq, dq := false, false
	i := 0
	for i < len(r) {
		ch := r[i]
		switch {
		case !sq && !dq && ch == '$' && i+1 < len(r) && r[i+1] == '\'':
			// $'...' 整体原样保留，避免 \' 误切 heredoc 正文边界。
			_, end, ok := decodeAnsiCQuoted(r, i)
			if ok {
				for k := i; k <= end; k++ {
					out.WriteRune(r[k])
				}
				i = end + 1
			} else {
				out.WriteRune(ch)
				i++
			}
		case ch == '\'' && !dq:
			sq = !sq
			out.WriteRune(ch)
			i++
		case ch == '"' && !sq:
			dq = !dq
			out.WriteRune(ch)
			i++
		case ch == '\\' && !sq && i+1 < len(r):
			out.WriteRune(ch)
			out.WriteRune(r[i+1])
			i += 2
		case !sq && !dq && ch == '<' && i+1 < len(r) && r[i+1] == '<' && (i+2 >= len(r) || r[i+2] != '<'):
			has = true
			out.WriteString("<<")
			i += 2
			if i < len(r) && r[i] == '-' {
				out.WriteRune('-')
				i++
			}
			for i < len(r) && (r[i] == ' ' || r[i] == '\t') {
				out.WriteRune(r[i])
				i++
			}
			var delim strings.Builder
			for i < len(r) && !isSpaceRune(r[i]) && r[i] != '\n' {
				if r[i] == '\'' || r[i] == '"' {
					i++
					continue
				}
				delim.WriteRune(r[i])
				i++
			}
			d := delim.String()
			// 抄完本行剩余部分与换行。
			for i < len(r) && r[i] != '\n' {
				out.WriteRune(r[i])
				i++
			}
			if i < len(r) {
				out.WriteRune('\n')
				i++
			}
			// 跳过正文直到定界符行。
			for i < len(r) && d != "" {
				j := i
				for j < len(r) && r[j] != '\n' {
					j++
				}
				line := strings.TrimSpace(string(r[i:j]))
				if j < len(r) {
					j++
				}
				i = j
				if line == d {
					break
				}
			}
		default:
			out.WriteRune(ch)
			i++
		}
	}
	return out.String(), has
}

// splitSegments 是增强版分段：引号/转义/替换/反引号内的分隔符不切；
// `2>&1` 与 `&>` 里的 & 不切。
func splitSegments(s string) ([]string, bool) {
	var segs []string
	var cur strings.Builder
	sq, dq := false, false
	depth := 0 // $() / <() / >() 嵌套
	bt := false
	r := []rune(s)
	for i := 0; i < len(r); i++ {
		ch := r[i]
		next := rune(0)
		if i+1 < len(r) {
			next = r[i+1]
		}
		switch {
		case !sq && !dq && depth == 0 && !bt && ch == '$' && next == '\'':
			// $'...' 内的 \' 不是单引号结束；整段原样保留，分隔符不切段。
			_, end, ok := decodeAnsiCQuoted(r, i)
			if !ok {
				return nil, false
			}
			for k := i; k <= end; k++ {
				cur.WriteRune(r[k])
			}
			i = end
		case ch == '\'' && !dq && depth == 0 && !bt:
			sq = !sq
			cur.WriteRune(ch)
		case ch == '"' && !sq && depth == 0 && !bt:
			dq = !dq
			cur.WriteRune(ch)
		case ch == '\\' && !sq && depth == 0 && !bt && i+1 < len(r):
			cur.WriteRune(ch)
			cur.WriteRune(r[i+1])
			i++
		case !sq && !dq && !bt && ((ch == '$' && next == '(') || ((ch == '<' || ch == '>') && next == '(')):
			depth++
			cur.WriteRune(ch)
			cur.WriteRune(next)
			i++
		case depth > 0 && ch == '(':
			depth++
			cur.WriteRune(ch)
		case depth > 0 && ch == ')':
			depth--
			cur.WriteRune(ch)
		case !sq && !dq && depth == 0 && ch == '`':
			bt = !bt
			cur.WriteRune(ch)
		case !sq && !dq && depth == 0 && !bt && (ch == ';' || ch == '\n' || ch == '\r' || ch == '|'):
			if ch == '|' && next == '|' {
				i++
			}
			segs = append(segs, cur.String())
			cur.Reset()
		case !sq && !dq && depth == 0 && !bt && ch == '&':
			// 2>&1 / >&2 / &>out：& 属于重定向，不切段。
			if i > 0 && r[i-1] == '>' {
				cur.WriteRune(ch)
				continue
			}
			if next == '>' {
				cur.WriteRune(ch)
				continue
			}
			if next == '&' {
				i++
			}
			segs = append(segs, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(ch)
		}
	}
	if sq || dq || depth > 0 || bt {
		return nil, false
	}
	segs = append(segs, cur.String())
	return segs, true
}

// splitSegmentTokens 以引号/转义感知方式把一段原文拆成 argv 与重定向（A13-P1-1，
// P0-1 词法层补 $'...' ANSI-C 解码与 $"..." 双引号处理）。
// 除独立重定向 token（>out / 2>&1 / &>out）外，还识别 token 内未加引号的
// 紧贴式重定向（word>/path、x>>/tmp/y、2>/tmp/x）：仅整词全数字的 fd 被剥离，
// 其余词前缀（如 file1）完整留作 argv，目标收进 Redirs；引号内与反斜杠转义后的
// < > 保持字面。第三个返回值报告本段是否命中 $'...'（供上层 fail-closed）。
func splitSegmentTokens(raw string) (argv []string, redirs []Redir, hasAnsiC bool) {
	r := []rune(raw)
	sq, dq := false, false
	var cur strings.Builder
	started := false
	redirOp := ""

	at := func(k int) rune {
		if k < len(r) {
			return r[k]
		}
		return 0
	}
	flush := func() {
		if redirOp != "" {
			redirs = append(redirs, Redir{Op: redirOp, Target: cur.String()})
			redirOp = ""
		} else if started {
			argv = append(argv, cur.String())
		}
		cur.Reset()
		started = false
	}

	for i := 0; i < len(r); i++ {
		c := r[i]
		switch {
		case !sq && !dq && c == '$' && at(i+1) == '\'':
			// ANSI-C 引用 $'...'：与 TokenizeArgvLegacyWithAnsiC 共用解码器，
			// 解码结果拼入当前词（相邻引号片段自然拼接），并置 HasAnsiC。
			decoded, end, ok := decodeAnsiCQuoted(r, i)
			if !ok {
				hasAnsiC = true
				return nil, redirs, hasAnsiC
			}
			cur.WriteString(decoded)
			started = true
			hasAnsiC = true
			i = end
		case !sq && !dq && c == '$' && at(i+1) == '"':
			// $"..." 按双引号处理（locale 翻译），不做 ANSI-C 解码、不置 HasAnsiC。
			dq = true
			started = true
			i++
		case c == '\'' && !dq:
			// 与 TokenizeArgvLegacy 同口径：引号只切换状态，不进 argv。
			sq = !sq
			started = true
		case c == '"' && !sq:
			dq = !dq
			started = true
		case c == '\\' && !sq && i+1 < len(r):
			cur.WriteRune(r[i+1])
			i++
			started = true
		case !sq && !dq && isSpaceRune(c):
			// 重定向操作符与其目标之间的空白只是分隔符，不得先 flush 出空目标。
			if redirOp != "" && cur.Len() == 0 {
				continue
			}
			flush()
		case !sq && !dq && redirOp == "" &&
			(c == '<' || c == '>' || (c == '&' && at(i+1) == '>')):
			// <(...) / >(...) 是进程替换，不是重定向（HasSubst 兜底拒绝）。
			if (c == '<' || c == '>') && at(i+1) == '(' {
				cur.WriteRune(c)
				started = true
				continue
			}
			// 仅整词全数字才按 fd 剥离（2>/tmp/x、2>&1）；
			// 其余词前缀（如 file1>out 的 file1）完整作为 argv 词保留。
			word := cur.String()
			allDigits := word != ""
			for j := 0; j < len(word); j++ {
				if word[j] < '0' || word[j] > '9' {
					allDigits = false
					break
				}
			}
			if !allDigits && word != "" {
				argv = append(argv, word)
			}
			cur.Reset()
			started = false
			switch {
			case c == '&' && at(i+1) == '>':
				redirOp, i = "&>", i+1
			case c == '>' && at(i+1) == '>':
				redirOp, i = ">>", i+1
			case c == '>' && at(i+1) == '&':
				redirOp, i = ">&", i+1
			case c == '<' && at(i+1) == '<' && at(i+2) == '<':
				redirOp, i = "<<<", i+2
			case c == '<' && at(i+1) == '<':
				redirOp, i = "<<", i+1
			default:
				redirOp = string(c)
			}
		default:
			cur.WriteRune(c)
			started = true
		}
	}
	flush()
	if sq || dq {
		return nil, redirs, hasAnsiC // 与 TokenizeArgvLegacy 同口径：未闭合引号不产出 argv
	}
	return argv, redirs, hasAnsiC
}

// parseSegment 把一段原文拆成 argv 与重定向。
func parseSegment(raw string, heredoc bool) Segment {
	seg := Segment{Raw: raw}
	seg.HasHeredoc = heredoc && strings.Contains(raw, "<<")
	if strings.Contains(raw, "$(") || strings.Contains(raw, "`") ||
		strings.Contains(raw, "<(") || strings.Contains(raw, ">(") {
		seg.HasSubst = true
	}
	seg.Argv, seg.Redirs, seg.HasAnsiC = splitSegmentTokens(raw)
	return seg
}

// IsHarmlessRedirTarget 报告该重定向是否不构成真实文件访问（A7-P0-1）。
// pathguard 与 sodpolicy 共用此口径收口 parseSegment 剥离出的 Target：
//   - `<<` heredoc 定界符、`<<<` here-string 正文；
//   - `>&<fd>` / `>&-` 文件描述符复制或关闭（`>&file` 仍是真实写文件，不豁免）；
//   - 标准设备/丢弃口 /dev/null、/dev/stdin、/dev/stdout、/dev/stderr。
//
// 其余目标（`<`、`>`、`>>`、`&>`、`>&file` 的文件操作数）一律交由调用方按路径判定。
func IsHarmlessRedirTarget(op, target string) bool {
	t := strings.TrimSpace(strings.Trim(target, `"'`))
	switch op {
	case "<<", "<<<":
		return true
	case ">&":
		return isFdToken(t)
	}
	switch t {
	case "/dev/null", "/dev/stdin", "/dev/stdout", "/dev/stderr":
		return true
	}
	return false
}

// isFdToken 判断目标是否为纯数字文件描述符或 `-`（关闭描述符）。
func isFdToken(s string) bool {
	if s == "" || s == "-" {
		return true
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
