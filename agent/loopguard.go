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
// 任务 1.6 增量：① 第二层归一目标签名 sha256(tool_name + method +
// normalized_host_path)，挡住「微调无关参数/顺序/高基数路径 id」绕过；② 第 2 次
// 软警告经 loopguardResultWrap 追加到工具返回值尾部（真正进入模型上下文，不再
// 只是 log.Printf 的人可见降级）；③ ResetOnProgress 仅在写入新去重事实/资产节点
// 或实质状态变更时清零（严格 per-run 内存，不新建跨 run 持久化）。
//
// H-03 的「第 2 次软警告」有一处如实差异：norma 分发器在放行分支忽略 PreToolUse
// 的 message 参数（Tier-0 不可改），软警告文本须经工具结果尾部注入模型上下文。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

const (
	// LoopGuardBlockThreshold 是同一签名触发硬拦的次数（第 3 次调用即拦）。
	LoopGuardBlockThreshold = 3
	// LoopGuardEscalateAfter 是累计硬拦达到该数后，拒绝消息升级为收尾指引，
	// 且 Stop 边界优雅 halt（runner 消费——本轮不再调模型，返回结构化摘要）。
	LoopGuardEscalateAfter = 4
	// LoopGuardTargetSwitchAfter 是归一目标层【硬拦次数】达到后切换意图的阈值。
	// 目标层同签名第 3 次命中即产生 1 次硬拦（targetBlocked=1），故阈值为 1；
	// 与 ShouldSwitchIntent 的 targetBlocked >= LoopGuardTargetSwitchAfter 同口径，
	// 不把「3 次命中」与「3 次硬拦」混为一谈而放宽容错。
	LoopGuardTargetSwitchAfter = 1
	// loopguardRecentCap 是振荡检测的记忆长度（周期 2 只需最近 3 条，上限给
	// 余量；签名串不进模型上下文，纯内存）。
	loopguardRecentCap = 64
)

// LoopVerdict 是守卫的判定。
type LoopVerdict struct {
	Block        bool
	Message      string
	Warn         bool // 软警告（第 2 次）：放行且提醒追加到工具返回值尾部进入模型上下文
	Layer        int  // 1 = 精确签名层；2 = 归一目标层
	SwitchIntent bool // 归一目标层连续命中 ⇒ 挂起/终止当前意图并切换方向
}

// LoopGuard 是一次 run 的重复调用守卫（per-run 状态；内部锁防御性——hooks
// 链是串行调用）。轮次隔离：engine 每次意图执行新建一枚，run 结束丢弃
// （LoopGuardRunner.ResetTurn 同义——本仓 run≈卡面的「轮」）。
type LoopGuard struct {
	mu            sync.Mutex
	sigs          map[string]int
	recent        []string // 最近调用签名序列（振荡检测）
	blocked       int
	targets       map[string]int    // 第二层：归一目标签名计数
	targetBlocked int               // 第二层连续硬拦计数
	pending       map[string]string // 软警告待交付（工具结果尾部注入，按精确签名认领）
	progress      map[string]bool   // 已产生的新去重事实/资产节点键（per-run 去重）
}

// NewLoopGuard 建空守卫。
func NewLoopGuard() *LoopGuard {
	return &LoopGuard{
		sigs:     map[string]int{},
		targets:  map[string]int{},
		pending:  map[string]string{},
		progress: map[string]bool{},
	}
}

// Observe 记一次工具调用并判定。第一层签名 = 工具名 + 规范化参数的 SHA-256
// （键排序 + 剥离 volatile 字段）；第一层未硬拦时再看第二层归一目标签名 =
// sha256(工具名 + method + normalized_host_path)（复用 db.TemplatePath 折叠
// 高基数路径段，忽略 query/fragment/userinfo/无关参数与键序）。
func (g *LoopGuard) Observe(tool string, input []byte) LoopVerdict {
	sig := loopSignature(tool, input)
	target := loopTargetSignature(tool, input)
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
	if n >= LoopGuardBlockThreshold {
		g.blocked++
		if g.blocked >= LoopGuardEscalateAfter {
			gateCounters.loopEscalate.Add(1)
			return LoopVerdict{Block: true, Layer: 1, Message: fmt.Sprintf(
				"[loopguard] 该调用已第 %d 次重复执行且已被拦 %d 次——本轮策略整体失效，请停止重试，直接输出已取得的结论收尾。", n, g.blocked)}
		}
		gateCounters.loopBlock.Add(1)
		return LoopVerdict{Block: true, Layer: 1, Message: fmt.Sprintf(
			"[loopguard] 相同调用已重复 %d 次（第 %d 次被拦）：换方法、换参数、换路径，或确认该方向已探尽后转下一方向。不要原样重试。", n, g.blocked)}
	}
	// 第一层未硬拦时才检查归一目标层（同一次调用只计一次 blocked，不双扣）。
	if v := g.observeTargetLocked(tool, target, sig); v.Block || v.Warn {
		return v
	}
	if n < 2 {
		gateCounters.loopAllow.Add(1)
		return LoopVerdict{Block: false}
	}
	gateCounters.loopWarn.Add(1)
	msg := fmt.Sprintf(
		"[loopguard] 该调用已重复第 %d 次（参数相同或振荡）。请换策略，不要重复同一调用。", n)
	g.pending[sig] = msg
	return LoopVerdict{Block: false, Warn: true, Layer: 1, Message: msg}
}

