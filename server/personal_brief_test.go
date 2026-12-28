package server

// PA-DUET-2 / PA-DUET-6 定向单测：
//   - BuildDailyBrief 纯确定性（六桶证据/深链、priority_policy 三种排序、
//     重复构建一致、SQL 失败上抛不伪 0、零 llm_usage 写入）；
//   - GET/PUT /api/personal/controls（三键、非法 400、PUT 审计）；
//   - Scheduler.step() 内联每日 Brief（同日重复 tick 恰 1 条、暂停 0 事件、
//     预算 >=100% 联动暂停、恢复不补发历史窗口）。

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// personalBriefTestDB 直连 TestMain 派生的隔离库并应用本卡最小 schema：
// 不经 NewManager 的全量启动序列（避免并行单元的启动期 schema 抖动让本卡用例
// 静默 skip），也不起任何后台 goroutine——调度器由用例显式驱动，零竞态。
func personalBriefTestDB(t *testing.T) (*Server, *db.DB, *Scheduler) {
	t.Helper()
	// db.DSN() 优先取启动期缓存（其他用例可能已 os.Unsetenv ARTEX_PG_DSN）。
	dsn, _, dsnErr := db.DSN()
	if dsnErr != nil || dsn == "" {
		dsn = os.Getenv("ARTEX_PG_DSN")
	}
	if dsn == "" {
		t.Skip("ARTEX_PG_DSN 未设置")
	}
	core, err := os.ReadFile("../db/schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	// 并行子会话各自 TestMain 会重建同名派生库；短重试避开 DROP DATABASE 竞态。
	var (
		raw *sql.DB
		pg  *db.DB
	)
	for attempt := 0; attempt < 6; attempt++ {
		raw, err = sql.Open("pgx", dsn)
		if err != nil {
			t.Fatal(err)
		}
		initErr := raw.Ping()
		if initErr == nil {
			if _, initErr = raw.Exec(string(core)); initErr == nil {
				pg = &db.DB{DB: raw}
				for _, ensure := range []func() error{
					pg.EnsurePersonalSchema,
					pg.EnsureLLMUsageTable,
					pg.EnsureMetricsSchema,
					pg.EnsureTokenBudgetSchema,
				} {
					if initErr = ensure(); initErr != nil {
						break
					}
				}
			}
		}
		if initErr == nil {
			break
		}
		_ = raw.Close()
		if attempt == 5 {
			t.Skipf("postgres unavailable: %v", initErr)
		}
		time.Sleep(2 * time.Second)
	}
	t.Cleanup(func() { _ = raw.Close() })
	if _, err := raw.Exec(`
CREATE TABLE IF NOT EXISTS kb_drafts (
    id BIGSERIAL PRIMARY KEY,
    kind TEXT NOT NULL DEFAULT 'strategy' CHECK (kind IN ('strategy','variant')),
    payload JSONB NOT NULL DEFAULT '{}',
    state TEXT NOT NULL DEFAULT 'draft' CHECK (state IN ('draft','approved','rejected')),
    reviewed_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    reviewed_at TIMESTAMPTZ
);
CREATE TABLE IF NOT EXISTS task_escalation_proposals (
    id BIGSERIAL PRIMARY KEY,
    session_id BIGINT,
    agent_key TEXT NOT NULL DEFAULT '',
    task_ref TEXT,
    title TEXT NOT NULL,
    goal TEXT NOT NULL,
    rationale TEXT NOT NULL DEFAULT '',
    payload JSONB NOT NULL DEFAULT '{}'::jsonb,
    status TEXT NOT NULL DEFAULT 'pending'
             CHECK (status IN ('pending','approved','rejected','converted')),
    proposed_by TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_at TIMESTAMPTZ,
    task_id TEXT
);`); err != nil {
		t.Fatalf("应用草稿/提议 schema 失败: %v", err)
	}
	s := &Server{m: &Manager{pg: pg}}
	return s, pg, &Scheduler{s: s, pg: pg, now: time.Now}
}

// personalControlsDo 将请求打进 registerPersonalControlsRoutes 的临时 mux。
func personalControlsDo(t *testing.T, s *Server, method, path string, body any) (int, map[string]any) {
	t.Helper()
	mux := http.NewServeMux()
	s.registerPersonalControlsRoutes(mux)
	var reader *bytes.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(method, path, reader))
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("响应不是 JSON: %d %s", rec.Code, rec.Body.String())
		}
	}
	return rec.Code, out
}

