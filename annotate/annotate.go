// Package annotate 是红框标注的纯逻辑解析（0.15.183 F-08）：无 IO、无浏览器、
// 可单测。三种选择器（行号区间/精确子串/JSON 路径）把「标注意图」解析成
// 命中行号区间，出图由 renderpipeline 按区间画框，存取由 renderstore 承担。
//
// 错误分工（卡面口径）：
//   - 结构性错（side 非法、选择器冲突/缺失、行号越界）= 参数错，返回 error
//     ——调用方（send 模式）应在实发前拒绝，不浪费一次真实渲染；
//   - 真实未命中不是错——Resolve* 返回 hits=0 空区间，图照出，调用方换更
//     精确匹配或改行号重出。
package annotate

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// MaxAnnotations 单次标注上限（成本门：一次渲染最多画 32 个框）。
const MaxAnnotations = 32

// Side 标注面：请求头/体（request）或响应头/体（response）。
type Side string

const (
	SideRequest  Side = "request"
	SideResponse Side = "response"
)

// Valid 报告 side 是否合法。
func (s Side) Valid() bool { return s == SideRequest || s == SideResponse }

// Range 是命中的行号区间（1 基，含首尾）。
type Range struct {
	From int `json:"from"`
	To   int `json:"to"`
}

// Result 是解析结果：Hits 是命中数，0 命中（未命中不是错）时 Ranges 为空。
type Result struct {
	Hits   int     `json:"hits"`
	Ranges []Range `json:"ranges"`
}

// Selector 是一条标注的选择器：三选一，多给或少给都是参数错。
type Selector struct {
	From *int   `json:"from,omitempty"` // 行号模式：from/to（缺省 to=from）
	To   *int   `json:"to,omitempty"`
	Text string `json:"text,omitempty"` // 子串模式：精确子串（可跨行，全部命中）
	JSON string `json:"json,omitempty"` // JSON 模式：body 内值的路径（a.b.0.c）
}

// Annotation 是一条标注：side + 恰好一个选择器。
type Annotation struct {
	Side     Side     `json:"side"`
	Selector Selector `json:"selector"`
}

// Validate 结构性校验：side 合法 + 选择器恰好给一种 + 行号模式自身合法
// （from>=1、to>=from）。真实内容是否命中不在这里判（Resolve* 的职责）。
func Validate(a Annotation) error {
	if !a.Side.Valid() {
		return fmt.Errorf("side 必须是 request|response，得到 %q", string(a.Side))
	}
	s := a.Selector
	given := 0
	if s.From != nil || s.To != nil {
		given++
	}
	if strings.TrimSpace(s.Text) != "" {
		given++
	}
	if strings.TrimSpace(s.JSON) != "" {
		given++
	}
	if given == 0 {
		return fmt.Errorf("选择器缺失：from/to、text、json 三选一")
	}
	if given > 1 {
		return fmt.Errorf("选择器冲突：from/to、text、json 只能给一种")
	}
	if s.From != nil || s.To != nil {
		from := 1
		if s.From != nil {
			from = *s.From
		}
		to := from
		if s.To != nil {
			to = *s.To
		}
		if from < 1 {
			return fmt.Errorf("行号从 1 起，得到 from=%d", from)
		}
		if to < from {
			return fmt.Errorf("行号区间逆序：from=%d to=%d", from, to)
		}
	}
	return nil
}

// lines 把报文切成行（1 基）。
func lines(message string) []string {
	return strings.Split(message, "\n")
}

// ResolveLines 行号模式：from/to 区间（缺省 to=from）。结构性越界（from 超过
// 总行数）返回参数错——与卡面「行号越界是参数错」一致。
func ResolveLines(message string, from, to int) (Result, error) {
	if from < 1 || to < from {
		return Result{}, fmt.Errorf("行号区间非法：from=%d to=%d", from, to)
	}
	total := len(lines(message))
	if from > total {
		return Result{}, fmt.Errorf("行号越界：from=%d 超过总行数 %d", from, total)
	}
	if to > total {
		// to 超尾按夹到末行处理（区间选择器常见写法 from=5 to=99999 = 「到末尾」）。
		to = total
	}
	return Result{Hits: 1, Ranges: []Range{{From: from, To: to}}}, nil
}

// ResolveText 子串模式：全部命中（可跨行）。0 命中返回空 Result 不算错。
func ResolveText(message, text string) Result {
	if text == "" {
		return Result{}
	}
	var rs []Range
	hits := 0
	for i, line := range lines(message) {
		if strings.Contains(line, text) {
			hits++
			rs = append(rs, Range{From: i + 1, To: i + 1})
		}
	}
	return Result{Hits: hits, Ranges: rs}
}

// ResolveJSON JSON 模式：在 body（整段报文或纯 JSON）内按点分路径定位值。
// 数组下标用数字段（a.b.0.c）。0 命中不算错。
func ResolveJSON(message, path string) (Result, error) {
	if strings.TrimSpace(path) == "" {
		return Result{}, fmt.Errorf("json 路径为空")
	}
	// 报文可能带非 JSON 前后缀（HTTP 头等）：取第一个 { 或 [ 起的子串试解。
	start := strings.IndexAny(message, "{[")
	probe := message
	if start > 0 {
		probe = message[start:]
	}
	var doc any
	if err := json.Unmarshal([]byte(probe), &doc); err != nil {
		return Result{}, fmt.Errorf("报文不是可解析的 JSON（json 选择器只用于 JSON 体）: %w", err)
	}
	cur := doc
	for _, seg := range strings.Split(strings.TrimSpace(path), ".") {
		if seg == "" {
			return Result{}, fmt.Errorf("json 路径含空段: %q", path)
		}
		switch node := cur.(type) {
		case map[string]any:
			v, ok := node[seg]
			if !ok {
				return Result{}, nil // 路径走断 = 未命中，不是错
			}
			cur = v
		case []any:
			idx, err := strconv.Atoi(seg)
			if err != nil || idx < 0 || idx >= len(node) {
				return Result{}, nil // 下标走断 = 未命中
			}
			cur = node[idx]
		default:
			return Result{}, nil // 叶子上继续取段 = 未命中
		}
	}
	// 命中：值所在的原文行区间（在报文行里找路径末段的键名/值文本——键名优先）。
	last := pathSegmentsLast(path)
	if last != "" {
		if r := ResolveText(message, last); r.Hits > 0 {
			return r, nil
		}
	}
	return Result{Hits: 1, Ranges: []Range{{From: 1, To: len(lines(message))}}}, nil
}

// pathSegmentsLast 取路径末段（键名/下标），命中定位用；纯数字下段返回空
// （数组下标没有稳定键名文本可找）。
func pathSegmentsLast(path string) string {
	segs := strings.Split(strings.TrimSpace(path), ".")
	last := segs[len(segs)-1]
	if _, err := strconv.Atoi(last); err == nil {
		return ""
	}
	return last
}

// Resolve 按标注分派（selector 恰好一种已在 Validate 保证）。message 是对应
// side 的原文（已验证的工具输出或流量快照——来源正确性由调用方保证，本包
// 不凭空编报文）。
func Resolve(message string, a Annotation) (Result, error) {
	if err := Validate(a); err != nil {
		return Result{}, err
	}
	s := a.Selector
	switch {
	case s.From != nil || s.To != nil:
		from := 1
		if s.From != nil {
			from = *s.From
		}
		to := from
		if s.To != nil {
			to = *s.To
		}
		return ResolveLines(message, from, to)
	case strings.TrimSpace(s.Text) != "":
		return ResolveText(message, s.Text), nil
	default:
		return ResolveJSON(message, s.JSON)
	}
}
