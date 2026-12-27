// Package shellcmd 是 shell 命令字符串的解析底座（C-SHL-1，0.18.111）。
//
// 本包分两个入口：
//   - legacy 语义（SplitChainLegacy / TokenizeArgvLegacy）：从 internal/actionpolicy
//     原样抽取，逐字不变，删除语义判定继续用它，保证判定零漂移；
//   - 增强语义（Parse，后续卡）：引号外转义、命令替换、heredoc、重定向等。
//
// 依赖只有标准库；internal/sodpolicy、internal/sod、intercept、pathguard、guard
// 均可无环导入本包。
package shellcmd

import "strings"

// SplitChainLegacy 按 ; && || | 换行 切分命令链；引号内的分隔符不算。
// 引号不闭合 → ok=false（不能解析）。legacy 语义：反斜杠只在双引号内处理，
// 不识别命令替换/heredoc/重定向。
func SplitChainLegacy(s string) ([]string, bool) {
	var segments []string
	var cur strings.Builder
	sq, dq := false, false // 单引号 / 双引号状态
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case !sq && !dq && r == '$' && i+1 < len(runes) && runes[i+1] == '\'':
			// $'...' 内的 \' 不是单引号结束；整段原样保留，分隔符不切段。
			_, end, ok := decodeAnsiCQuoted(runes, i)
			if !ok {
				return nil, false
			}
			for k := i; k <= end; k++ {
				cur.WriteRune(runes[k])
			}
			i = end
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

// TokenizeArgvLegacy 把一段命令切成 argv（引号感知：引号内空白不切分；引号
// 本身不进入 token）。返回 nil 表示引号不闭合（不能解析）。
//
// P0-1 词法层：与 TokenizeArgvLegacyWithAnsiC 同口径，补齐 bash ANSI-C 引用
// $'...' 解码与 $"..." 双引号处理，使删除/只读判定与执行面 bash -c 的 argv 一致。
func TokenizeArgvLegacy(seg string) []string {
	argv, _ := TokenizeArgvLegacyWithAnsiC(seg)
	return argv
}

// TokenizeArgvLegacyWithAnsiC 与 TokenizeArgvLegacy 同口径，额外返回本段是否
// 命中 ANSI-C 引用 $'...'（hasAnsiC=true 供上层 fail-closed）。不闭合返回 nil argv。
func TokenizeArgvLegacyWithAnsiC(seg string) ([]string, bool) {
	var out []string
	var cur strings.Builder
	started := false
	sq, dq := false, false
	hasAnsiC := false
	runes := []rune(seg)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case !sq && !dq && r == '$' && i+1 < len(runes) && runes[i+1] == '\'':
			decoded, end, ok := decodeAnsiCQuoted(runes, i)
			if !ok {
				return nil, true
			}
			cur.WriteString(decoded)
			started = true
			hasAnsiC = true
			i = end
		case !sq && !dq && r == '$' && i+1 < len(runes) && runes[i+1] == '"':
			// $"..." 是双引号（locale 翻译），不做 ANSI-C 解码、不置 HasAnsiC。
			dq = true
			started = true
			i++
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
		return nil, hasAnsiC
	}
	if started {
		out = append(out, cur.String())
	}
	return out, hasAnsiC
}

// decodeAnsiCQuoted 解析从 r[start] == '$'、r[start+1] 为单引号开始的 bash
// ANSI-C 引用 $'...'，返回解码后的文本与闭合单引号的下标（r[end] 为单引号）。
// 支持 \xHH / \uHHHH / \UHHHHHHHH / \OOO / \cX / \\ / \' / \" / \a \b \e \E
// \f \n \r \t \v；不闭合或非法数字转义返回 ok=false（调用方 fail-closed）。
// 由 legacy 与增强两套 tokenizer 共用，保证解码口径零漂移。
func decodeAnsiCQuoted(r []rune, start int) (string, int, bool) {
	if start+1 >= len(r) || r[start] != '$' || r[start+1] != '\'' {
		return "", start, false
	}
	var b strings.Builder
	for i := start + 2; i < len(r); {
		c := r[i]
		if c == '\'' {
			return b.String(), i, true
		}
		if c != '\\' {
			b.WriteRune(c)
			i++
			continue
		}
		if i+1 >= len(r) {
			return "", start, false
		}
		e := r[i+1]
		i += 2
		switch {
		case e == 'x' || e == 'u' || e == 'U':
			maxDigits := 2
			maxVal := rune(0xff)
			if e == 'u' {
				maxDigits, maxVal = 4, 0x10ffff
			} else if e == 'U' {
				maxDigits, maxVal = 8, 0x10ffff
			}
			j := i
			var v uint64
			for j < len(r) && j-i < maxDigits && isHexRune(r[j]) {
				v = v*16 + uint64(hexValRune(r[j]))
				j++
			}
			if j == i || v > uint64(maxVal) || (v >= 0xd800 && v <= 0xdfff) {
				// 非法数字转义：与 bash 一致保留反斜杠字面，HasAnsiC 仍由调用方置位。
				b.WriteRune('\\')
				b.WriteRune(e)
				continue
			}
			if e == 'x' {
				b.WriteByte(byte(v)) // \xHH 是原始字节
			} else {
				b.WriteRune(rune(v)) // \u/\U 是 Unicode 码点（UTF-8 编码）
			}
			i = j
		case e >= '0' && e <= '7':
			j := i - 1
			var v rune
			for j < len(r) && j-(i-1) < 3 && r[j] >= '0' && r[j] <= '7' {
				v = v*8 + (r[j] - '0')
				j++
			}
			b.WriteByte(byte(v)) // \OOO 是原始字节（最大 0777）
			i = j
		case e == 'c' && i < len(r):
			x := r[i]
			i++
			if x < 0x80 {
				b.WriteByte(byte(x & 0x1f))
			} else {
				b.WriteRune('\\')
				b.WriteRune(e)
				b.WriteRune(x)
			}
		default:
			switch e {
			case 'a':
				b.WriteByte('\a')
			case 'b':
				b.WriteByte('\b')
			case 'e', 'E':
				b.WriteByte('\x1b')
			case 'f':
				b.WriteRune('\f')
			case 'n':
				b.WriteRune('\n')
			case 'r':
				b.WriteRune('\r')
			case 't':
				b.WriteRune('\t')
			case 'v':
				b.WriteRune('\v')
			case '\\', '\'', '"':
				b.WriteRune(e)
			default:
				// bash 对未知转义保留反斜杠。
				b.WriteRune('\\')
				b.WriteRune(e)
			}
		}
	}
	return "", start, false
}

func isHexRune(r rune) bool {
	return r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F'
}

func hexValRune(r rune) rune {
	switch {
	case r >= '0' && r <= '9':
		return r - '0'
	case r >= 'a' && r <= 'f':
		return r - 'a' + 10
	default:
		return r - 'A' + 10
	}
}

func isSpaceRune(r rune) bool {
	return r == ' ' || r == '\t' || r == '\v' || r == '\f'
}
