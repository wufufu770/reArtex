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
func TokenizeArgvLegacy(seg string) []string {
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
