package sodpolicy

// ---------- 载荷 JSON 真解码视图（替换后审查报告 §2 P1-5）----------
//
// SoD 分类面与锁定基线面对接的执行侧（third_party/norma/tool/bash.go 等）
// 用 json.Unmarshal 解码工具入参，\uXXXX 转义在真正执行前会还原成真实
// 命令/路径/主机；而原分类器直接扫原始 JSON 字节，导致 \u002f 越界路径、
// \u0068ttps:// 主机在 sod.merged_gate=enforce 下落 benign/localSafe 跳过
// scope 审核。本文件提供共享纯函数，给上层返回「原文 + 全部解码值视图」，
// 由调用方逐视图扫描取并集。

import (
	"bytes"
	"encoding/json"
	"io"
	"strings"
)

// 与 pathguard/pathguard.go FoldedInputMap、baseline.go commandField、
// internal/sod/chain.go bashCommandForScope 同源：递归视图最大深度，超出即
// fail-closed，避免畸形深层嵌套导致栈风险或漏扫。
const decodedViewMaxDepth = 64

// DecodedPayload 是一次工具载荷的「原文 + 全部解码值视图」。
// Views[0] 恒为 Raw；其余为 JSON 字符串值经 encoding/json 真解码后的视图
// （含顶层字符串字段与嵌套对象/数组里的字符串值，保序去重）。
// FailClosed=true 时调用方必须直接落 ClassUnclear（绝不落 benign/localSafe）。
type DecodedPayload struct {
	Raw        string
	Views      []string
	FailClosed bool
	Reason     string // invalid_json | folded_or_escape_conflict
}

// DecodePayloadViews 真正 JSON 解码载荷，返回原文 + 全部解码值视图。
//
// 以下情形置 FailClosed=true：
//   - 非空载荷不是合法 JSON 对象（语法错误、顶层非对象、尾随垃圾）；
//   - 大小写折叠重复键（含 "command" / "\u0063ommand" / "COMMAND" 这类
//     \uXXXX 等价键或折叠等价键，与 FoldedInputMap 同口径）；
//   - \uXXXX 等价冲突：孤立代理对/非法转义被 encoding/json 静默替换为
//     U+FFFD，使原文与解码值不等价；或解码视图层数越界。
func DecodePayloadViews(payload []byte) DecodedPayload {
	raw := string(payload)
	views := []string{raw}
	if len(payload) == 0 {
		return DecodedPayload{Raw: raw, Views: views}
	}
	invalid := func() DecodedPayload {
		return DecodedPayload{Raw: raw, Views: views, FailClosed: true, Reason: "invalid_json"}
	}
	hasUEscape := bytes.Contains(payload, []byte(`\u`))
	seen := map[string]bool{raw: true}
	addView := func(s string) {
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		views = append(views, s)
	}
	var canonical []string
	counts := map[string]int{}
	conflict := false

	dec := json.NewDecoder(bytes.NewReader(payload))
	tok, err := dec.Token()
	if err != nil {
		return invalid()
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return invalid()
	}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return invalid()
		}
		key, ok := kt.(string)
		if !ok {
			return invalid()
		}
		folded := foldedKey(&canonical, key)
		counts[folded]++
		if counts[folded] >= 2 {
			conflict = true
		}
		if hasUEscape && strings.ContainsRune(key, '\uFFFD') {
			conflict = true
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return invalid()
		}
		collectDecodedStringViews(val, 1, hasUEscape, addView, &conflict)
	}
	if _, err := dec.Token(); err != nil { // 消费 '}'
		return invalid()
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return invalid()
	}
	if conflict {
		return DecodedPayload{Raw: raw, Views: views, FailClosed: true, Reason: "folded_or_escape_conflict"}
	}
	return DecodedPayload{Raw: raw, Views: views}
}

// foldedKey 按 strings.EqualFold 归并大小写折叠键并返回规范化形式，
// 与 pathguard.FoldedInputMap 口径一致。
func foldedKey(canonical *[]string, key string) string {
	for _, k := range *canonical {
		if strings.EqualFold(k, key) {
			return k
		}
	}
	c := strings.ToLower(key)
	*canonical = append(*canonical, c)
	return c
}

// collectDecodedStringViews 递归收集 JSON 值里所有字符串的解码视图，
// 并对嵌套对象的大小写折叠 / \uXXXX 等价重复键与转义冲突置 conflict。
func collectDecodedStringViews(val json.RawMessage, depth int, hasUEscape bool, addView func(string), conflict *bool) {
	if depth > decodedViewMaxDepth {
		*conflict = true
		return
	}
	trimmed := bytes.TrimSpace(val)
	if len(trimmed) == 0 {
		return
	}
	switch trimmed[0] {
	case '"':
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			*conflict = true
			return
		}
		if hasUEscape && strings.ContainsRune(s, '\uFFFD') {
			*conflict = true
		}
		addView(s)
	case '{', '[':
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		tok, err := dec.Token()
		if err != nil {
			*conflict = true
			return
		}
		delim, ok := tok.(json.Delim)
		if !ok || (delim != '{' && delim != '[') {
			*conflict = true
			return
		}
		var canonical []string
		counts := map[string]int{}
		for dec.More() {
			if delim == '{' {
				kt, err := dec.Token()
				if err != nil {
					*conflict = true
					return
				}
				key, ok := kt.(string)
				if !ok {
					*conflict = true
					return
				}
				folded := foldedKey(&canonical, key)
				counts[folded]++
				if counts[folded] >= 2 {
					*conflict = true
				}
				if hasUEscape && strings.ContainsRune(key, '\uFFFD') {
					*conflict = true
				}
			}
			var child json.RawMessage
			if err := dec.Decode(&child); err != nil {
				*conflict = true
				return
			}
			collectDecodedStringViews(child, depth+1, hasUEscape, addView, conflict)
		}
		if _, err := dec.Token(); err != nil {
			*conflict = true
		}
	default:
		// 数字 / 布尔 / null 无字符串视图。
	}
}
