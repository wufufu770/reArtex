package agent

// loopguard（0.15.34 批次 F 起步；H-03 0.15.199 补三项增量）：重复/振荡调用
// 拦截——同签名工具调用计数，第 2 次软警告、3× 硬拦、拦截 4 次后升级 + Stop
// 边界优雅 halt。
//
// 为什么工具层拦截而提示词已有「封锁路线不无理由重试」纪律：提示词约束是软的
// （Worse Together 实证：prompt 规则拦不住）；签名级硬拦是确定性的。阈值挂源码
// 常量（不进热改面，与 shortcircuit 同纪律）。
//
// 与 SoD 链 deniedRecently 的分工：那是「同 payload 刚被拒过」的拒绝面短路；
// 本守卫是「同 payload 反复提交执行」的提交面拦截，不重叠。
//
// 振荡检测（A→B→A→B）0.15.34 曾刻意不做（「振荡对渗透是正常节奏」）——那是
// 对【不同参数】交替的担心；本守卫的签名含参数，交替进入这里的 A/B 参数逐字节
// 相同（同签名），是纯空转不是探测节奏。H-03 按卡补振荡计数（卡面骨架算法：
// 检出周期 2 交替时给环内另一签名 +1，第 3 次环内调用被拦）。
//
// H-03 的「第 2 次软警告」有一处如实差异：norma 分发器在放行分支忽略 PreToolUse
// 的 message 参数（Tier-0 不可改），软警告文本进不了模型上下文——降级为
// LoopVerdict.Warn（runner 落日志，人可见），硬拦语义不变（模型在硬拦时仍收到
// 确定性拒绝文本）。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
)

const (
	// LoopGuardBlockThreshold 是同一签名触发硬拦的次数（第 3 次调用即拦）。
	LoopGuardBlockThreshold = 3
	// LoopGuardEscalateAfter 是累计硬拦达到该数后，拒绝消息升级为收尾指引，
	// 且 Stop 边界优雅 halt（runner 消费——本轮不再调模型，返回结构化摘要）。
	LoopGuardEscalateAfter = 4
	// loopguardRecentCap 是振荡检测的记忆长度（周期 2 只需最近 3 条，上限给
	// 余量；签名串不进模型上下文，纯内存）。
	loopguardRecentCap = 64
)

// LoopVerdict 是守卫的判定。
type LoopVerdict struct {
	Block   bool
	Message string
	Warn    bool // 软警告（第 2 次）：放行但已记警告（人可见；模型可见性差异见文件头）
}

// LoopGuard 是一次 run 的重复调用守卫（per-run 状态；内部锁防御性——hooks
// 链是串行调用）。轮次隔离：engine 每次意图执行新建一枚，run 结束丢弃
// （LoopGuardRunner.ResetTurn 同义——本仓 run≈卡面的「轮」）。
type LoopGuard struct {
	mu      sync.Mutex
	sigs    map[string]int
	recent  []string // 最近调用签名序列（振荡检测）
	blocked int
}

// NewLoopGuard 建空守卫。
func NewLoopGuard() *LoopGuard { return &LoopGuard{sigs: map[string]int{}} }

