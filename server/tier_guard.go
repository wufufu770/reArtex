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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	ap "github.com/Autumn-27/artex/internal/actionpolicy"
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

	// AUTO-31（卡面 8.4-②）：删除 metadata 命中 ⇒ 本闸不给 allow 也不给
	// 「A 级直放」——删除统一由管道 ActionGate 拦成 delete_pending（批准只走
	// DeleteApproval）。识别面单一规则源（ap.ClassifyAction +
	// agent.ActionMetaForName 同一注册表）；识别失败按原层级走（fail-closed
	// 面不变）。装闸 → passthrough（本闸放行≠执行放行）；未装闸 → fail-closed
	// 拒绝，绝不把删除放给无闸管道。Tier C 的同口径处置腿保留（识别失败的
	// 兜底面）。
	if cls, _, cerr := ap.ClassifyAction(agent.ActionMetaForName(toolKey), input); cerr == nil && cls == ap.ActionDelete {
		if !agent.ActionGateInstalled() {
			rec.Decision = "deny"
			rec.Reason = "删除语义命中但 ActionGate 未装配：fail-closed 拒绝（绝不放给无闸管道；批准只走 DeleteApproval）"
			return true, tierGuardBlockMessage(rec.Reason), rec
		}
		rec.Decision = "passthrough"
		rec.Reason = "删除语义命中：放行进安全管道由 ActionGate 拦成 delete_pending（批准只走 DeleteApproval 专账，防双审批——拦截规则/升级流不再另开 ask）"
		return false, "", rec
	}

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
		rec.Reason = "Tier C 需人工升级裁决，动作按 fail-closed 拒绝（" + v.Reason + "）"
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
// D-11-W4：Tier C 分支落升级流（立案 → 暂停 → 广播）；升级批准下发的一次性
// 授权（grant）在下一次同 (task, tool) 调用时消费一次即失效。
func (e *Engine) tierGuardGateTool(t *Task, toolKey string, input []byte) (bool, string) {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return false, ""
	}
	if !e.tierGuardEnabled() {
		return false, ""
	}
	// 一次性授权消费（升级批准的产物）：命中即放行一次并留痕；LoadAndDelete
	// 原子消费——并发重试同工具只有一个拿到授权，其余照常走分流（不够再立案）。
	if e.tierCGgrantConsume(t, toolKey) {
		return false, ""
	}
	blocked, msg, rec := tierGuardSingleton().Decide(t.ID, toolKey, input)
	if blocked && rec.Tier == "C" {
		// AUTO-29：C 分支不再一律送人工——按语义三路处置（见 tierCDisposition）。
		blocked, msg, rec = e.tierCDisposition(t, toolKey, input, rec)
	}
	// 留痕在处置定稿之后落一次（处置可能改写 Decision/Reason——审计记录的是
	// 最终处置；升级流自身的 tier_c.escalated 另计）。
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

// ============================================================================
// Tier C 语义处置（AUTO-29，0.17.32：D-11 改造——不再为高 Tier 一律创建人工审批）
// ============================================================================

