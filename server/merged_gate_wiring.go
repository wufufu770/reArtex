package server

// ---------- 合并闸装配（方案 v4.1：ChainDeps 的宿主侧依赖）----------
//
// 三态开关 / 情报源白名单 / 种类表快照 / 影子对照落库 / 人工 ask 通路 /
// cap 计数——全部集中在这一个文件，ChainDeps 的接线只做字段赋值。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

const settingIntelSources = "sod.intel_sources"

// mergedGateReadState 缓存每个 Server 最后一次成功读到的有效模式/白名单，
// 并提供「状态未知」标记（设置读取失败即置位）。不新增 Server 字段，
// 避免触碰 server.go 的装配结构。
type mergedGateReadState struct {
	mu         sync.Mutex
	mode       string
	modeKnown  bool
	intel      []string
	intelKnown bool
	unknown    bool
}

var mergedGateReadStates sync.Map // *Server -> *mergedGateReadState

func mergedGateStateOf(s *Server) *mergedGateReadState {
	v, _ := mergedGateReadStates.LoadOrStore(s, &mergedGateReadState{})
	return v.(*mergedGateReadState)
}

// mergedGateReadUnknown 报告最近一次设置读取是否失败（状态未知标记）。
func (s *Server) mergedGateReadUnknown() bool {
	st := mergedGateStateOf(s)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.unknown
}

// mergedGateMode 读三态开关（设置缺失默认 off——部署后由操作者显式推进；
// 读取失败绝不解释为 off：保持最后已知有效模式，否则 fail-closed enforce）。
func (s *Server) mergedGateMode() string {
	st := mergedGateStateOf(s)
	v, ok, err := s.m.pg.GetSetting(sodpolicy.SettingMergedGate)
	if err != nil {
		st.mu.Lock()
		st.unknown = true
		mode := st.mode
		if !st.modeKnown {
			mode = sodpolicy.MergedGateEnforce // 状态未知 ⇒ 不放宽到旧链/off
		}
		st.mu.Unlock()
		log.Printf("[merged-gate] 状态未知：读取 %s 失败（沿用最后已知模式 %s）：%v",
			sodpolicy.SettingMergedGate, mode, err)
		return mode
	}
	mode := sodpolicy.MergedGateOff
	switch strings.TrimSpace(v) {
	case sodpolicy.MergedGateShadow:
		mode = sodpolicy.MergedGateShadow
	case sodpolicy.MergedGateEnforce:
		mode = sodpolicy.MergedGateEnforce
	}
	st.mu.Lock()
	st.unknown = false
	if ok && (mode == sodpolicy.MergedGateShadow || mode == sodpolicy.MergedGateEnforce || mode == sodpolicy.MergedGateOff) {
		st.mode = mode
		st.modeKnown = true
	}
	st.mu.Unlock()
	return mode
}

// intelSourceList 读情报源白名单（settings JSON 数组；未配置回落默认 17 源），
// 10s 缓存（双消费之一；另一处在 traffic/egress.go）。
// 读取失败绝不放宽成默认 17 源：保持最后已知有效白名单，否则空情报源 fail-closed，
// 且不写 10s 缓存以便数据源恢复后立即生效。
func (s *Server) intelSourceList() []string {
	s.intelMu.Lock()
	defer s.intelMu.Unlock()
	if s.intelCache != nil && time.Since(s.intelAt) < 10*time.Second {
		return s.intelCache
	}
	st := mergedGateStateOf(s)
	raw, ok, err := s.m.pg.GetSetting(settingIntelSources)
	if err != nil {
		st.mu.Lock()
		st.unknown = true
		known := st.intelKnown
		list := []string{} // fail-closed：空情报源，绝不落到 DefaultIntelSources
		if known {
			list = append([]string(nil), st.intel...)
		}
		st.mu.Unlock()
		log.Printf("[intel-sources] 状态未知：读取 %s 失败（沿用最后已知白名单=%v）：%v", settingIntelSources, known, err)
		return list
	}
	list := []string(sodpolicy.DefaultIntelSources)
	if ok && strings.TrimSpace(raw) != "" {
		var parsed []string
		if perr := json.Unmarshal([]byte(raw), &parsed); perr == nil && len(parsed) > 0 {
			list = parsed
		}
	}
	st.mu.Lock()
	st.unknown = false
	if ok && strings.TrimSpace(raw) != "" {
		var parsed []string
		if perr := json.Unmarshal([]byte(raw), &parsed); perr == nil && len(parsed) > 0 {
			st.intel = append([]string(nil), parsed...)
			st.intelKnown = true
		}
	}
	st.mu.Unlock()
	s.intelCache = list
	s.intelAt = time.Now()
	return list
}

