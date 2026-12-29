package server

// ---------- 治理工具（方案 v7：auto 监督环的执行面）----------
//
// 治理工具全部过确定性护栏（v7 §5 权限边界总表），护栏在引擎方法/本文件内，
// 工具层不做二次判断。注册进 orchestrationTools（默认绑 auto）；每次动作
// 走双留痕：llm_records（worker=governance，大屏/观测）+ 绑定会话播报。

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/sod"
	actool "github.com/Autumn-27/norma/tool"
)

// govRecord 治理动作三留痕：llm_records 观测行 + 绑定会话播报 + **哈希链审计**
// （M1，方案 v10 §6：治理动作是哈希链本该覆盖的内容——此前只落一张会随任务
// 删除/归档连带删除的观测表，审计链里没有治理动作的任何痕迹）。
func (s *Server) govRecord(taskID, action, summary string) {
	if s.m == nil || s.m.pg == nil {
		return
	}
	body, _ := json.Marshal(map[string]any{"action": action, "summary": summary})
	if err := s.m.pg.InsertLLMRecord(&db.LLMRecord{
		Worker: "governance", Model: "auto-supervisor", Status: "ok",
		RawResponse: string(body),
	}); err != nil {
		log.Printf("[governance] 留痕失败（忽略）: %v", err)
	}
	// M1 双写：进 audit_events 哈希链（source=governance-tool；观测表可删，链不可删）。
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor:    "auto-supervisor",
		ToolName: "governance",
		Action:   "governance." + action,
		Reason:   summary,
		Payload:  body,
		Source:   "governance-tool",
	}); err != nil {
		log.Printf("[governance] 审计链写入失败（忽略）: %v", err)
	}
	numeric, err := parseTaskID(taskID)
	if err != nil {
		return
	}
	if sess, serr := s.m.pg.SessionByTask(numeric); serr == nil && sess != nil {
		s.say(sess.ID, numeric, "system", "system", "【治理】"+summary)
	}
}

// governanceTools 是 v7 的 8 个治理工具（orchestrationTools 追加注册）。
func (s *Server) governanceTools() []actool.CoreTool {
	return []actool.CoreTool{
		s.toolSodAdjustCap(),
		s.toolIntentExtend(),
		s.toolIntentStop(),
		s.toolTaskDrain(),
		s.toolTaskConclude(),
		s.toolSessionClose(),
		s.toolRerunBlocked(),
	}
}

// toolSodAdjustCap 调整某类每任务配额（clamp [0,500]；locked 拒绝）。
func (s *Server) toolSodAdjustCap() actool.CoreTool {
	return wrTool("sod_adjust_cap", "收紧某非锁定拦截种类的每任务配额(cap)。仅允许下调（1..500）；锁定基线类与放宽配额需操作者人工通道。",
		objSchema(map[string]any{
			"category": strParam("种类名（如 出网新主机/目录外写）"),
			"cap":      map[string]any{"type": "integer", "description": "新配额（1..500，仅允许小于当前值；0=不限禁用）"},
			"reason":   strParam("调整理由（必填，进审计与群播报）"),
		}, "category", "cap", "reason"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				Category string `json:"category"`
				Cap      int    `json:"cap"`
				Reason   string `json:"reason"`
			}
			_ = json.Unmarshal(in, &a)
			a.Category = trimGov(a.Category)
			if a.Category == "" {
				return actool.Errorf("category 必填"), nil
			}
			pg := s.m.pg
			rows, err := pg.ListSodCategories()
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			var target *db.SodCategoryRow
			for i := range rows {
				if rows[i].Name == a.Category {
					target = &rows[i]
					break
				}
			}
			if target == nil {
				return actool.Errorf("种类不存在: " + a.Category), nil
			}
			if target.Locked {
				return actool.Errorf("种类「" + target.Name + "」是锁定基线，不可调整"), nil
			}
			// P2-7：模型不得把配额放宽为 0（不限）或上调，reason 必填；
			// 放宽仅走带操作者身份的人工配置面。
			if strings.TrimSpace(a.Reason) == "" {
				return actool.Errorf("调整 sod cap 必须写明 reason"), nil
			}
			if a.Cap <= 0 || a.Cap >= target.CapPerTask {
				return actool.Errorf(fmt.Sprintf("sod cap 仅允许收紧到 1..%d（0=不限/放宽需操作者人工批准）", target.CapPerTask-1)), nil
			}
			newCap := governanceCapClamp(a.Cap)
			if newCap <= 0 || newCap >= target.CapPerTask {
				return actool.Errorf("clamp 后 cap 仍不满足收紧要求"), nil
			}
			if _, err := pg.UpdateSodCategory(target.ID, target.Action, newCap, target.Fallback, nil, nil, nil); err != nil {
				return actool.Errorf(err.Error()), nil
			}
			summary := fmt.Sprintf("cap 调整：%s %d→%d（%s）", target.Name, target.CapPerTask, newCap, trimGov(a.Reason))
			s.govRecord("", "sod_adjust_cap", summary)
			return actool.Text(summary), nil
		})
}

