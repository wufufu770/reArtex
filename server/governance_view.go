package server

// 治理/审计聚合视图（方案 v10 §9 E1-6 / E1-8）——此前系统审计事件散在会话流与
// thinking 里、audit_events 全仓没有明细页、生效 hook 链不可见。本文件只读聚合，
// 不新开写面。

import (
	"log"
	"net/http"
	"strconv"

	"github.com/Autumn-27/artex/db"
)

// taskGovernance 是任务详情「治理」tab 的聚合载荷。
type taskGovernance struct {
	TaskID       string           `json:"task_id"`
	Decisions    []map[string]any `json:"decisions"`     // 本任务 sod_decisions（近 100 条，倒序）
	Overrides    []map[string]any `json:"overrides"`     // 本任务人工改判凭据
	SystemEvents []map[string]any `json:"system_events"` // B6 升级/LLM 故障转移等系统事件（近 100 条）
}

// taskGovernance GET /api/tasks/{id}/governance
func (s *Server) taskGovernance(w http.ResponseWriter, r *http.Request) {
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad task id")
		return
	}
	tid := strconv.FormatInt(id, 10)
	pg := s.pg(w)
	if pg == nil {
		return
	}
	out := taskGovernance{TaskID: tid}

	decRows, err := pg.Query(`
SELECT id, to_char(created_at,'HH24:MI:SS'), COALESCE(source_agent,''), tool_name, verdict,
       COALESCE(reason_code,''), COALESCE(left(anomaly_reason,160),''),
       COALESCE(checks->>'manual_override',''), COALESCE(checks->>'category','')
FROM sod_decisions WHERE task_id=$1 ORDER BY id DESC LIMIT 100`, id)
	// GOV-VIEW-ERR-1：SoD 裁决/人工改判/系统事件是治理凭据，读取失败不得
	// 渲染成「暂无裁决 / 无改判」，与同文件 auditEvents 的 500 口径一致。
	if err != nil {
		writeErr(w, 500, "读取 SoD 裁决失败: "+err.Error())
		return
	}
	defer decRows.Close()
	for decRows.Next() {
		var rid int64
		var ts, agent, tool, verdict, reason, note, overridden, category string
		if err := decRows.Scan(&rid, &ts, &agent, &tool, &verdict, &reason, &note, &overridden, &category); err != nil {
			writeErr(w, 500, "扫描 SoD 裁决失败: "+err.Error())
			return
		}
		out.Decisions = append(out.Decisions, map[string]any{
			"id": rid, "ts": ts, "agent": agent, "tool": tool, "verdict": verdict,
			"reason_code": reason, "note": note, "overridden": overridden, "category": category,
		})
	}
	if err := decRows.Err(); err != nil {
		writeErr(w, 500, "遍历 SoD 裁决失败: "+err.Error())
		return
	}

	ovs, oerr := pg.ListSodManualOverrides(id, 100)
	if oerr != nil {
		writeErr(w, 500, "读取人工改判失败: "+oerr.Error())
		return
	}
	for _, o := range ovs {
		out.Overrides = append(out.Overrides, map[string]any{
			"id": o.ID, "tool": o.ToolKey, "scope": o.Scope, "reason": o.Reason,
			"created_by": o.CreatedBy, "payload_digest": o.PayloadDigest,
		})
	}

	if t, exists := s.m.Task(tid); exists && t != nil && t.Store != nil {
		actRows, aerr := pg.Query(`
SELECT to_char(created_at,'HH24:MI:SS'), worker, kind, COALESCE(left(summary,200),'')
FROM activity
WHERE exploration_id=$1 AND (worker='system' OR kind IN ('llm_switch','llm_failover','llm_paused'))
ORDER BY id DESC LIMIT 100`, t.ExpID)
		if aerr != nil {
			writeErr(w, 500, "读取系统事件失败: "+aerr.Error())
			return
		}
		defer actRows.Close()
		for actRows.Next() {
			var ts, worker, kind, summary string
			if err := actRows.Scan(&ts, &worker, &kind, &summary); err != nil {
				writeErr(w, 500, "扫描系统事件失败: "+err.Error())
				return
			}
			out.SystemEvents = append(out.SystemEvents, map[string]any{
				"ts": ts, "worker": worker, "kind": kind, "summary": summary,
			})
		}
		if err := actRows.Err(); err != nil {
			writeErr(w, 500, "遍历系统事件失败: "+err.Error())
			return
		}
	}

	if out.Decisions == nil {
		out.Decisions = []map[string]any{}
	}
	if out.Overrides == nil {
		out.Overrides = []map[string]any{}
	}
	if out.SystemEvents == nil {
		out.SystemEvents = []map[string]any{}
	}
	// M2/M4（方案 v10 §6 二期）：唤醒计次 + intent 观测计数随治理视图一并返回。
	resp := map[string]any{
		"task_id": out.TaskID, "decisions": out.Decisions, "overrides": out.Overrides,
		"system_events": out.SystemEvents,
	}
	if t, exists := s.m.Task(tid); exists && t != nil {
		if v, ok := s.engine.wakeStat.Load(t.ID); ok {
			resp["wake_stats"] = v.(*wakeCounter).snapshot()
		}
		resp["intent_counts"] = taskIntentCounts(pg, id)
	}
	// F 线（方案 v10 §12+§16 批次 F4/F5）：空缺账本与矛盾台账随治理视图暴露
	// （只读聚合，不新开写面；gap 的专属 UI 页随后批）。查询失败置空数组，
	// 不让增值面拖垮整个治理载荷。
	if gaps, gerr := pg.ListOpenGaps(id); gerr == nil {
		resp["gaps"] = gaps
	} else {
		log.Printf("[governance] task %s 列空缺失败: %v", tid, gerr)
		resp["gaps"] = []db.Gap{}
	}
	if ctrs, cerr := pg.ListRecentContradictions(id, 20); cerr == nil {
		resp["contradictions"] = ctrs
	} else {
		log.Printf("[governance] task %s 列矛盾失败: %v", tid, cerr)
		resp["contradictions"] = []db.Contradiction{}
	}
	writeJSON(w, 200, resp)
}

