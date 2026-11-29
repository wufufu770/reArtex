package server

// tier_guard.go 是 D-11-W2（0.15.148）落地的【三级守卫分流闸】流水线宿主。
//
// 位置：steerHooks.gateTool（既有「审批判定前的分流」点，engine.go runIntent
// 组合闭包）——guard 链与 SoD 链**之前**。本闸只做两件事：
//
//	① TierFor 落 A 的动作走确定性规则直放（零 LLM、零人工——判定面全程纯函数）；
//	② 其余（B/C）在裁决面未装配前 fail-closed 拒绝 + 全链审计（A 级放行也留痕）。
//
// ============================================================================
// 安全边界（卡面安全要求的逐条落点）
// ============================================================================
//
//   - 【本闸是加法不是旁路】：blocked=false 只是「本闸放行」，工具调用随后
//     照常走 guard 短路表 → intercept DB 规则 → 判官 → SoD 合并闸 →
//     netguard/pathguard 全套既有防线——既有安全管道零绕开。A 级「直放」
//     获得的审查只会多不会少（W0 影响分析 §6 的接线结论）。
//   - 【写动作永不入 A】：A 的准入面由 guard.TierFor 映射表保证（W1 全表测试
//     钉死：Bash/Write/Edit/MCP/状态迁移/扩权全部落 B/C）。
//   - 【策略篡改全拒】：策略包加载失败 / 哈希校验失败 ⇒ 本闸对**一切**动作
//     （含 Tier A 只读）返回拒绝——策略不可信时连 B/C 也不放，这是卡面明文
//     的最严档。
//   - 【规则失败 → fail-closed】：确定性规则全部为纯函数（零 IO、零 LLM），
//     没有超时面；失败面 = panic / 未知组合，统一 recover 落拒绝，绝不把
//     异常当成放行。
//   - 【flag 默认关】：settings 键 tier_guard_enabled（默认空/非 true = 闸整体
//     透传，零行为变化）——与 run_profile_l2l3_enabled（0.15.143）同一灰度
//     纪律。启用前先确认策略包可加载（仓库模板由 guard 的
//     TestPolicyTemplateVerifies 钉住；部署可用 ARTEX_POLICY_PACK 指路）。
//
// ============================================================================
// 卡面差异说明
// ============================================================================
//
//   - 「接线点一处」：本卡只接 worker 主链（engine.go gateTool 闭包一处）。
//     chat 链（agent/chat.go:271 组合点）未接线——W0 影响分析 §8.1 R5 的
//     风险规避（chat 工具面一旦落 C 会打断对话；等 W3/W4 裁决/升级面就绪后
//     与 A/B/C 全语义一起评估再接）。
//   - 卡面「allowlist 的 scope 内 GET/HEAD/OPTIONS 自动放行」：W0 §5.1 人工
//     确认版映射已把范围内出网（egress_in_scope）定到 Tier B（adjudicator），
//     不入 A——本闸按确认版执行；GET/HEAD/OPTIONS 的方法级确定性判定留给
//     W3 裁决器的输入准备（本闸不预支裁决）。
//   - 「复用 Audit#42 的 \u 递归解码」：A 级直放前的 denied_path_patterns
//     匹配走 intercept.NormalizeToolInput（0.15.74 全量递归解码——raw +
//     normalized 双面匹配），复用不改。
//   - max_active_probes（并发探测上限）本卡不实施——没有探测计数载体，硬造
//     一个跨调用计数器超出「接线」范围；留到 W3/W4 与裁决面一起落（策略包
//     字段已就位）。

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
)

// TierGuardSettingKey 是三级守卫分流闸的灰度开关（settings 键，默认关）。
const TierGuardSettingKey = "tier_guard_enabled"

// TierGuardPolicyEnv 是策略包路径的环境变量覆盖（缺省 config/policy.yaml，
// 相对 server 进程 CWD）。
const TierGuardPolicyEnv = "ARTEX_POLICY_PACK"

// TierGuardAudit 是一次分流判定的留痕记录（A 级放行与拒绝同构——要求③
// 「全链审计，A 级放行也留痕」）。
type TierGuardAudit struct {
	TS          int64  `json:"ts"`
	TaskID      string `json:"task_id,omitempty"`
	ToolKey     string `json:"tool_key"`
	VerdictTier string `json:"verdict_tier,omitempty"` // agent 层判定（Tier1/2/3）
	Category    string `json:"category,omitempty"`     // agent 层类别（safe_read/egress/…）
	Tier        string `json:"tier"`                   // 策略层裁决（A/B/C；策略无效时 "invalid"）
	Decision    string `json:"decision"`               // allow|deny
	Reason      string `json:"reason,omitempty"`
}