// toolIntentExtend 给正要出成果的意图追加预算（上限 5 次，第 6 次转人工）。
func (s *Server) toolIntentExtend() actool.CoreTool {
	return wrTool("intent_extend", "给正在产出、即将被预算掐断的意图追加预算（软着陆延期，最多 5 次）。用于监督环：意图仍有价值时避免成果被截断。",
		objSchema(map[string]any{
			"task_id":   strParam("任务 id"),
			"intent_id": map[string]any{"type": "integer", "description": "意图 id"},
		}, "task_id", "intent_id"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID   string `json:"task_id"`
				IntentID int64  `json:"intent_id"`
			}
			_ = json.Unmarshal(in, &a)
			ok, msg := s.engine.ExtendIntent(a.TaskID, a.IntentID)
			if !ok {
				return actool.Errorf(msg), nil
			}
			s.govRecord(a.TaskID, "intent_extend", msg)
			return actool.Text(msg), nil
		})
}

// toolIntentStop 停掉跑偏的意图。
func (s *Server) toolIntentStop() actool.CoreTool {
	return wrTool("intent_stop", "停止一个跑偏/无前景的意图（转 exhausted 带理由）。用于监督环：方向明显走死时止损。",
		objSchema(map[string]any{
			"task_id":   strParam("任务 id"),
			"intent_id": map[string]any{"type": "integer", "description": "意图 id"},
			"reason":    strParam("停止理由（进审计）"),
		}, "task_id", "intent_id", "reason"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID   string `json:"task_id"`
				IntentID int64  `json:"intent_id"`
				Reason   string `json:"reason"`
			}
			_ = json.Unmarshal(in, &a)
			if trimGov(a.Reason) == "" {
				return actool.Errorf("reason 必填（审计要求）"), nil
			}
			ok, msg := s.engine.StopIntent(a.TaskID, a.IntentID, a.Reason)
			if !ok {
				return actool.Errorf(msg), nil
			}
			s.govRecord(a.TaskID, "intent_stop", msg)
			return actool.Text(msg), nil
		})
}

// toolTaskDrain 软截止（可逆）。
func (s *Server) toolTaskDrain() actool.CoreTool {
	return wrTool("task_drain", "任务软截止（可逆，drain=false 恢复派发）：规划面停派新意图（不再产生新意图），已派发未认领的工作照旧被 worker 认领自然收尾——收尾完成的判据是意图清零，不是「只剩 running」。用于监督环：目标接近达成时优雅收口。⚠️ 需要完全冻结（含已派发工作）请改用暂停；判定收口前先看 open 意图数（open>0 = 还有已派发工作没做完，不代表交付物已齐）。",
		objSchema(map[string]any{
			"task_id": strParam("任务 id"),
			"drain":   map[string]any{"type": "boolean", "description": "true=进入软截止；false=恢复派发"},
			"reason":  strParam("理由"),
		}, "task_id", "drain"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID string `json:"task_id"`
				Drain  *bool  `json:"drain"`
				Reason string `json:"reason"`
			}
			_ = json.Unmarshal(in, &a)
			if a.Drain == nil {
				return actool.Errorf("drain 必填"), nil
			}
			s.engine.Drain(a.TaskID, *a.Drain)
			verb := "进入软截止"
			if !*a.Drain {
				verb = "恢复派发"
			}
			summary := verb + "（" + trimGov(a.Reason) + "）"
			// B2（0.15.42，v0.15.11 交接实锤）：软截止活动只有一句「进入软截止」
			// 没写为什么——用户无从下手。drain=true 时把最近闸门拒绝摘要并进
			// 审计与活动流（诱因留痕）。
			if *a.Drain {
				if causes := s.recentGateDenySummary(a.TaskID); causes != "" {
					summary = verb + "（" + trimGov(a.Reason) + "）· 诱因：最近闸门拒绝 " + causes
				}
			}
			s.govRecord(a.TaskID, "task_drain", summary)
			return actool.Text("task " + verb + ": " + a.TaskID), nil
		})
}