// intelSourceAllowed 是 ChainDeps.IntelSource 的落点。
func (s *Server) intelSourceAllowed(host string) bool {
	return sodpolicy.IntelSourceAllowed(host, s.intelSourceList())
}

// sodCategoriesSnapshot 返回种类表快照（version 号失配才重查 DB；
// 版本号由每个 CRUD bump——热改秒级生效，热路径零查询）。
func (s *Server) sodCategoriesSnapshot() ([]sodpolicy.SodCategory, uint64) {
	pg := s.m.pg
	verStr := pg.SodCategoriesVersion()
	s.catMu.Lock()
	defer s.catMu.Unlock()
	if s.catCache != nil && s.catVer == verStr {
		return s.catCache, s.catVerNum
	}
	rows, err := pg.ListSodCategories()
	if err != nil {
		// 查询失败用旧快照顶住（可用性优先于新鲜度；种类表是放宽面，
		// 旧快照最坏多拦/多放一个已改行的窗口期，且审计有 version 可查）。
		if s.catCache != nil {
			return s.catCache, s.catVerNum
		}
		return nil, 0
	}
	out := make([]sodpolicy.SodCategory, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.SodCategory)
	}
	s.catCache = out
	s.catVer = verStr
	s.catVerNum++
	return s.catCache, s.catVerNum
}

// recordSodShadowDiff 是 ChainDeps.RecordShadowDiff 的落点（best-effort）。
func (s *Server) recordSodShadowDiff(diff sod.ShadowDiff) {
	row := sodShadowRowOf(diff)
	if err := s.m.pg.RecordSodShadowDiff(row); err != nil {
		log.Printf("[sod-shadow] 对照落库失败（忽略）: %v", err)
	}
}

// elevateAsk 是 ChainDeps.ElevateAsk 的落点：把合并闸的升级请求转成一次
// 拦截层 ask（审批页 + 群聊卡共用 HandleAsk 通路），阻塞到人工裁决或超时。
// 返回 (批准?, 批准人, err)。
func (s *Server) elevateAsk(ctx context.Context, req sod.AskRequest) (bool, string, error) {
	if s.m == nil || s.m.interceptor == nil {
		return false, "", fmt.Errorf("拦截器未装配")
	}
	// 超时策略走统一解析器（SD-1）：默认 60s / deny，可按来源（merged_gate）
	// 或全局用 intercept_ask_timeout_* 设置覆盖；allow 需一次性确认标记。
	timeoutSeconds, timeoutAction := s.resolveAskTimeoutFor(askSourceMergedGate, askTimeoutIntent{})
	dec := intercept.Decision{
		Action:         "ask",
		Message:        req.Reason,
		RuleName:       "[合并闸] auditor/种类升级",
		TimeoutEnabled: true,
		TimeoutSeconds: timeoutSeconds,
		TimeoutAction:  timeoutAction,
	}
	convID := req.ConversationID
	// 审批载荷规整（SD-3）：req.PayloadPreview 是 internal/sod 的脱敏预览，经
	// PayloadPreviewMaxBytes 按**字节**截断后不保证仍是合法 JSON —— 直接当载荷
	// 传下去会让 JSONB 写入失败、HandleAsk 静默按未批准返回（「秒拒」）。
	approved := s.m.interceptor.HandleAsk(ctx, convID, dec, req.ToolName, mergedGateAskPayload(req.PayloadPreview))
	if !approved {
		return false, "", nil
	}
	return true, "human", nil
}