// personalBriefSaveState 保存并恢复本用例触碰的 settings / 偏好 / 水位，避免污染共享派生库。
func personalBriefSaveState(t *testing.T, pg *db.DB) {
	t.Helper()
	keys := []string{
		settingProactivePaused, settingBriefEnabled, settingCheckinIntervalHours,
		settingFindingReviewSLA, settingProjectIdleDays,
	}
	type saved struct {
		key string
		val string
		had bool
	}
	settings := make([]saved, 0, len(keys))
	for _, k := range keys {
		v, ok, err := pg.GetSetting(k)
		if err != nil {
			t.Fatal(err)
		}
		settings = append(settings, saved{key: k, val: v, had: ok})
	}
	day, err := pg.GetSchedState(schedStateDailyBriefDay)
	if err != nil {
		t.Fatal(err)
	}
	var policy string
	var hadPolicy bool
	if err := pg.QueryRow(`SELECT pref_value FROM preferences
		WHERE scope='owner' AND scope_ref=0 AND pref_key='priority_policy'`).Scan(&policy); err == nil {
		hadPolicy = true
	} else if err != sql.ErrNoRows {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, s := range settings {
			if s.had {
				_ = pg.SetSetting(s.key, s.val)
			} else {
				_, _ = pg.Exec(`DELETE FROM settings WHERE key=$1`, s.key)
			}
		}
		if day != "" {
			_ = pg.SetSchedState(schedStateDailyBriefDay, day)
		} else {
			_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, schedStateDailyBriefDay)
		}
		if hadPolicy {
			_ = pg.SetPreference("owner", 0, "priority_policy", policy)
		} else {
			_, _ = pg.Exec(`DELETE FROM preferences WHERE scope='owner' AND scope_ref=0 AND pref_key='priority_policy'`)
		}
		_, _ = pg.Exec(`DELETE FROM events WHERE event_type=$1`, briefEventType)
		_, _ = pg.Exec(`DELETE FROM token_budgets WHERE created_by='pa_duet_test'`)
		_, _ = pg.Exec(`DELETE FROM llm_usage WHERE worker='pa_duet_budget_test'`)
		// audit_events 为 append-only HMAC 哈希链，测试清理禁止 DELETE（会打断全链校验）；断言按本用例最新 seq/唯一标记定位。
	})
}

// personalBriefFixture 建齐六桶事实，返回证据 ID。
type personalBriefFixture struct {
	projID, idleProjID, taskID, delegID, findingID, interceptID, proposalID, draftID int64
}