// tierCDisposition 是 Tier C 分支的处置改造（卡面 8.2 D-11 改造原文：
// 「新版本不再将所有高 Tier 动作送人工」「删除统一转第 7 节 DeleteApproval」
// 「越 scope / policy tamper / 未授权目标不弹人工放行卡片，直接 deny」）。
// 三路确定性分流：
//
//	① 越 scope / 未授权目标（agent 判定类别 out_of_scope / scope_expansion）：
//	   直接拒绝——不立案、不暂停、不产生人工「放行一次」入口（含越 scope 的
//	   删除：审批只在有效 scope 内有意义；AUTO-28 GateAction 的 scope 腿先于
//	   删除腿，同口径）；
//	② 删除语义（internal/actionpolicy 统一识别面——元数据声明与 Shell/SQL/HTTP
//	   形态解析同源，经 agent.ActionMetaForName 取同一注册表）：放行进安全管道，
//	   由管道 ActionGate（AUTO-24 Stage-1 插入位）拦成 delete_pending 转
//	   DeleteApproval 一次性人工确认；闸未装配时 fail-closed 拒绝——绝不把删除
//	   放给无闸管道（旧兼容路径会放行删除，结构上禁止）；
//	③ 其余（adjudication / unlisted / fail-closed 组合 = 无法安全判定）：既有
//	   tierCEscalate 升级流原样（立案 → 暂停 → 一次性授权）。
//
// policy tamper 不经过本函数：策略包无效/篡改时 Decide 直接对一切动作全拒
// （rec.Tier="invalid"，本来就不立案不升级——卡面「直接 deny」的既有实现）。
// 返回 (blocked, 模型回执, 定稿留痕)——留痕由调用方在处置定稿后统一落审计。
func (e *Engine) tierCDisposition(t *Task, toolKey string, input []byte, rec TierGuardAudit) (bool, string, TierGuardAudit) {
	// ① 越 scope / 未授权目标：直接 deny（不立案不弹人工放行卡片）。
	if rec.Category == string(agent.CategoryOutOfScope) || rec.Category == string(agent.CategoryScopeExpansion) {
		rec.Reason = "越 scope / 未授权目标：直接拒绝（不立案、不产生人工放行入口）（" + rec.Reason + "）"
		return true, tierGuardBlockMessage(rec.Reason), rec
	}
	// ② 删除语义 → DeleteApproval 管道路由（识别失败 fail-closed）。
	cls, _, cerr := ap.ClassifyAction(agent.ActionMetaForName(toolKey), input)
	if cerr != nil {
		rec.Reason = "删除语义识别失败（" + cerr.Error() + "）→ fail-closed 拒绝（不立案不升级）"
		return true, tierGuardBlockMessage(rec.Reason), rec
	}
	if cls == ap.ActionDelete {
		if !agent.ActionGateInstalled() {
			rec.Reason = "删除动作需转 DeleteApproval，但 ActionGate 未装配 → fail-closed 拒绝（绝不放给无闸管道）"
			return true, tierGuardBlockMessage(rec.Reason), rec
		}
		rec.Decision = "passthrough"
		rec.Reason = "删除语义 → 统一转 DeleteApproval：放行进安全管道，由 ActionGate 拦成 delete_pending 一次性人工确认（本闸放行≠执行放行）"
		return false, "", rec
	}
	// ③ 无法安全判定：既有升级流（立案+暂停+一次性授权语义零改动）。
	blocked, msg := e.tierCEscalate(t, toolKey, rec)
	return blocked, msg, rec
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

// ============================================================================
// Tier C 升级记录流（D-11-W4 升级流 + AUTO-30（0.17.33）AutoRecovery 改造）
// ============================================================================

// 记录流纪律（AUTO-30 改造后口径；原「升级=停世界等人」已废除）：
//   - 【记录载体复用 D-12】：cannot_judge_safely 异常即记录单，exception id
//     即 escalation_id——不另起一张升级表；先响应锁复用 ResolveException 的
//     DB 原子 CAS（第一个响应者赢，失败方拿到「已终态」错误）。
//   - 【拒绝在前，不停世界】：动作本身已被本闸拒绝（fail-closed）；AUTO-30
//     起 cannot_judge_safely 不再默认需要人处理——立案只是记录，任务继续
//     其他分支，绝不 Engine.Pause（卡面表格：「拒绝当前动作，换一条安全路径；
//     其余任务继续；没有安全路径时标记 blocked / partial」）。
//   - 【超时不是放行】：记录单超时由 AutoRecovery sweep 自动处置
//     （deny_continue——动作维持拒绝、任务继续），resolution 标 auto-recovery。
//     本文件不新增扫描线。
//   - 【一次性授权 = 消费即失效（可选人工复核通道）】：人工确需放行某类动作
//     时可在控制台对记录单批准（approve）——下发一张 (task, tool) 一次性
//     授权，闸在分流前原子消费（LoadAndDelete）——拿到授权的动作放行一次
//     （后续 guard/SoD 全链照常）。授权是进程内状态：重启即丢 ⇒ 重试会重新
//     立案（fail-closed 方向）。系统绝不等待这份复核——异常不是审批队列。
//   - 【记录广播】：emitActivity 播报到任务会话镜像（Web UI 可见）；D-14 桥接
//     通道按卡面「就绪后」再接——本文件不发桥接事件。

// tierCGgrants 是人工复核批准下发的一次性授权账本（进程内；key =
// taskID + "|" + toolKey，value = 授权来源的 escalation id）。Engine 结构体
// 在 engine.go（本卡允许文件之外），账本按 tierGuardState 同款进程级单例放本文件。
var tierCGgrants sync.Map

// tierCGgrantKey 构造一次性授权账本的 key。
func tierCGgrantKey(taskID, toolKey string) string {
	return taskID + "|" + toolKey
}

// tierCGgrantConsume 原子消费一张一次性授权：命中返回 true（调用方放行本次
// 工具调用，guard/SoD 全链照常），并落 tier_c.grant_used 审计（放行也留痕）。
func (e *Engine) tierCGgrantConsume(t *Task, toolKey string) bool {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return false
	}
	v, ok := tierCGgrants.LoadAndDelete(tierCGgrantKey(t.ID, toolKey))
	if !ok {
		return false
	}
	escID, _ := v.(int64)
	payload, _ := json.Marshal(map[string]any{
		"task_id": t.ID, "tool_key": toolKey, "exception_id": escID,
	})
	if _, err := e.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "system", ToolName: toolKey, Action: "tier_c.grant_used",
		Reason: "一次性授权消费（升级单批准后的首次同工具调用）", Payload: payload,
		Source: "tier_guard",
	}); err != nil {
		log.Printf("[tier-c] task %s 授权消费审计写入失败（%s）: %v", t.ID, toolKey, err)
	}
	return true
}

