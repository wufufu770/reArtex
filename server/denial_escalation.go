package server

// 连续拒绝升级路径（方案 v3 缺陷 B6）：同一 (task, tool, reason_code, intent)
// 连续被拒 ≥3 次 ⇒ 【撞墙的那一条意图】转 blocked（带拒绝摘要）+ 绑定会话播报
// 「需人工处理」。
//
// 为什么要有它：被拦后 worker 看到的只是一条错误字符串，它会换措辞重试——
// 同一堵墙撞 N 次毫无产出（远程实测任务 15 卡死 10+ 分钟）。升级到 blocked 后
// 意图停在等人处理的形态（可经 rerun-blocked 重跑），且群里有播报。
//
// 计数键带意图维度（2026-12 修）：旧口径的键是 (task, tool, reason_code)，不含
// 意图 ⇒ 同任务里任意一条意图撞同一堵墙都共用一个计数器，升级时又把该任务
// 【所有 running 意图】一起转 blocked（实测任务 #3：一次 Bash 三连拒把 #13/
// #14/#15 三条无关意图转 blocked，它们的租约心跳因 state≠'running' 续租失败，
// 被 workCancel("lease lost") 腰斩）。现在：按意图分桶计数、升级只阻断撞墙的
// 那一条意图；意图 id 未知（0）时【只发升级播报、不阻断任何意图】，绝不
// 退化成全量阻断。
//
// 环境类失败（normalizer_malformed / normalizer_unavailable 等规整抖动）不计入
// 连续拒绝计数——它们不是对 worker 行为的实质性拒绝（见 environmentalDenialCodes）。
//
// out_of_scope 首拒附带 add_company_scope 建议（提示里带上，worker 学得会走
// 扩权请求而不是硬撞）。
//
// 计数是进程内的（重启即清）：升级是「止损」不是「记账」——重启后 worker 再撞
// 墙照样会重新升级，漏不了。

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// denialEscalationThreshold 是触发升级的连续同类拒绝次数。
const denialEscalationThreshold = 3

// denialKey 是计数键：task \x00 tool \x00 reason_code \x00 intent_id。
// intent 维度：不同意图撞同一堵墙互不牵连（不同意图各自计数、各自升级）。
// reason 维度对拦截规则的拒绝带消息摘要（见 denialRuleDim）：避免不同规则
// 共用 rule_deny 一个桶（C-ESC-1，0.18.119）。
type denialKey struct {
	task, tool, reason string
	intent             int64
}

// denialRuleDim 给出计数键的规则维度：只有拦截规则的兜底码 rule_deny 需要
// 摘要区分（不同规则此前共用这一个桶）；有结构化 reason_code 时为空。
func denialRuleDim(reasonCode, denialMessage string) string {
	if reasonCode != "rule_deny" {
		return ""
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(denialMessage)))
	return hex.EncodeToString(sum[:4])
}

// denialKeyReason 把规则维度并进计数键的 reason 段（不改变 recordDenial 签名）。
func denialKeyReason(reasonCode, denialMessage string) string {
	if dim := denialRuleDim(reasonCode, denialMessage); dim != "" {
		return reasonCode + ":" + dim
	}
	return reasonCode
}

// intentOf 取可选意图 id（省略 ⇒ 0 = 意图未知）。
func intentOf(ids []int64) int64 {
	if len(ids) == 0 {
		return 0
	}
	return ids[0]
}

// reasonCodeFromDenialMessage 从拒绝消息里抠 reason_code：
// "[SoD] 拒绝执行：reason_code=out_of_scope；..." → out_of_scope；
// 拦截规则的拒绝没有 reason_code ⇒ "rule_deny"。
var reasonCodeRe = regexp.MustCompile(`reason_code=([a-z0-9_]+)`)

func reasonCodeFromDenialMessage(msg string) string {
	if m := reasonCodeRe.FindStringSubmatch(msg); m != nil {
		return m[1]
	}
	return "rule_deny"
}

// environmentalDenialCodes 是「环境类失败」的原因码（方案 v6 D3，d2d 失败
// 七分类的精简版）：基础设施/额度/裁决通道的抖动——不是对 worker 行为的
// 实质性拒绝，不计入 B6 连续拒绝计数（否则目标站抖两下就把正要出成果的
// 意图升到 blocked）。
var environmentalDenialCodes = map[string]bool{
	"normalizer_unavailable": true, "normalizer_malformed": true,
	"scope_check_unavailable": true,
	"tool_health_unavailable": true, "quota_check_unavailable": true,
	"auditor_unavailable": true, "execution_token_invalid": true,
}

// denialEscalation 记录每任务的连续拒绝计数（引擎侧持有）。
type denialEscalation struct {
	mu    sync.Mutex
	count map[denialKey]int
}

func newDenialEscalation() *denialEscalation {
	return &denialEscalation{count: map[denialKey]int{}}
}