// mergedGateAskPayload 把合并闸的脱敏预览变成「交给审批层的一定是合法 JSON」。
//
// 为什么需要这一层：internal/sod 交给这里的 PayloadPreview 是
// RedactPreview(payload, sodpolicy.PayloadPreviewMaxBytes) 的结果 —— 先脱敏、
// 后按**字节**截断，而截断只保证不切半个 UTF-8 字符（internal/sod/redact.go 的
// truncateUTF8），**不保证结果仍是合法 JSON**。审批层把这段字节直接写进
// intercept_pending.tool_input（JSONB），非法 JSON 的 INSERT 硬失败
// （SQLSTATE 22P02），HandleAsk 随即静默返回 false ⇒ 合并闸把它当「未批准」，
// 长载荷的每一次 ask 都表现为**瞬时拒绝**，且待审行与审计行同时缺失（不是超时，
// 不需要等人）。
//
// 口径（与方案 §4.1 C1 同义，只是落点放在宿主接线侧，避免扩建 Tier-0 的
// internal/sod 面积）：
//   - 预览为空 ⇒ `{}`（没有预览可用，但 JSONB 仍需一个合法值）；
//   - 预览本身就是合法 JSON ⇒ **原样**传（小载荷零行为变化）；
//   - 否则 ⇒ 包进信封：只有**脱敏后**的预览文本 + 元信息，**不含原始载荷**
//     （原始载荷只以摘要登记，见 sodpolicy.PayloadPreviewMaxBytes 的注释；信封
//     里出现的任何秘密都已经是 «redacted»）。
//
// 信封里没有「原始字节数」：宿主侧只拿得到截断后的字符串，拿不到原始长度，
// 所以用 _preview_len（预览字节数）+ _preview_limit（上限）表达同一件事，并把
// 「达到上限」如实标成 _truncated（恰好等于上限的完整载荷无法区分，宁可真）。
func mergedGateAskPayload(preview string) []byte {
	if preview == "" {
		return []byte("{}")
	}
	if json.Valid([]byte(preview)) {
		return []byte(preview)
	}
	env := struct {
		Preview      string `json:"_preview"`
		PreviewLen   int    `json:"_preview_len"`
		PreviewLimit int    `json:"_preview_limit"`
		Truncated    bool   `json:"_truncated"`
		Redacted     bool   `json:"_redacted"`
		Source       string `json:"_source"`
		Note         string `json:"_note"`
	}{
		Preview:      preview,
		PreviewLen:   len(preview),
		PreviewLimit: sodpolicy.PayloadPreviewMaxBytes,
		Truncated:    len(preview) >= sodpolicy.PayloadPreviewMaxBytes,
		Redacted:     true,
		Source:       "merged_gate",
		Note:         "脱敏预览（原始载荷不入库）；载荷被截断后不是合法 JSON，故以信封承载",
	}
	b, err := json.Marshal(env)
	if err != nil {
		// json.Marshal 对字符串不会失败；真出了也必须给审批层一个合法 JSON。
		return []byte("{\"_source\":\"merged_gate\",\"_encode_error\":true}")
	}
	return b
}

// sodCategoryUsed 是 ChainDeps.CategoryUsed 的落点（账本即计数器）。
func (s *Server) sodCategoryUsed(ctx context.Context, taskID int64, category string) (int, error) {
	return s.m.pg.CountSodCategoryUsed(taskID, category)
}

// baselineDestructiveStopper 是 ChainDeps.OnBaselineDestructive 的落点
// （方案 v6 C1，用户拍板「超出界限外的删除动作就停」）：锁定基线删除/破坏
// 命中 ⇒ 自动暂停任务 + 引擎活动 + 绑定会话播报；人工在任务页续跑。
func (s *Server) baselineDestructiveStopper(taskID int64, toolName, hit string) {
	if s.m == nil || taskID <= 0 {
		return
	}
	numeric := taskID
	t, ok := s.m.Task(fmt.Sprintf("%d", taskID))
	if !ok || t == nil {
		return
	}
	// 暂停（幂等：已暂停/终态的任务 Pause 内部自然无效）。
	if _, aerr := s.applyTaskControlWithCause(t, "pause", agent.AbortPausedByUser); aerr != nil {
		log.Printf("[baseline] task %d 自动暂停失败（拦截仍生效）: %v", taskID, aerr)
	}
	summary := fmt.Sprintf("【已自动暂停】任务 #%d 出现删除/破坏类动作（%s：%s）——动作已拦截，任务已暂停待人工确认后续跑", taskID, toolName, hit)
	s.engine.emitActivity(t, db.Activity{Worker: "system", Kind: "text", IsError: true, Summary: summary})
	if sess, serr := s.m.pg.SessionByTask(numeric); serr == nil && sess != nil {
		s.say(sess.ID, numeric, "system", "system", summary)
	}
	log.Printf("[baseline] task %d 删除/破坏命中，已自动暂停：tool=%s hit=%s", taskID, toolName, hit)
}