// tierCEscalate 是 Tier C 分支的记录宿主（AUTO-30 改造：立案=记录，不停世界）：
// 立案（cannot_judge_safely，open 去重）→ 审计一条（tier_c.escalated，payload
// 带 exception_id）→ 会话播报。动作维持拒绝，任务继续其他分支——绝不 Engine.Pause
// （卡面：「拒绝当前动作，换一条安全路径；其余任务继续」）。立案基础设施不可用
// （pg 缺失/立案失败）⇒ 退回纯拒绝消息（fail-closed：绝不因记录面故障放行）。
func (e *Engine) tierCEscalate(t *Task, toolKey string, rec TierGuardAudit) (bool, string) {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return true, tierGuardBlockMessage(rec.Reason)
	}
	escID := int64(0)
	open, err := e.m.pg.OpenByTask(t.ExpID)
	if err != nil {
		log.Printf("[tier-c] task %s 记录去重检查失败（按无在办单处理）: %v", t.ID, err)
		open = nil
	}
	for _, ex := range open {
		if ex.Kind == db.ExceptionCannotJudgeSafely {
			escID = ex.ID
			break
		}
	}
	if escID == 0 {
		payload, _ := json.Marshal(map[string]any{
			"task_id": t.ID, "exp_id": t.ExpID, "tool_key": toolKey,
			"category": rec.Category, "verdict_tier": rec.VerdictTier,
			"reason": rec.Reason, "tier": "C",
		})
		id, rerr := e.m.pg.RaiseException(t.ExpID, db.ExceptionCannotJudgeSafely, payload, "system")
		if rerr != nil {
			// 立案失败：动作照拒（本闸的拒绝不依赖立案成功），降级为日志。
			log.Printf("[tier-c] task %s 记录立案失败（动作已拒绝）: %v", t.ID, rerr)
			return true, tierGuardBlockMessage(rec.Reason)
		}
		escID = id
		e.auditTierCEvent(t, toolKey, escID, rec.Reason)
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text",
		Summary: fmt.Sprintf("【自动恢复】无法安全判定的动作 %s 已拒绝并记录 #%d（cannot_judge_safely）：任务继续其他分支，不再停世界等人；确需放行该类动作可在控制台对记录单人工复核批准（一次性授权）。", toolKey, escID)})
	log.Printf("[tier-c] task %s 动作 %s 已拒绝并记录 #%d（任务继续其他分支，未暂停）", t.ID, toolKey, escID)
	msg := "【ARTEX 平台管控·非目标防御】三级守卫已拒绝该动作（Tier C，无法安全判定），已记录 #" +
		strconv.FormatInt(escID, 10) + "。此操作被禁止；这不是审批等待——任务继续其他分支，请换一条安全路径。" +
		"确需放行该类动作时由操作者在控制台对记录单人工复核批准（一次性授权）。"
	return true, msg
}