// recordDenial 记一次拒绝；达到阈值返回 true（调用方执行升级动作）。
// intentID 可选：被拒调用所属的意图 id（省略 ⇒ 0 = 未知）——计数按意图分桶。
func (d *denialEscalation) recordDenial(taskID, toolName, reasonCode string, intentID ...int64) bool {
	if taskID == "" {
		return false
	}
	k := denialKey{taskID, toolName, reasonCode, intentOf(intentID)}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.count[k]++
	return d.count[k] >= denialEscalationThreshold
}

// resetTool 清掉该 (task, tool, reason_code, intent) 的计数（同工具的其它
// reason_code、其它意图的计数保留——换了原因码或换了意图本来就是新的一类）。
func (d *denialEscalation) resetTool(taskID, toolName, reasonCode string, intentID ...int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.count, denialKey{taskID, toolName, reasonCode, intentOf(intentID)})
}

// resetToolAll 在工具调用成功后清掉该 (task, tool, intent) 的全部拒绝计数
// （C-ESC-1）：成功说明墙已被绕过或条件已变，旧计数不应继续累计。
func (d *denialEscalation) resetToolAll(taskID, toolName string, intentID int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for k := range d.count {
		if k.task == taskID && k.tool == toolName && k.intent == intentID {
			delete(d.count, k)
		}
	}
}

// onToolDenial 是 B6 的观察点：工具调用被拒（拦截规则 / SoD 链）时由引擎回灌
// 处调用。intentID 可选：被拒调用所属的意图 id（省略或 0 = 意图未知）。
// 达到阈值 ⇒ 该意图转 blocked + 会话播报；意图未知 ⇒ 只发升级播报，不阻断
// 任何意图（绝不退化成全量阻断）。
func (s *Server) onToolDenial(taskID, toolName, denialMessage string, intentID ...int64) {
	iid := intentOf(intentID)
	reasonCode := reasonCodeFromDenialMessage(denialMessage)
	if environmentalDenialCodes[reasonCode] {
		return // D3 环境类失败：不计数（实质拒绝才升 blocked）
	}
	// F4 空缺源③（方案 v10 §16）：授权类硬停（锁定基线/删除破坏）的拒绝逐次入账
	// kind=authorization。authorization 类只入账不唤醒（授权空缺必须停——只能由人
	// 补范围/给额度，自动唤醒产意图等于让 agent 自己给自己扩权，见 server/gapwake.go
	// 的硬停止注释）。同 (task, detail) 的 open 行由 gap 层去重，重复撞墙不刷账。
	if reasonCode == sodpolicy.ReasonPlatformBaseline || reasonCode == sodpolicy.ReasonDestructiveAction {
		if numeric, perr := strconv.ParseInt(taskID, 10, 64); perr == nil && numeric > 0 {
			s.openGap(numeric, db.GapAuthorization, trunc(denialMessage, 300))
		}
	}
	keyReason := denialKeyReason(reasonCode, denialMessage)
	if !s.denials.recordDenial(taskID, toolName, keyReason, iid) {
		return
	}
	s.denials.resetTool(taskID, toolName, keyReason, iid)
	numeric, _ := strconv.ParseInt(taskID, 10, 64)
	if numeric <= 0 || s.m == nil {
		return
	}
	t, ok := s.m.Task(taskID)
	if !ok || t == nil || t.Store == nil {
		return
	}
	summary := fmt.Sprintf("%s 被 %s 连续拒绝 %d 次（reason_code=%s），需人工处理",
		toolName, "平台", denialEscalationThreshold, reasonCode)
	hint := denialHintFor(reasonCode)
	if reasonCode == "out_of_scope" {
		// 0.15.56：out_of_scope 的提示按被拒目标动态生成——与已授权域同根域时
		// 点名那条「一次沉淀」的根域授权；取不到同根域再回落静态文案。
		if dyn := s.outOfScopeHint(numeric, denialMessage); dyn != "" {
			hint = dyn
		}
	}
	blockedReason := trunc(denialMessage, 300)
	// v0.10.1 用户拍板「一条一条事件出来，不是合到一起」：升级与每个意图转
	// blocked 各自独立成一条事件/播报，不再把意图清单拼进同一行摘要。
	// 事件 1：升级本身。
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true,
		Summary: summary + suffixHint(hint)})
	// 事件 2..N：被阻断的意图各一条——【只有撞墙的那一条意图】。
	// 旧口径在这里遍历 RunningIntentIDs() 把本任务所有在跑意图一起转 blocked，
	// 一次三连拒就能腰斩同任务的无关意图（它们随后租约续租失败被 workCancel
	// 腰斩）。现在只阻断 iid：意图 id 未知（0）时一条都不阻断，只留升级播报。
	var blockedIDs []int64
	if iid > 0 {
		if _, err := t.Store.SetIntentBlockedWithReason(iid, blockedReason); err == nil {
			blockedIDs = append(blockedIDs, iid)
			s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true,
				Summary: fmt.Sprintf("意图 #%d 已转 blocked：%s 连续拒绝（reason_code=%s）", iid, toolName, reasonCode)})
		}
	}
	// F4 空缺源①（方案 v10 §16）：B6 升级（意图转 blocked）= 一条动作空缺——
	// worker 反复撞同一堵墙说明「想做的动作做不成」，入账 kind=action 并触发一次
	// 定向唤醒（让监督者产出绕行意图或收口判断）。
	s.openGap(numeric, db.GapAction, trunc(denialMessage, 300))
	// 绑定会话播报（总控/群聊里看得见）：同样一条事件一条消息。
	if sess, err := s.m.pg.SessionByTask(numeric); err == nil && sess != nil {
		s.say(sess.ID, numeric, "system", "system",
			fmt.Sprintf("【需人工处理】任务 #%s：%s%s", taskID, summary, suffixHint(hint)))
		for _, id := range blockedIDs {
			s.say(sess.ID, numeric, "system", "system",
				fmt.Sprintf("【意图 blocked】任务 #%s：意图 #%d 已转 blocked（%s 连续拒绝，reason_code=%s）",
					taskID, id, toolName, reasonCode))
		}
	}
	log.Printf("[escalation] task %s %s（blocked 意图 %d 个）", taskID, summary, len(blockedIDs))
}