// observeTarget 在第一层放行分支调用（子调用在主锁内执行，不重复加锁）。
func (g *LoopGuard) observeTargetLocked(tool, target, exactSig string) LoopVerdict {
	if target == "" {
		return LoopVerdict{}
	}
	g.targets[target]++
	tn := g.targets[target]
	switch {
	case tn < 2:
		return LoopVerdict{}
	case tn < LoopGuardBlockThreshold:
		msg := fmt.Sprintf("[loopguard] 归一目标层第 %d 次命中同一目标（方法+主机+路径归一后相同）。仅微调参数/键序不构成新方向，请换策略，不要重复同一调用。", tn)
		g.pending[exactSig] = msg
		gateCounters.loopWarn.Add(1)
		return LoopVerdict{Block: false, Warn: true, Layer: 2, Message: msg}
	}
	g.targetBlocked++
	g.blocked++
	gateCounters.loopBlock.Add(1)
	action := "挂起当前意图并切换方向/转下一意图，不要原样重试"
	if g.blocked >= LoopGuardEscalateAfter || g.targetBlocked >= LoopGuardTargetSwitchAfter-1 {
		gateCounters.loopEscalate.Add(1)
		action = "终止当前意图，切换方向并转下一意图，直接输出已取得的结论收尾"
	}
	msg := fmt.Sprintf("[loopguard] 归一目标层连续第 %d 次命中同一目标（仅微调无关参数/顺序不构成换方向）——%s。", tn, action)
	return LoopVerdict{Block: true, Layer: 2, SwitchIntent: true, Message: msg}
}

// TakePendingWarning 领取本次工具调用待交付的软警告（由 loopguardResultWrap
// 追加到工具结果尾部 ⇒ 进入模型上下文）。按精确签名认领，避免并发错配。
func (g *LoopGuard) TakePendingWarning(tool string, input []byte) string {
	if g == nil {
		return ""
	}
	exact := loopSignature(tool, input)
	target := loopTargetSignature(tool, input)
	g.mu.Lock()
	defer g.mu.Unlock()
	if msg := g.pending[exact]; msg != "" {
		delete(g.pending, exact)
		return msg
	}
	if target != "" {
		key := "target:" + target
		if msg := g.pending[key]; msg != "" {
			delete(g.pending, key)
			return msg
		}
	}
	return ""
}

// ResetOnProgress 仅在写入新的去重事实/资产节点或实质状态变更时由宿主调用
// （per-run 内存；无跨 run 持久化）。key 是新节点的去重身份；重复 key 不清零，
// 纯备注（record_progress）等路径不调用本钩子 ⇒ 不清零。返回是否真正清零。
func (g *LoopGuard) ResetOnProgress(key string) bool {
	if g == nil || strings.TrimSpace(key) == "" {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.progress == nil {
		g.progress = map[string]bool{}
	}
	if g.progress[key] {
		return false
	}
	g.progress[key] = true
	g.sigs = map[string]int{}
	g.targets = map[string]int{}
	g.recent = nil
	g.pending = map[string]string{}
	g.blocked = 0
	g.targetBlocked = 0
	return true
}

// NoProgressReached 报告本次 run 是否已达连续无进展门槛（同签名/同目标硬拦
// LoopGuardBlockThreshold 次且未被新去重事实/资产节点 ResetOnProgress 清零）。
// 供 ARCH-3.2 guarded_auto 档的「无进展门槛」复用，不放宽 1.6 既有阈值。
func (g *LoopGuard) NoProgressReached() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.blocked >= LoopGuardBlockThreshold
}

// ShouldSwitchIntent 报告是否已达「挂起/终止当前意图并切换方向」阈值：
// 归一目标层连续第 3 次命中（3–4 次）即挂起当前意图，累加硬拦满 4 次同样 halt。
func (g *LoopGuard) ShouldSwitchIntent() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.targetBlocked >= LoopGuardTargetSwitchAfter || g.blocked >= LoopGuardEscalateAfter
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
	if g.targetBlocked > 0 {
		return fmt.Sprintf("[loopguard] 归一目标层连续命中（被拦 %d 次、累计硬拦 %d 次）——挂起/终止当前意图，切换方向并转下一意图：以上方已取得的工具结果为准给出结论，不再发起新调用。", g.targetBlocked, g.blocked)
	}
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