// auditTierCEvent 落升级立案审计一条（tier_c.escalated，payload 带 exception_id
// ——审计计数按 payload 过滤的口径不变）。
func (e *Engine) auditTierCEvent(t *Task, toolKey string, escID int64, reason string) {
	payload, _ := json.Marshal(map[string]any{
		"exception_id": escID, "task_id": t.ID, "tool_key": toolKey,
	})
	if _, err := e.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "system", ToolName: toolKey, Action: "tier_c.escalated",
		Reason: reason, Payload: payload, Source: "tier_guard",
	}); err != nil {
		log.Printf("[tier-c] task %s 升级审计写入失败（#%d）: %v", t.ID, escID, err)
	}
}

// RespondTierCEscalation 是记录单的可选人工复核入口（先响应锁）：第一个把异常
// 从 open 推到终态的响应者赢（ResolveException 的 DB 原子 CAS），输家拿到
// 「已终态」错误——锁竞争失败不产生第二次裁决。AUTO-30 起：系统绝不等待这份
// 复核（异常不是审批队列，任务照常运行）；approve=true ⇒ 下发 (task, tool)
// 一次性授权（下次同工具调用消费一次；任务若因其他路径处于暂停则顺带恢复）；
// approve=false ⇒ 记录落终态（动作维持拒绝），无其他效果。resolution 用
// approve:/deny: 前缀保证可回放。响应与恢复都进审计链（ResolveException 落
// exception.resolved，Actor=responder）。
// HTTP 端点在 D-10-W3（异常处理写操作）接线；本卡交付响应语义本体。
func (e *Engine) RespondTierCEscalation(escalationID int64, approve bool, responder string) error {
	if e == nil || e.m == nil || e.m.pg == nil {
		return fmt.Errorf("升级响应面未装配")
	}
	if escalationID <= 0 {
		return fmt.Errorf("escalation id 非法（%d）", escalationID)
	}
	if responder == "" {
		return fmt.Errorf("responder 不能为空（响应必须留人）")
	}
	ex, err := e.m.pg.ExceptionByID(escalationID)
	if err != nil {
		return fmt.Errorf("读升级单失败: %w", err)
	}
	if ex == nil {
		return fmt.Errorf("升级单 #%d 不存在", escalationID)
	}
	if ex.Kind != db.ExceptionCannotJudgeSafely {
		return fmt.Errorf("异常 #%d 不是升级单（kind=%s）", escalationID, ex.Kind)
	}
	var p struct {
		TaskID  string `json:"task_id"`
		ToolKey string `json:"tool_key"`
	}
	_ = json.Unmarshal(ex.Payload, &p)
	verb, outcome := "deny", "动作维持拒绝（任务照常运行——本记录流不停世界）"
	if approve {
		verb, outcome = "approve", "一次性授权已下发（下次同工具调用消费一次）"
	}
	resolution := fmt.Sprintf("%s:记录单 #%d 人工复核（%s）", verb, escalationID, outcome)
	if err := e.m.pg.ResolveException(escalationID, resolution, responder); err != nil {
		// 锁竞争失败/已终态：原样上抛——绝不基于失败的锁申请做第二次裁决。
		return err
	}
	if !approve {
		log.Printf("[tier-c] 记录单 #%d 被 %s 复核拒绝（动作维持拒绝，任务照常）", escalationID, responder)
		return nil
	}
	// 批准：先发授权再顺带恢复——恢复唤醒的重试时授权必须在位（任务若因其他
	// 路径处于暂停才需要恢复；本记录流自身从不停世界）。
	if p.ToolKey != "" && p.TaskID != "" {
		tierCGgrants.Store(tierCGgrantKey(p.TaskID, p.ToolKey), escalationID)
	}
	if t, ok := e.m.Task(p.TaskID); ok && t != nil {
		e.Resume(t)
		log.Printf("[tier-c] 记录单 #%d 被 %s 批准（%s 一次性授权在位；任务如处于暂停已顺带恢复）", escalationID, responder, p.ToolKey)
	} else {
		log.Printf("[tier-c] 记录单 #%d 被 %s 批准，但任务 %s 不在册（已删除？）——授权已登记", escalationID, responder, p.TaskID)
	}
	return nil
}