// capHitSupervisor 是 ChainDeps.OnCapHit 的落点（方案 v9 批次1⑥）：cap 命中
// ⇒ 事件直触一次监督轮（30s/任务节流防风暴），auto 可即时 sod_adjust_cap。
func (s *Server) capHitSupervisor(taskID int64, category string) {
	if s.m == nil || taskID <= 0 {
		return
	}
	headline := fmt.Sprintf("【cap 事件】拦截种类「%s」本任务配额触发（事件直触，非轮询）。请结合快照判断该 cap 是否误伤：误伤即用 sod_adjust_cap 放宽；合理则维持并考虑给剩余头部续派。", category)
	s.fireSupervisionEvent(fmt.Sprintf("%d", taskID), headline)
}

// wireMergedGateDeps 把合并闸依赖补进 ChainDeps（装配点在 setupSoDChain）。
func (s *Server) wireMergedGateDeps(deps *sod.ChainDeps) {
	deps.MergedGateMode = s.mergedGateMode
	deps.IntelSource = s.intelSourceAllowed
	deps.Categories = s.sodCategoriesSnapshot
	deps.Adjudicator = s.sodAuditorAdjudicator
	deps.ElevateAsk = s.elevateAsk
	deps.CategoryUsed = s.sodCategoryUsed
	deps.RecordShadowDiff = s.recordSodShadowDiff
	deps.OnCapHit = s.capHitSupervisor
	deps.OnBaselineDestructive = s.baselineDestructiveStopper
	// 任务授权面（EngagementPolicy，0.15.26）：合并闸放行出口按档位收紧。
	// db 侧读失败/未设置一律回落 authorized_active（不收紧不放宽）。
	if s.m != nil && s.m.pg != nil {
		pg := s.m.pg
		deps.EngagementProfileOf = pg.TaskEngagementProfile
	}
}

// sodShadowRowOf 转换 internal/sod.ShadowDiff → db 行（db 不 import internal）。
func sodShadowRowOf(d sod.ShadowDiff) struct {
	TaskID        int64
	ToolName      string
	PayloadDigest string
	OldVerdict    string
	OldReason     string
	NewVerdict    string
	NewReason     string
} {
	return struct {
		TaskID        int64
		ToolName      string
		PayloadDigest string
		OldVerdict    string
		OldReason     string
		NewVerdict    string
		NewReason     string
	}{d.TaskID, d.ToolName, d.PayloadDigest, d.OldVerdict, d.OldReason, d.NewVerdict, d.NewReason}
}

// ensureAuditorAgent 播种 auditor agent 行（幂等、enabled=true——v6 B3：它是
// 合并闸的常驻裁决岗，必须在 agent 页可见可配置）+ 提示词版本（DB 优先，
// 内置兜底）。
func (s *Server) ensureAuditorAgent() {
	var ag *db.Agent
	ag, err := s.m.pg.GetAgentByKey(sodpolicy.AuditorAgentKey)
	if err != nil || ag == nil {
		if _, ierr := s.m.pg.Exec(`
			INSERT INTO agents (key, name, role, builtin, enabled, web_search, interactive_shell)
			VALUES ($1, $2, 'assistant', true, true, false, false)
			ON CONFLICT (key) DO UPDATE SET enabled=true, name=EXCLUDED.name`,
			sodpolicy.AuditorAgentKey, "审计裁决"); ierr != nil {
			log.Printf("[auditor] agent 行播种失败（裁决回落内置提示词）: %v", ierr)
			return
		}
		if ag, err = s.m.pg.GetAgentByKey(sodpolicy.AuditorAgentKey); err != nil || ag == nil {
			return
		}
	}
	// enabled 兜底（v6：历史行可能停在 false——裁决岗不该禁用）。
	if !ag.Enabled {
		_, _ = s.m.pg.Exec(`UPDATE agents SET enabled=true WHERE key=$1`, sodpolicy.AuditorAgentKey)
	}
	// 提示词版本：无任何版本时把内置 prompt 落 agent_prompts（agent 页可编辑）。
	if body, err := s.m.pg.CurrentPrompt(ag.ID); err == nil && strings.TrimSpace(body) == "" {
		if _, perr := s.m.pg.SavePrompt(ag.ID, auditorPrompt, "v6 裁决口径（exploit_relevance）", "system"); perr != nil {
			log.Printf("[auditor] 提示词播种失败（用内置兜底）: %v", perr)
		}
	}
}