func suffixHint(hint string) string {
	if hint == "" {
		return ""
	}
	return "。" + hint
}

// denialHintFor 给各 reason_code 生成改道提示（B6 升级播报与 deny 消息共用）；
// v4.1 新增四个合并闸原因码的口径。
func denialHintFor(reasonCode string) string {
	switch reasonCode {
	case "out_of_scope":
		// 0.15.56 文案如实化：旧文案让 agent 「用 add_task_scope 走扩权」——但
		// root_domain/company 刻意不在 agent 扩权白名单里（db/task_scope_expansion.go，
		// 边界整体推翻必须人工确认），agent 照做只会被拒，然后逐个子域硬撞。
		return "目标不在任务范围内。DNS 解析类探测（dig/nslookup/host/whois 单命令）对已授权根域的兄弟子域会自动放行；要触碰（HTTP/扫描/利用）范围外主机，需要操作者的授权行：agent 侧只能 add_task_scope 加精确子域/IP（预算内），root_domain/company 属人工授权——请在升级播报里向操作者点名目标根域，由操作者登记后重跑。若本次是文件操作：相对路径会按解析后的绝对路径判定出界，请先 cd 到目标目录再操作，或直接使用绝对路径（方案 v9.2 §3.5-F6 hint 案）"
	case "destructive_action":
		return "删除/破坏类动作被锁定基线硬拦且不可放行——请改用非破坏方式达成目的（例如查询代替删除）"
	case "auditor_deny":
		return "auditor 否决了本次调用（见拒绝理由）——请按理由调整方式后重试，或把诉求写进任务提示让人工裁决"
	case "category_deny":
		return "拦截种类配置为硬拒——如属误配请联系操作者在拦截页调整该种类"
	case "ask_declined":
		return "放行请求未被批准——请改用获批范围内的替代动作"
	case "auditor_unavailable":
		return "审计裁决暂时不可用——稍后重试或等待人工审批"
	case "category_cap_exceeded":
		return "该类动作的本任务配额已用尽——收拢同类动作或请求人工扩额"
	}
	return ""
}

// deniedHostRe 从拒绝消息里抠被拒目标：`目标 "X" 不在本任务的授权范围内`
// （gate.go 的 Note 文案）。
var deniedHostRe = regexp.MustCompile(`目标 "([^"]+)"`)

// deniedTargetHost 从拒绝消息提取被拒目标 host；取不到 ⇒ ""。
func deniedTargetHost(msg string) string {
	if m := deniedHostRe.FindStringSubmatch(msg); m != nil {
		return m[1]
	}
	return ""
}

// outOfScopeHint 是 out_of_scope 的动态提示：被拒目标与任务范围中某条域名行
// 同根域时，点名那条「一次沉淀」的人工授权——操作者登记 root_domain=<基域>
// 一次，全子域放行、不再逐域询问。取不到同根域 / 资产库不可用 ⇒ 空串（调用
// 方回落 denialHintFor 的静态文案）。任何数据库失败都回落，不改变升级动作本身。
func (s *Server) outOfScopeHint(taskID int64, denialMessage string) string {
	host := deniedTargetHost(denialMessage)
	if host == "" || taskID <= 0 || s.m == nil || s.m.pg == nil {
		return ""
	}
	base, err := s.m.pg.Assets().ScopeSiblingBase(taskID, host)
	if err != nil || base == "" {
		return ""
	}
	return fmt.Sprintf("被拒目标 %s 与已授权根域 %s 同域：DNS 解析类探测（dig/nslookup/host/whois 单命令）已自动放行，可直接枚举；要触碰（HTTP/扫描/利用）同级子域，请操作者做一次根域沉淀——登记 root_domain=%s（任务页范围登记或会话批准），一次授权后全子域放行、不再逐域询问。agent 可先 insert_assets 登记发现的主机（自动纳范围）后再探测",
		host, base, base)
}