func personalBriefFixtureData(t *testing.T, pg *db.DB) personalBriefFixture {
	t.Helper()
	f := personalBriefFixture{}
	f.projID = personalFixtureProject(t, pg, "PA-DUET-2 主项目")
	task := personalFixtureTask(t, pg, "PA-DUET-2 逾期任务")
	f.taskID = task.ID
	t.Cleanup(func() { _ = pg.DeleteTask(f.taskID) })
	var err error
	f.delegID, err = pg.CreateDelegation(&f.projID, &task.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := TransitionDelegation(pg, f.delegID, "blocked", "等人工审批"); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE tasks SET deadline_at = now() - interval '2 hours' WHERE id=$1`, task.ID); err != nil {
		t.Fatal(err)
	}
	f.findingID, err = pg.AddFinding(task.ID, 0, "rce", "PA-DUET-2 超 SLA 发现", "critical", "拿下域控", "证据", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE findings SET created_at = now() - interval '30 hours' WHERE id=$1`, f.findingID); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(`INSERT INTO intercept_pending(task_id, agent_name, tool_name, reason, status)
		VALUES ($1,'worker','pa_duet_test_tool','等待 Owner 放行','pending') RETURNING id`,
		strconv.FormatInt(task.ID, 10)).Scan(&f.interceptID); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(`INSERT INTO task_escalation_proposals(title, goal, proposed_by, status)
		VALUES ('PA-DUET-2 升级提议','拆独立任务','pa_duet_test','pending') RETURNING id`).Scan(&f.proposalID); err != nil {
		t.Fatal(err)
	}
	f.idleProjID = personalFixtureProject(t, pg, "PA-DUET-2 闲置项目")
	if _, err := pg.Exec(`UPDATE personal_projects SET updated_at = now() - interval '9 days' WHERE id=$1`, f.idleProjID); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(`INSERT INTO kb_drafts(kind, payload, state)
		VALUES ('strategy', '{"title":"PA-DUET-2 待审打法","source":"pa_duet_test"}', 'draft') RETURNING id`).Scan(&f.draftID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM events WHERE project_id IN ($1,$2) OR task_id=$3`, f.projID, f.idleProjID, f.taskID)
		_, _ = pg.Exec(`DELETE FROM notification_events WHERE kind IN ('task_blocked','finding_pending_review','project_idle')`)
		_, _ = pg.Exec(`DELETE FROM delegations WHERE id=$1`, f.delegID)
		_, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, f.findingID)
		_, _ = pg.Exec(`DELETE FROM intercept_pending WHERE id=$1`, f.interceptID)
		_, _ = pg.Exec(`DELETE FROM task_escalation_proposals WHERE id=$1`, f.proposalID)
		_, _ = pg.Exec(`DELETE FROM kb_drafts WHERE id=$1`, f.draftID)
		_, _ = pg.Exec(`DELETE FROM personal_projects WHERE id IN ($1,$2)`, f.projID, f.idleProjID)
	})
	return f
}

func personalBriefBucketOrder(items []DailyBriefItem) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, it.Bucket)
	}
	return out
}

func TestDailyBriefBuildDeterministic(t *testing.T) {
	_, pg, _ := personalBriefTestDB(t)
	personalBriefSaveState(t, pg)
	f := personalBriefFixtureData(t, pg)

	b1, err := BuildDailyBrief(pg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	b2, err := BuildDailyBrief(pg, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	a1, _ := json.Marshal(b1.Items)
	a2, _ := json.Marshal(b2.Items)
	if string(a1) != string(a2) {
		t.Fatalf("同事实集重复构建应完全一致:\n%s\n%s", a1, a2)
	}
	if b1.Policy != briefPolicyDefault {
		t.Fatalf("缺省策略应为 %s，实际 %s", briefPolicyDefault, b1.Policy)
	}
	// 桶序单调性（派生库可能有其他存量事实，故只断言桶秩不回退 + 本夹具证据相对顺序）。
	rank := map[string]int{}
	for i, b := range briefBucketOrderByPolicy[briefPolicyDefault] {
		rank[b] = i
	}
	for _, section := range [][]DailyBriefItem{
		b1.Items, b1.Sections.NeedsDecision, b1.Sections.Waitable, b1.Sections.DraftsPendingReview,
	} {
		prev := -1
		for _, it := range section {
			if it.Section != briefBucketSection[it.Bucket] {
				t.Fatalf("条目分段不符: %+v", it)
			}
			if rank[it.Bucket] < prev {
				t.Fatalf("deadline_first 桶序回退: %v", personalBriefBucketOrder(section))
			}
			prev = rank[it.Bucket]
		}
	}
	find := func(match func(DailyBriefItem) bool) DailyBriefItem {
		t.Helper()
		for _, it := range b1.Items {
			if match(it) {
				if it.DeepLink == "" {
					t.Fatalf("条目缺深链: %+v", it)
				}
				return it
			}
		}
		t.Fatalf("未在 Brief 中找到夹具证据")
		return DailyBriefItem{}
	}
	deadlineItem := find(func(it DailyBriefItem) bool {
		return it.Bucket == briefBucketDeadline && derefOrZero(it.TaskID) == f.taskID
	})
	blockedItem := find(func(it DailyBriefItem) bool {
		return it.Bucket == briefBucketBlocked && derefOrZero(it.DelegationID) == f.delegID
	})
	findingItem := find(func(it DailyBriefItem) bool {
		return it.Bucket == briefBucketFinding && derefOrZero(it.FindingID) == f.findingID
	})
	interceptItem := find(func(it DailyBriefItem) bool {
		return it.Bucket == briefBucketDecision && strings.Contains(it.Title, "待确认审批 #"+strconv.FormatInt(f.interceptID, 10))
	})
	proposalItem := find(func(it DailyBriefItem) bool {
		return it.Bucket == briefBucketDecision && strings.Contains(it.Title, "待确认升级提议 #"+strconv.FormatInt(f.proposalID, 10))
	})
	idleItem := find(func(it DailyBriefItem) bool {
		return it.Bucket == briefBucketIdle && derefOrZero(it.ProjectID) == f.idleProjID
	})
	draftItem := find(func(it DailyBriefItem) bool {
		return it.Bucket == briefBucketDraft && strings.Contains(it.Title, "草稿待审 #"+strconv.FormatInt(f.draftID, 10))
	})
	if deadlineItem.DelegationID == nil || *deadlineItem.DelegationID != f.delegID ||
		deadlineItem.ProjectID == nil || *deadlineItem.ProjectID != f.projID ||
		deadlineItem.DeepLink != briefTaskLink(f.taskID) {
		t.Fatalf("deadline 证据/深链不符: %+v", deadlineItem)
	}
	if findingItem.DeepLink != briefFindingLink(f.findingID) {
		t.Fatalf("finding 深链不符: %+v", findingItem)
	}
	fixtureOrder := []DailyBriefItem{deadlineItem, blockedItem, findingItem, interceptItem, proposalItem, idleItem, draftItem}
	for i := 1; i < len(fixtureOrder); i++ {
		if fixtureOrder[i-1].Priority >= fixtureOrder[i].Priority {
			t.Fatalf("夹具证据相对排序不符: %+v", fixtureOrder)
		}
	}

	// priority_policy 三种枚举确定性置换桶序。
	for _, tc := range []struct {
		policy string
		first  string
	}{
		{"severity_first", briefBucketFinding},
		{"balanced", briefBucketBlocked},
		{"deadline_first", briefBucketDeadline},
	} {
		if err := pg.SetPreference("owner", 0, "priority_policy", tc.policy); err != nil {
			t.Fatal(err)
		}
		b, err := BuildDailyBrief(pg, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if b.Policy != tc.policy || len(b.Items) == 0 || b.Items[0].Bucket != tc.first {
			t.Fatalf("策略 %s 首桶应为 %s，实际 policy=%s order=%v", tc.policy, tc.first, b.Policy, personalBriefBucketOrder(b.Items))
		}
	}

	// 零 LLM 写入断言（本路径只查询事实表）。
	var llmRows int
	if err := pg.QueryRow(`SELECT count(*) FROM llm_usage WHERE worker IN ('reminder','daily_brief')`).Scan(&llmRows); err != nil || llmRows != 0 {
		t.Fatalf("每日 Brief 路径不得写 llm_usage: %d %v", llmRows, err)
	}
}

func TestDailyBriefSQLErrorFailsLoudly(t *testing.T) {
	raw, err := sql.Open("pgx", "postgres://127.0.0.1:1/none")
	if err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	closed := &db.DB{DB: raw}
	if _, err := BuildDailyBrief(closed, time.Now()); err == nil {
		t.Fatal("BuildDailyBrief 不得吞掉 SQL 失败伪 0")
	}
	s := &Server{m: &Manager{pg: closed}}
	code, body := personalControlsDo(t, s, http.MethodGet, "/api/personal/brief", nil)
	if code != 500 {
		t.Fatalf("GET /api/personal/brief SQL 失败应 500，实际 %d %v", code, body)
	}
}

func TestPersonalControlsPauseBudgetAndDedup(t *testing.T) {
	s, pg, sc := personalBriefTestDB(t)
	personalBriefSaveState(t, pg)
	f := personalBriefFixtureData(t, pg)
	// 清掉派生库可能残留的 Brief 水位/事件（其他用例的后台调度器可能已跑过一轮）。
	_, _ = pg.Exec(`DELETE FROM events WHERE event_type=$1`, briefEventType)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, schedStateDailyBriefDay)

	// ① 控制位缺省 + PUT 校验 + 审计。
	code, view := personalControlsDo(t, s, http.MethodGet, "/api/personal/controls", nil)
	if code != 200 || view["proactive_paused"] != false || view["brief_enabled"] != true ||
		int(view["checkin_interval_hours"].(float64)) != int(defaultCheckinIntervalHours) {
		t.Fatalf("控制位缺省不符: %d %v", code, view)
	}
	code, _ = personalControlsDo(t, s, http.MethodPut, "/api/personal/controls", map[string]any{"checkin_interval_hours": 0})
	if code != 400 {
		t.Fatalf("非法 check-in 间隔应 400，实际 %d", code)
	}
	code, _ = personalControlsDo(t, s, http.MethodPut, "/api/personal/controls", map[string]any{"unknown_key": true})
	if code != 400 {
		t.Fatalf("未知字段应 400，实际 %d", code)
	}
	code, body := personalControlsDo(t, s, http.MethodPut, "/api/personal/controls", map[string]any{
		"brief_enabled": true, "checkin_interval_hours": 12,
	})
	if code != 200 {
		t.Fatalf("PUT 控制位应 200，实际 %d %v", code, body)
	}
	var audits int
	if err := pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='personal_controls' AND action='controls_updated'`).Scan(&audits); err != nil || audits < 1 {
		t.Fatalf("PUT 控制位应落审计链: %d %v", audits, err)
	}

	// ② 同日重复 tick 恰 1 条 daily_brief（且走 step() 已调用的 dispatchPersonalReminders）。
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, briefEventType, 0, 0); n != 1 {
		t.Fatalf("同日首轮 tick 应恰落 1 条 daily_brief: %d", n)
	}
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, briefEventType, 0, 0); n != 1 {
		t.Fatalf("同日重复 tick 不得重复落 daily_brief: %d", n)
	}
	if n := countPersonalEvents(t, pg, "task_blocked", f.projID, f.taskID); n != 1 {
		t.Fatalf("阻塞委派应恰落 1 条提醒: %d", n)
	}

	// ③ 显式暂停：tick 产生 0 新 events / notification_events。
	code, body = personalControlsDo(t, s, http.MethodPut, "/api/personal/controls", map[string]any{"proactive_paused": true})
	if code != 200 {
		t.Fatalf("暂停 PUT 应 200: %d %v", code, body)
	}
	_, _ = pg.Exec(`DELETE FROM events WHERE event_type IN ($1,'task_blocked','finding_pending_review','project_idle')`, briefEventType)
	_, _ = pg.Exec(`DELETE FROM notification_events WHERE kind IN ('task_blocked','finding_pending_review','project_idle')`)
	var evBefore, notifBefore int
	_ = pg.QueryRow(`SELECT count(*) FROM events`).Scan(&evBefore)
	_ = pg.QueryRow(`SELECT count(*) FROM notification_events`).Scan(&notifBefore)
	sc.dispatchPersonalReminders()
	var evAfter, notifAfter int
	_ = pg.QueryRow(`SELECT count(*) FROM events`).Scan(&evAfter)
	_ = pg.QueryRow(`SELECT count(*) FROM notification_events`).Scan(&notifAfter)
	if evAfter != evBefore || notifAfter != notifBefore {
		t.Fatalf("暂停后 tick 不得产生新事件: events %d→%d, notifications %d→%d", evBefore, evAfter, notifBefore, notifAfter)
	}

	// ④ 恢复不补发历史窗口：把水位回拨到久远日期，tick 也只产当轮 1 条。
	code, body = personalControlsDo(t, s, http.MethodPut, "/api/personal/controls", map[string]any{"proactive_paused": false})
	if code != 200 {
		t.Fatalf("恢复 PUT 应 200: %d %v", code, body)
	}
	_ = pg.SetSchedState(schedStateDailyBriefDay, "2000-01-01")
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, briefEventType, 0, 0); n != 1 {
		t.Fatalf("恢复后只应补当轮 1 条 Brief（不补发历史窗口）: %d", n)
	}
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, briefEventType, 0, 0); n != 1 {
		t.Fatalf("恢复后同日重复 tick 仍应恰 1 条: %d", n)
	}

	// ⑤ 预算 >=100% 联动暂停晨报/check-in（只暂停主动面，不停止任务）。
	limit := int64(100)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeGlobal, Period: db.BudgetPeriodPerTask, TokenLimit: &limit, CreatedBy: "pa_duet_test",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`INSERT INTO llm_usage(worker, profile_name, input_tokens, output_tokens, task_id)
		VALUES ('pa_duet_budget_test','pa_duet_test',150,0,'')`); err != nil {
		t.Fatal(err)
	}
	code, view = personalControlsDo(t, s, http.MethodGet, "/api/personal/controls", nil)
	if code != 200 || view["budget_paused"] != true {
		t.Fatalf("预算达 100%% 应报告 budget_paused=true: %d %v", code, view)
	}
	_, _ = pg.Exec(`DELETE FROM events WHERE event_type IN ($1,'task_blocked','finding_pending_review','project_idle')`, briefEventType)
	_, _ = pg.Exec(`DELETE FROM notification_events WHERE kind IN ('task_blocked','finding_pending_review','project_idle')`)
	_ = pg.QueryRow(`SELECT count(*) FROM events`).Scan(&evBefore)
	_ = pg.QueryRow(`SELECT count(*) FROM notification_events`).Scan(&notifBefore)
	sc.dispatchPersonalReminders()
	_ = pg.QueryRow(`SELECT count(*) FROM events`).Scan(&evAfter)
	_ = pg.QueryRow(`SELECT count(*) FROM notification_events`).Scan(&notifAfter)
	if evAfter != evBefore || notifAfter != notifBefore {
		t.Fatalf("预算 >=100%% 时 tick 不得产生新事件: events %d→%d, notifications %d→%d", evBefore, evAfter, notifBefore, notifAfter)
	}
	// 取消预算联动后恢复投递。
	_, _ = pg.Exec(`DELETE FROM llm_usage WHERE worker='pa_duet_budget_test'`)
	if err := pg.DeleteTokenBudget(db.BudgetScopeGlobal, "", db.BudgetPeriodPerTask); err != nil {
		t.Fatal(err)
	}
	_ = pg.SetSchedState(schedStateDailyBriefDay, "2000-01-01")
	sc.dispatchPersonalReminders()
	if n := countPersonalEvents(t, pg, briefEventType, 0, 0); n != 1 {
		t.Fatalf("预算恢复后应产出 1 条 Brief: %d", n)
	}

	// ⑥ 零 llm_usage 写入（预算测试行用独立 worker 标记，不计入主动路径）。
	var llmRows int
	if err := pg.QueryRow(`SELECT count(*) FROM llm_usage WHERE worker IN ('reminder','daily_brief')`).Scan(&llmRows); err != nil || llmRows != 0 {
		t.Fatalf("主动面不得写 llm_usage: %d %v", llmRows, err)
	}
}