// TierGuard 是分流判定核。pack/loadErr 由装载面注入（生产 = 策略包单例，
// 测试 = 直接构造），本结构自身零 IO——确定性规则没有超时面，失败面只有
// panic 与未知组合，两者都 fail-closed。
type TierGuard struct {
	pack    *guard.PolicyPack
	loadErr error
	// denied 是 strict 档破坏性/宿主敏感路径的已编译正则（构造时编译一次；
	// 编译失败视为策略包无效——坏正则绝不静默降级成「不匹配」）。
	denied []*regexp.Regexp
	// Now 可注入（测试钉时刻）；nil 用 time.Now。
	Now func() time.Time
}

// NewTierGuard 构造判定核。loadErr 非 nil 或 pack 为 nil ⇒ 判定核处于
// 「策略无效」态：对一切动作拒绝（策略篡改全拒的最严档）。
func NewTierGuard(pack *guard.PolicyPack, loadErr error) *TierGuard {
	g := &TierGuard{pack: pack, loadErr: loadErr}
	if loadErr == nil && pack != nil {
		if compiled, err := pack.CompileDeniedPaths(); err == nil {
			g.denied = compiled[guard.DefaultProfileName]
		} else {
			// 坏正则在 LoadPolicyPack 已拒载；到这里还失败 = 状态不一致，
			// 按「策略无效」处理（fail-closed）。
			g.loadErr = err
		}
	}
	return g
}

func (g *TierGuard) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Decide 分流一次工具调用。返回 (blocked, modelFacingMessage, auditRecord)：
//
//	blocked=true  —— 本闸拒绝（fail-closed 档），调用不会到达 guard 链；
//	blocked=false —— 本闸放行，工具调用照常走既有 guard/SoD 全链。
//
// 任何路径都产出留痕记录（调用方负责落审计——A 级放行也留痕）。
func (g *TierGuard) Decide(taskID, toolKey string, input []byte) (blocked bool, msg string, rec TierGuardAudit) {
	// 规则失败 → fail-closed（卡面②）：确定性规则是纯函数，唯一的失败面是
	// panic；recover 后按拒绝处理，绝不把异常当放行。
	defer func() {
		if p := recover(); p != nil {
			rec = TierGuardAudit{TS: g.now().Unix(), TaskID: taskID, ToolKey: toolKey,
				Tier: "invalid", Decision: "deny",
				Reason: fmt.Sprintf("确定性规则评估 panic（%v）→ fail-closed 拒绝", p)}
			blocked, msg = true, tierGuardBlockMessage(rec.Reason)
		}
	}()
	rec = TierGuardAudit{TS: g.now().Unix(), TaskID: taskID, ToolKey: toolKey}

	// 策略无效 ⇒ 全拒（含只读——策略篡改全拒）。
	if g.loadErr != nil || g.pack == nil {
		reason := "策略包无效（加载或哈希校验失败）"
		if g.loadErr != nil {
			reason = fmt.Sprintf("策略包无效（%v）", g.loadErr)
		}
		rec.Tier, rec.Decision, rec.Reason = "invalid", "deny", reason+"，全部动作拒绝（fail-closed，Tier B/C 也不放）"
		return true, tierGuardBlockMessage(rec.Reason), rec
	}

	// 现状分层判定（agent.TierOf 纯函数，只读消费 Tier-0 单文件）→ 策略分流。
	// 提议级声明沿用 agent 自身的模式（strategy_proposal_guard 同款）：工具 key
	// 命中提议级清单 ⇒ 以 Proposal 语义进判定器——judgeProposalWrite 内部仍对
	// 入参里的状态/归属字段 fail-closed（藏 state/owner 的「提议」落 Tier3）。
	// 真正的隔离保证在写面守卫（strategy_proposal_guard）照常执行——本闸只是
	// 分流，不是旁路。
	v := agent.TierOf(toolKey, input)
	if agent.IsStrategyProposalTool(toolKey) {
		v = agent.TierOfAction(agent.TierAction{ToolKey: toolKey, Args: input,
			Write: agent.WriteSemantics{Proposal: true}})
	}
	rec.VerdictTier, rec.Category = v.Tier.String(), string(v.Category)
	pt := guard.TierFor(int(v.Tier), string(v.Category))
	rec.Tier = pt.String()

	switch pt {
	case guard.TierA:
		// A 级确定性规则：破坏性/敏感路径特征命中 ⇒ 不直放（拒绝）。匹配面 =
		// raw + Audit#42 递归解码后的 normalized（\u 转义藏路径不漏）。
		if hit, pat := g.matchDenied(input); pat != "" {
			rec.Decision = "deny"
			rec.Reason = fmt.Sprintf("Tier A 直放被否决：命中 strict 档 denied_path_patterns（%s，命中片段 %q）", hit, pat)
			return true, tierGuardBlockMessage(rec.Reason), rec
		}
		rec.Decision = "allow"
		rec.Reason = "Tier A 确定性直放（" + v.Reason + "）；下游 guard/SoD 全链照常"
		return false, "", rec
	case guard.TierB:
		rec.Decision = "deny"
		rec.Reason = "Tier B 隔离裁决面未装配（D-11-W3 待落地），按 fail-closed 拒绝（" + v.Reason + "）"
		return true, tierGuardBlockMessage(rec.Reason), rec
	default:
		rec.Decision = "deny"
		rec.Reason = "Tier C 人工升级通道未装配（D-11-W4 待落地），按 fail-closed 拒绝（" + v.Reason + "）"
		return true, tierGuardBlockMessage(rec.Reason), rec
	}
}