// Observe 记一次工具调用并判定。签名 = 工具名 + 规范化参数的 SHA-256（键排序
// + 剥离 volatile 字段——H-03：timestamp/request_id 等易变字段整键剔除，参数
// 只差时间戳也算同一签名；渗透工具的重复调用参数通常逐字节相同，签名稳定）。
func (g *LoopGuard) Observe(tool string, input []byte) LoopVerdict {
	sig := loopSignature(tool, input)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sigs[sig]++
	// 振荡检测（卡面骨架算法）：最近签名呈周期 2 交替（…A,B,A）⇒ 环内另一
	// 签名 +1——交替环的「第 3 次环内调用」提前撞线被拦。
	g.recent = append(g.recent, sig)
	if len(g.recent) > loopguardRecentCap {
		g.recent = g.recent[len(g.recent)-loopguardRecentCap:]
	}
	if l := len(g.recent); l >= 3 &&
		g.recent[l-1] == g.recent[l-3] && g.recent[l-1] != g.recent[l-2] {
		g.sigs[g.recent[l-2]]++
	}
	n := g.sigs[sig]
	switch {
	case n < 2:
		gateCounters.loopAllow.Add(1)
		return LoopVerdict{Block: false}
	case n < LoopGuardBlockThreshold:
		gateCounters.loopWarn.Add(1)
		return LoopVerdict{Block: false, Warn: true, Message: fmt.Sprintf(
			"[loopguard] 该调用已重复第 %d 次（参数相同或振荡）。请换策略，不要重复同一调用。", n)}
	}
	g.blocked++
	if g.blocked >= LoopGuardEscalateAfter {
		gateCounters.loopEscalate.Add(1)
		return LoopVerdict{Block: true, Message: fmt.Sprintf(
			"[loopguard] 该调用已第 %d 次重复执行且已被拦 %d 次——本轮策略整体失效，请停止重试，直接输出已取得的结论收尾。", n, g.blocked)}
	}
	gateCounters.loopBlock.Add(1)
	return LoopVerdict{Block: true, Message: fmt.Sprintf(
		"[loopguard] 相同调用已重复 %d 次（第 %d 次被拦）：换方法、换参数、换路径，或确认该方向已探尽后转下一方向。不要原样重试。", n, g.blocked)}
}

// BlockedCount 返回本 run 已硬拦次数（runner 的 Stop 边界 halt 判定用）。
func (g *LoopGuard) BlockedCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.blocked
}

// HaltSummary 是拦满上限后 Stop 边界的结构化摘要（优雅 halt：本轮不再调模型，
// 摘要即 run 收场文本——已拦次数 + 指令）。
func (g *LoopGuard) HaltSummary() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return fmt.Sprintf("[loopguard] 本轮重复调用已硬拦 %d 次——策略整体失效，优雅收尾：以上方已取得的工具结果为准给出结论，不再发起新调用。", g.blocked)
}

// loopSignature = 工具名 + 规范化参数的 SHA-256。
func loopSignature(tool string, input []byte) string {
	h := sha256.New()
	h.Write([]byte(tool))
	h.Write([]byte{0})
	h.Write(loopCanonicalJSON(input))
	return hex.EncodeToString(h.Sum(nil))
}

// loopCanonicalJSON 输出键排序 compact JSON（与 norma 语义一致足够——签名
// 只需要确定性，不需要与 Python 对齐）。
func loopCanonicalJSON(input []byte) []byte {
	var v any
	dec := json.NewDecoder(bytes.NewReader(input))
	if err := dec.Decode(&v); err != nil {
		// 非 JSON 参数（罕见）：原文即签名输入。
		return input
	}
	var buf bytes.Buffer
	loopEncode(&buf, v)
	return buf.Bytes()
}

// loopguardVolatileFields 是规范化时整键剔除的易变参数名（H-03，写死）——
// 它们每次调用都不同，留在签名里会让「同一逻辑调用」永远不同签名，拦不住。
var loopguardVolatileFields = map[string]bool{
	"timestamp": true, "request_id": true, "requestId": true,
	"nonce": true, "trace_id": true, "traceId": true,
}

// loopEncode 递归输出键排序 compact JSON（剔除 volatile 键）。
func loopEncode(buf *bytes.Buffer, v any) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			if loopguardVolatileFields[k] {
				continue
			}
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			le, _ := json.Marshal(k)
			buf.Write(le)
			buf.WriteByte(':')
			loopEncode(buf, t[k])
		}
		buf.WriteByte('}')
	case []any:
		buf.WriteByte('[')
		for i, e := range t {
			if i > 0 {
				buf.WriteByte(',')
			}
			loopEncode(buf, e)
		}
		buf.WriteByte(']')
	default:
		le, _ := json.Marshal(v)
		buf.Write(le)
	}
}