// TestDailyBriefCredentialRedaction 验 P1：tasks.name / findings.summary 中的凭据
// 在 BuildDailyBrief 产出条目时即被 credentialRedact 占位脱敏，落 events.payload
// 与 GET /api/personal/brief 响应共用同一脱敏结果，绝不外泄原文。
func TestDailyBriefCredentialRedaction(t *testing.T) {
	s, pg, sc := personalBriefTestDB(t)
	personalBriefSaveState(t, pg)

	const taskSecret = "password=SuperSecret123!"
	const findingSecret = "token=ghp_1234567890abcdefghij"
	task := personalFixtureTask(t, pg, "脱敏夹具 "+taskSecret)
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	if _, err := pg.Exec(`UPDATE tasks SET name=$1, deadline_at = now() - interval '1 hour' WHERE id=$2`,
		"脱敏夹具 "+taskSecret, task.ID); err != nil {
		t.Fatal(err)
	}
	findingID, err := pg.AddFinding(task.ID, 0, "", "", "critical", findingSecret+" 复核", "证据", "pa_duet_redact", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })
	if _, err := pg.Exec(`UPDATE findings SET created_at = now() - interval '30 hours' WHERE id=$1`, findingID); err != nil {
		t.Fatal(err)
	}

	fixedNow := time.Date(2026, 12, 25, 9, 30, 0, 0, time.UTC)
	b, err := BuildDailyBrief(pg, fixedNow)
	if err != nil {
		t.Fatal(err)
	}
	if b.GeneratedAt != fixedNow.Format(time.RFC3339) {
		t.Fatalf("GeneratedAt 未使用注入时钟: %q", b.GeneratedAt)
	}
	deadlineHit, findingHit := false, false
	for _, it := range b.Items {
		joined := it.Title + " " + it.Body
		if strings.Contains(joined, taskSecret) || strings.Contains(joined, findingSecret) ||
			strings.Contains(joined, "SuperSecret123!") || strings.Contains(joined, "ghp_1234567890abcdefghij") {
			t.Fatalf("Brief 条目含凭据原文: %+v", it)
		}
		if derefOrZero(it.TaskID) == task.ID && it.Bucket == briefBucketDeadline {
			deadlineHit = true
			if !strings.Contains(joined, credentialRedactionPlaceholder) {
				t.Fatalf("临近截止条目未占位脱敏: %+v", it)
			}
		}
		if derefOrZero(it.FindingID) == findingID && it.Bucket == briefBucketFinding {
			findingHit = true
			if !strings.Contains(joined, credentialRedactionPlaceholder) {
				t.Fatalf("发现条目未占位脱敏: %+v", it)
			}
		}
	}
	if !deadlineHit || !findingHit {
		t.Fatalf("未覆盖脱敏夹具条目: deadline=%v finding=%v", deadlineHit, findingHit)
	}
	if raw := string(briefPayload(b)); strings.Contains(raw, taskSecret) || strings.Contains(raw, findingSecret) ||
		!strings.Contains(raw, credentialRedactionPlaceholder) {
		t.Fatalf("事件 payload 未脱敏: %s", raw)
	}

	// HTTP 读面共用脱敏结果。
	code, body := personalControlsDo(t, s, http.MethodGet, "/api/personal/brief", nil)
	if code != 200 {
		t.Fatalf("GET /api/personal/brief 应 200，实际 %d %v", code, body)
	}
	respBytes, _ := json.Marshal(body)
	if strings.Contains(string(respBytes), "SuperSecret123!") || strings.Contains(string(respBytes), "ghp_1234567890abcdefghij") {
		t.Fatalf("GET /api/personal/brief 响应含凭据原文: %s", respBytes)
	}
	if !strings.Contains(string(respBytes), credentialRedactionPlaceholder) {
		t.Fatalf("GET /api/personal/brief 响应缺脱敏占位: %s", respBytes)
	}

	// 调度器落 events.payload 同样脱敏且遵循注入时钟。
	_, _ = pg.Exec(`DELETE FROM events WHERE event_type=$1`, briefEventType)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, schedStateDailyBriefDay)
	sc.now = func() time.Time { return fixedNow }
	sc.dispatchDailyBrief()
	var payload string
	if err := pg.QueryRow(`SELECT payload::text FROM events WHERE event_type=$1 ORDER BY id DESC LIMIT 1`,
		briefEventType).Scan(&payload); err != nil {
		t.Fatalf("读取每日 Brief 事件失败: %v", err)
	}
	if strings.Contains(payload, "SuperSecret123!") || strings.Contains(payload, "ghp_1234567890abcdefghij") ||
		!strings.Contains(payload, credentialRedactionPlaceholder) {
		t.Fatalf("落库 events.payload 未脱敏: %s", payload)
	}
	if !strings.Contains(payload, fixedNow.Format(time.RFC3339)) {
		t.Fatalf("落库 Brief 未使用注入时钟: %s", payload)
	}
}