// recentGateDenySummary 汇总任务最近的闸门拒绝（SoD 账本 verdict=deny 的
// reason_code 计数，看最近 50 条，展示最多 4 类）——软截止活动的「诱因」
// 留痕（0.15.42 B2）。查询失败/无拒绝时返回空串（不阻塞 drain 主路径）。
func (s *Server) recentGateDenySummary(taskID string) string {
	if s.m == nil || s.m.pg == nil {
		return ""
	}
	numeric, err := parseTaskID(taskID)
	if err != nil {
		return ""
	}
	decisions, err := s.m.pg.ListSoDDecisions(numeric, 50)
	if err != nil {
		return ""
	}
	counts := map[string]int{}
	for _, d := range decisions {
		if d.Verdict == "deny" {
			counts[d.ReasonCode]++
		}
	}
	if len(counts) == 0 {
		return ""
	}
	type denyCount struct {
		code string
		n    int
	}
	list := make([]denyCount, 0, len(counts))
	for c, n := range counts {
		list = append(list, denyCount{c, n})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].n != list[j].n {
			return list[i].n > list[j].n
		}
		return list[i].code < list[j].code
	})
	parts := make([]string, 0, 4)
	for i, it := range list {
		if i == 4 {
			break
		}
		parts = append(parts, fmt.Sprintf("%s×%d", it.code, it.n))
	}
	return strings.Join(parts, "、")
}

// toolTaskConclude 双签收尾。
func (s *Server) toolTaskConclude() actool.CoreTool {
	return wrTool("task_conclude", "收尾任务（判 done）。双签：门5 无未闭合 open goal + 三门满足（无 running/open 意图 + 有产出）时直接收；不满足则返回需人工确认（可发起人工 ask）。open goal 是人工/规划立的收口条件，未闭合时不要试图绕过。",
		objSchema(map[string]any{
			"task_id": strParam("任务 id"),
			"summary": strParam("收尾结论（进审计与播报）"),
			"ask_human": map[string]any{
				"type":        "boolean",
				"description": "三门未满足时是否发起人工确认（true=发 ask 等人批；false=仅返回失败原因）",
			},
		}, "task_id", "summary"),
		func(ctx context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID   string `json:"task_id"`
				Summary  string `json:"summary"`
				AskHuman bool   `json:"ask_human"`
			}
			_ = json.Unmarshal(in, &a)
			ok, msg := s.engine.ConcludeTask(a.TaskID, a.Summary)
			if ok {
				s.govRecord(a.TaskID, "task_conclude", msg)
				return actool.Text(msg), nil
			}
			if a.AskHuman {
				approved, _, err := s.elevateAsk(ctx, sod.AskRequest{
					TaskID:         parseTaskIDSafe(a.TaskID),
					ToolName:       "task_conclude",
					Reason:         "监督者请求收尾任务但三门未满足：" + msg,
					PayloadPreview: trimGov(a.Summary),
				})
				if err == nil && approved {
					ok2, msg2 := s.engine.ConcludeTask(a.TaskID, a.Summary)
					if ok2 {
						s.govRecord(a.TaskID, "task_conclude", msg2+"（人工批准）")
						return actool.Text(msg2 + "（人工批准）"), nil
					}
					return actool.Errorf(msg2), nil
				}
				return actool.Errorf(msg + "；人工确认未通过"), nil
			}
			return actool.Errorf(msg), nil
		})
}