// auditEvents GET /api/audit/events?page=&size= —— audit_events 明细分页（只读）。
func (s *Server) auditEvents(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 200 {
		size = 50
	}
	var total int
	// AUDIT-TOTAL-ERR-1：total 读失败不得返回 0（会让审计链页算出 lastPage=1、
	// 禁用「下一页」），与同函数明细查询的 500 口径一致。
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events`).Scan(&total); err != nil {
		writeErr(w, 500, "统计审计事件失败: "+err.Error())
		return
	}
	rows, err := pg.Query(`
SELECT id, seq, actor, tool_name, action, COALESCE(reason,''), COALESCE(left(payload,240),''),
       digest, prev_digest, to_char(created_at,'MM-DD HH24:MI:SS')
FROM audit_events ORDER BY seq DESC LIMIT $1 OFFSET $2`, size, (page-1)*size)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer rows.Close()
	items := []map[string]any{}
	for rows.Next() {
		var id, seq int64
		var actor, tool, action, reason, payload, digest, prev, ts string
		if err := rows.Scan(&id, &seq, &actor, &tool, &action, &reason, &payload, &digest, &prev, &ts); err != nil {
			writeErr(w, 500, "扫描审计事件失败: "+err.Error())
			return
		}
		items = append(items, map[string]any{
			"id": id, "seq": seq, "actor": actor, "tool": tool, "action": action,
			"reason": reason, "payload": payload, "digest": digest, "prev_digest": prev, "ts": ts,
		})
	}
	if err := rows.Err(); err != nil {
		writeErr(w, 500, "遍历审计事件失败: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"items": items, "total": total, "page": page, "size": size})
}

// hookChain GET /api/sod/hookchain —— 生效 hook 链的只读描述（E1-8：看得见才能改）。
// 可热改面（种类/拦截规则/信任规则/提示词）指向既有配置端点；代码常量（基线/tier）
// 只读展示并写明理由——安全纪律不进热改面（v4.1 已批）。
//
// E1-8 实况化：种类表不再靠描述文字——categories 从 sod_categories 表实读（每行的
// 动作/cap/启停/锁定一目了然）；跳转端点指到编辑器真实所在页（/system/intercept）。
func (s *Server) hookChain(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{
		"editable": []map[string]string{
			{"name": "拦截种类（动作/每任务 cap）", "endpoint": "/system/intercept", "note": "sod_categories：hard_deny/ask/auditor/pass 与 cap，改后即时生效（种类表在拦截页同层）"},
			{"name": "拦截规则（allow/ask/deny）", "endpoint": "/system/intercept", "note": "intercept_rules：工具级规则与超时动作"},
			{"name": "信任规则（allow 沉淀）", "endpoint": "/system/intercept", "note": "[信任] 前缀 allow 规则；Tier3 与基线特征不可沉淀"},
			{"name": "agent 提示词（含收尾词）", "endpoint": "/system/agents", "note": "agent_prompts：DB 化热改，改后下轮生效"},
			{"name": "裁决 cap 调整", "endpoint": "治理工具 sod_adjust_cap", "note": "监督者/人工可改单一种类 cap"},
		},
		"readonly": []map[string]string{
			{"name": "锁定基线", "reason": "删除/破坏/平台凭据/平台自身配置——安全地板，任何机制不可豁免（v4.1 §10-F1 代码常量）"},
			{"name": "Tier 分级清单", "reason": "Tier1 只读白名单 / Tier2 结构化写 / Tier3 出网·扩权·状态迁移·宿主文件——fail-closed 纪律，热改=污染底层；范围内出网降标 Tier2·egress_in_scope 见 E1-4"},
			{"name": "SoD 链五检查", "reason": "规整→基线→范围→种类→auditor，每次调用全跑；缓存只存规整结果不存裁决"},
		},
	}
	// E1-8：种类表实读（best-effort——读不出时面板仍有热改面与只读面，不整体 500）。
	if pg := s.pg(w); pg != nil {
		if cats, err := pg.ListSodCategories(); err == nil {
			rows := make([]map[string]any, 0, len(cats))
			for _, c := range cats {
				rows = append(rows, map[string]any{
					"name": c.Name, "action": c.Action, "cap_per_task": c.CapPerTask,
					"enabled": c.Enabled, "locked": c.Locked, "priority": c.Priority,
					"reason": c.Reason,
				})
			}
			out["categories"] = rows
		}
	}
	writeJSON(w, 200, out)
}