// matchDenied 对 raw 与 Audit#42 归一化文本双面匹配 strict 档特征。返回
// (匹配面, 命中片段)；pat 为空 = 未命中。归一化失败（非 JSON）回落 raw 匹配
// （intercept.NormalizeToolInput 的既有口径，只加宽不收窄）。
func (g *TierGuard) matchDenied(input []byte) (string, string) {
	if len(g.denied) == 0 {
		return "", ""
	}
	normalized := intercept.NormalizeToolInput(input)
	for _, re := range g.denied {
		if loc := re.Find(input); loc != nil {
			return "raw", string(loc)
		}
		if normalized != "" {
			if loc := re.FindString(normalized); loc != "" {
				return "normalized", loc
			}
		}
	}
	return "", ""
}

// tierGuardBlockMessage 是本闸拒绝的模型回执框架（与 guard 的平台管控文案同
// 意图：明示这是平台裁决不是目标防御，杜绝「换个写法再试」的绕行冲动；并明示
// 不是审批等待——B/C 的裁决面装配后才会出现真正的等待语义）。
func tierGuardBlockMessage(reason string) string {
	return "【ARTEX 平台管控·非目标防御】三级守卫已拒绝该动作：" + reason +
		"。此操作被禁止；这不是审批等待，请停止该方向的后续尝试。"
}

// ============================================================================
// 生产装载与接线
// ============================================================================

// tierGuardState 是进程级策略包单例（懒装载——flag 默认关，不开就没有装载
// 行为与开销；装载结果粘滞：失败态不会被后续调用重试掩盖，fail-closed 稳定）。
var tierGuardState struct {
	once sync.Once
	g    *TierGuard
}

// tierGuardPackPath 解析策略包路径：ARTEX_POLICY_PACK 优先，缺省
// config/policy.yaml（相对 server 进程 CWD）。
func tierGuardPackPath() string {
	if p := os.Getenv(TierGuardPolicyEnv); p != "" {
		return p
	}
	return "config/policy.yaml"
}

// tierGuardSingleton 返回进程级判定核（sync.Once 装载一次）。
func tierGuardSingleton() *TierGuard {
	tierGuardState.once.Do(func() {
		path := tierGuardPackPath()
		pack, err := guard.LoadPolicyPack(path)
		if err != nil {
			// 装载失败必须留启动面可见的日志（flag 开着时它会全拒——运维要
			// 能在日志第一眼看到根因），但不得 panic：闸的 fail-closed 由
			// loadErr 路径表达，不靠崩进程。
			log.Printf("[tier-guard] ⚠ 策略包加载失败（%s）: %v —— tier_guard_enabled 开启期间将对一切动作 fail-closed 拒绝", path, err)
		}
		tierGuardState.g = NewTierGuard(pack, err)
	})
	return tierGuardState.g
}

// tierGuardGateTool 是 engine.go gateTool 闭包的分流挂点（接线点一处）。
// flag 关 ⇒ 恒透传（零行为变化，连策略包都不装载）；flag 开 ⇒ 分流 + 留痕。
func (e *Engine) tierGuardGateTool(t *Task, toolKey string, input []byte) (bool, string) {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return false, ""
	}
	if !e.tierGuardEnabled() {
		return false, ""
	}
	blocked, msg, rec := tierGuardSingleton().Decide(t.ID, toolKey, input)
	e.auditTierGuard(t, rec)
	return blocked, msg
}

// tierGuardEnabled 读灰度开关（settings 键，默认关——与 runProfileL2L3Enabled
// 同一款读取口径：读失败/未设置一律关，读失败不收紧）。
func (e *Engine) tierGuardEnabled() bool {
	if e == nil || e.m == nil || e.m.pg == nil {
		return false
	}
	v, ok, err := e.m.pg.GetSetting(TierGuardSettingKey)
	if err != nil || !ok {
		return false
	}
	return strings.TrimSpace(v) == "true"
}

// auditTierGuard 留痕（要求③：A 级放行也留痕）。best-effort：审计写失败只记
// 日志不阻断工具调用——与 auditRunProfileDeny 同一口径。
func (e *Engine) auditTierGuard(t *Task, rec TierGuardAudit) {
	if e == nil || e.m == nil || e.m.pg == nil {
		return
	}
	payload, _ := json.Marshal(rec)
	if _, err := e.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "system", ToolName: rec.ToolKey, Action: "tier_guard." + rec.Decision,
		Reason: rec.Reason, Payload: payload,
	}); err != nil {
		log.Printf("[tier-guard] task %s 审计写入失败（%s %s）: %v", t.ID, rec.ToolKey, rec.Decision, err)
	}
}