// TestDailyBriefWatermarkNotSwallowedByRecentDedup 验 P2：D 日 23:55 发过 Brief，
// D+1 日 00:00 首个 tick 不因 24h 去重而推进水位、吞掉次日 Brief。
func TestDailyBriefWatermarkNotSwallowedByRecentDedup(t *testing.T) {
	_, pg, sc := personalBriefTestDB(t)
	personalBriefSaveState(t, pg)
	_, _ = pg.Exec(`DELETE FROM events WHERE event_type=$1`, briefEventType)
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, schedStateDailyBriefDay)

	d := time.Date(2026, 12, 25, 23, 55, 0, 0, time.UTC)
	sc.now = func() time.Time { return d }
	sc.dispatchDailyBrief()
	if n := countPersonalEvents(t, pg, briefEventType, 0, 0); n != 1 {
		t.Fatalf("D 日 23:55 应发 1 条 Brief: %d", n)
	}
	// 对齐事件落库时间与注入时钟（PG now() 为真实墙钟）。
	if _, err := pg.Exec(`UPDATE events SET created_at=$1 WHERE event_type=$2`, d, briefEventType); err != nil {
		t.Fatal(err)
	}
	watermark, err := pg.GetSchedState(schedStateDailyBriefDay)
	if err != nil || watermark != "2026-12-25" {
		t.Fatalf("D 日水位应为 2026-12-25: %q %v", watermark, err)
	}

	// D+1 00:00：仍在 24h 去重窗口内，不得推进水位到 12-26。
	sc.now = func() time.Time { return d.Add(5 * time.Minute) }
	sc.dispatchDailyBrief()
	watermark, err = pg.GetSchedState(schedStateDailyBriefDay)
	if err != nil || watermark != "2026-12-25" {
		t.Fatalf("去重命中不得推进次日水位（否则次日 Brief 被吞）: %q %v", watermark, err)
	}
	if n := countPersonalEvents(t, pg, briefEventType, 0, 0); n != 1 {
		t.Fatalf("24h 窗口内不得重复发 Brief: %d", n)
	}

	// D+1 23:56：窗口过期，次日 Brief 正常发出并推进水位。
	sc.now = func() time.Time { return d.Add(24*time.Hour + time.Minute) }
	sc.dispatchDailyBrief()
	watermark, err = pg.GetSchedState(schedStateDailyBriefDay)
	if err != nil || watermark != "2026-12-26" {
		t.Fatalf("次日 Brief 发出后水位应为 2026-12-26: %q %v", watermark, err)
	}
	if n := countPersonalEvents(t, pg, briefEventType, 0, 0); n != 2 {
		t.Fatalf("次日 Brief 不应被吞掉，累计应 2 条: %d", n)
	}
}