// toolSessionClose 结束会话（静音唤醒 + 归档标记）。
func (s *Server) toolSessionClose() actool.CoreTool {
	return wrTool("session_close", "结束一个会话：静音后续 agent 唤醒并归档标记（消息保留可查）。用于监督环：目标完成的群聊/总控会话收口。",
		objSchema(map[string]any{
			"session_id": strParam("会话 id"),
			"summary":    strParam("结束说明"),
		}, "session_id", "summary"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				SessionID string `json:"session_id"`
				Summary   string `json:"summary"`
			}
			_ = json.Unmarshal(in, &a)
			ok, msg := s.closeSessionGovernance(a.SessionID, a.Summary)
			if !ok {
				return actool.Errorf(msg), nil
			}
			return actool.Text(msg), nil
		})
}

// toolRerunBlocked 解堵（现有 API 语义工具化）。
func (s *Server) toolRerunBlocked() actool.CoreTool {
	return wrTool("rerun_blocked", "重跑某任务全部 blocked 意图（解堵）。用于监督环：卡点清除后恢复推进。",
		objSchema(map[string]any{"task_id": strParam("任务 id")}, "task_id"),
		func(_ context.Context, in json.RawMessage) (actool.Result, error) {
			var a struct {
				TaskID string `json:"task_id"`
			}
			_ = json.Unmarshal(in, &a)
			n, err := s.rerunBlockedIntents(a.TaskID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			msg := fmt.Sprintf("已重开 %d 个 blocked 意图", n)
			s.govRecord(a.TaskID, "rerun_blocked", msg)
			return actool.Text(msg), nil
		})
}

// ---------- 会话归档（v7 session_close 的存储面）----------

// closeSessionGovernance 归档会话：archived_at 标记 + 唤醒静音 + 收尾播报。
func (s *Server) closeSessionGovernance(sessionID, summary string) (bool, string) {
	if s.m == nil || s.m.pg == nil {
		return false, "管理器未装配"
	}
	sid, err := parseTaskID(sessionID)
	if err != nil || sid <= 0 {
		return false, "session_id 不合法"
	}
	if _, err := s.m.pg.Exec(`UPDATE sessions SET archived_at=NOW() WHERE id=$1 AND archived_at IS NULL`, sid); err != nil {
		return false, err.Error()
	}
	msg := "【会话收口】" + trimGov(summary)
	s.say(sid, 0, "system", "system", msg)
	s.govRecord("", "session_close", fmt.Sprintf("session %d 归档：%s", sid, trimGov(summary)))
	return true, "会话已归档: " + sessionID
}

// rerunBlockedIntents 是 rerun-blocked API 的内部复用（工具与 HTTP 共用）。
func (s *Server) rerunBlockedIntents(taskID string) (int, error) {
	t, ok := s.m.Task(taskID)
	if !ok || t == nil || t.Store == nil {
		return 0, fmt.Errorf("task 不存在")
	}
	ids, err := t.Store.BlockedIntentIDs()
	if err != nil {
		return 0, err
	}
	n := 0
	for _, id := range ids {
		if err := transitionIntentState(t.Store, id, "blocked", "open"); err == nil {
			n++
		}
	}
	return n, nil
}

// trimGov 小工具（parseTaskID 用 task_llm.go 的现成实现）。
func trimGov(s string) string {
	return strings.TrimSpace(s)
}

// governanceCapClamp 是 cap 调整的硬边界（v7 §5：clamp [0,500]）。
func governanceCapClamp(cap int) int {
	if cap < 0 {
		return 0
	}
	if cap > 500 {
		return 500
	}
	return cap
}

// parseTaskIDSafe 宽松解析（失败=0，调用方按 0 处理）。
func parseTaskIDSafe(s string) int64 {
	n, _ := parseTaskID(s)
	return n
}
