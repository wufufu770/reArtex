package server

// PA-DUET-2（0.18.227）确定性每日 Brief 与优先级排序。
//
// 纪律（卡面口径）：
//   - 纯确定性：全部条目来自既有事实表（tasks.deadline_at / delegations.state /
//     findings.status / intercept_pending / task_escalation_proposals /
//     personal_projects / kb_drafts）与 settings 阈值，零 LLM 调用、零自由发挥文案；
//   - 排序由白名单偏好 priority_policy（severity_first / deadline_first /
//     balanced）在固定桶序间做确定性置换，桶内按确定性时间/严重度/ID 升序；
//   - 每条附 project_id / task_id / finding_id / delegation_id 证据与深链；
//   - SQL 失败一律上抛（PERSONAL-RESIDUAL-ERR-1），由 API 层回 500，绝不伪 0；
//   - 事件类型复用既有 daily_brief（只落 events 表，不新增 notify.EventKind，
//     避免 db/notification.go:399 的词表外静默不投递）。

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/db"
)

const (
	briefPolicyDefault     = "deadline_first"
	briefDeadlineSoonHours = 48 // 临近截止窗口（含逾期）
	briefMaxPerBucket      = 50 // 每桶上限，防全表扫把 Brief 撑爆
	briefEventType         = "daily_brief"

	briefBucketDeadline = "deadline"
	briefBucketBlocked  = "blocked"
	briefBucketFinding  = "finding"
	briefBucketDecision = "decision"
	briefBucketIdle     = "idle"
	briefBucketDraft    = "draft"

	briefSectionNeedsDecision = "needs_decision"
	briefSectionWaitable      = "waitable"
	briefSectionDrafts        = "drafts_pending_review"
)

// briefBucketOrderByPolicy 是 priority_policy 枚举到桶序的确定性映射。
// deadline_first 按卡面列举顺序「临近/逾期 deadline → blocked 委派 → 超 SLA
// pending finding → 待你确认决策 → 闲置项目」，草稿待审排在末尾；
// severity_first 把超 SLA 发现提至首位；balanced 把阻塞委派与待确认决策提前。
var briefBucketOrderByPolicy = map[string][]string{
	"deadline_first": {
		briefBucketDeadline, briefBucketBlocked, briefBucketFinding,
		briefBucketDecision, briefBucketIdle, briefBucketDraft,
	},
	"severity_first": {
		briefBucketFinding, briefBucketBlocked, briefBucketDeadline,
		briefBucketDecision, briefBucketDraft, briefBucketIdle,
	},
	"balanced": {
		briefBucketBlocked, briefBucketDeadline, briefBucketDecision,
		briefBucketFinding, briefBucketIdle, briefBucketDraft,
	},
}

// briefBucketSection 把六个确定性事实桶并入今日视图的三段。
var briefBucketSection = map[string]string{
	briefBucketDeadline: briefSectionNeedsDecision,
	briefBucketBlocked:  briefSectionNeedsDecision,
	briefBucketDecision: briefSectionNeedsDecision,
	briefBucketFinding:  briefSectionWaitable,
	briefBucketIdle:     briefSectionWaitable,
	briefBucketDraft:    briefSectionDrafts,
}

// DailyBriefItem 是每日 Brief 中一条带证据与深链的确定性事实。
type DailyBriefItem struct {
	Bucket       string `json:"bucket"`
	Section      string `json:"section"`
	Priority     int    `json:"priority"`
	Title        string `json:"title"`
	Body         string `json:"body"`
	DeepLink     string `json:"deep_link"`
	ProjectID    *int64 `json:"project_id,omitempty"`
	TaskID       *int64 `json:"task_id,omitempty"`
	FindingID    *int64 `json:"finding_id,omitempty"`
	DelegationID *int64 `json:"delegation_id,omitempty"`
	Severity     string `json:"severity,omitempty"`
	DeadlineAt   string `json:"deadline_at,omitempty"`
	AgeLabel     string `json:"age_label,omitempty"`
}

// DailyBriefSections 是今日视图的三段分组（每段内部同样遵循 priority_policy 桶序）。
type DailyBriefSections struct {
	NeedsDecision       []DailyBriefItem `json:"needs_decision"`
	Waitable            []DailyBriefItem `json:"waitable"`
	DraftsPendingReview []DailyBriefItem `json:"drafts_pending_review"`
}

// DailyBrief 是一次确定性每日 Brief 的完整快照。
type DailyBrief struct {
	Policy      string             `json:"policy"`
	GeneratedAt string             `json:"generated_at"`
	Sections    DailyBriefSections `json:"sections"`
	Items       []DailyBriefItem   `json:"items"`
	Counts      map[string]int     `json:"counts"`
}

// briefEntry 承载桶内/桶间排序键，不进入 JSON。
type briefEntry struct {
	item         DailyBriefItem
	bucketRank   int
	severityRank int
	sortTime     time.Time
	sortID       int64
}

func briefSeverityRank(sev string) int {
	switch sev {
	case "critical":
		return 0
	case "high":
		return 1
	case "medium":
		return 2
	case "low":
		return 3
	default:
		return 4
	}
}

func briefInt64Ptr(id int64) *int64 {
	if id <= 0 {
		return nil
	}
	return &id
}

func briefTaskLink(id int64) string {
	return "/function/tasks/detail?id=" + strconv.FormatInt(id, 10)
}

func briefFindingLink(id int64) string {
	return "/function/findings/detail?id=" + strconv.FormatInt(id, 10)
}

func briefParseID(raw string) int64 {
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

// briefProjectByTask 通过委派链给事实补项目锚；读失败上抛（不伪 0/null）。
func briefProjectByTask(pg *db.DB, taskID int64) (*int64, error) {
	if taskID <= 0 {
		return nil, nil
	}
	g, err := pg.DelegationByTask(taskID)
	if err != nil {
		return nil, fmt.Errorf("读取任务 %d 的委派项目锚失败: %w", taskID, err)
	}
	if g == nil {
		return nil, nil
	}
	return g.ProjectID, nil
}

// briefPolicy 从 owner 级白名单偏好读优先级策略（非法/缺省回落 deadline_first）。
func briefPolicy(pg *db.DB) (string, error) {
	prefs, err := pg.ListPreferences(string(ScopeOwner), 0)
	if err != nil {
		return "", fmt.Errorf("读取优先级策略偏好失败: %w", err)
	}
	for _, p := range prefs {
		if p.PrefKey == "priority_policy" {
			if _, ok := briefBucketOrderByPolicy[p.PrefValue]; ok {
				return p.PrefValue, nil
			}
			return briefPolicyDefault, nil
		}
	}
	return briefPolicyDefault, nil
}

// BuildDailyBrief 纯确定性构建每日 Brief：所有 SQL 失败直接上抛，由调用方回 500。
// now 由调用方注入（调度器传注入时钟，HTTP 读面传 time.Now）；Title/Body 统一
// 经 credentialRedact 占位脱敏，落 events.payload 与 HTTP 响应共用同一脱敏结果。
func BuildDailyBrief(pg *db.DB, now time.Time) (*DailyBrief, error) {
	if pg == nil {
		return nil, fmt.Errorf("管理后台数据源未连接")
	}
	policy, err := briefPolicy(pg)
	if err != nil {
		return nil, err
	}
	order := briefBucketOrderByPolicy[policy]
	entries := []briefEntry{}

	deadlineEntries, err := briefDeadlineBucket(pg, now)
	if err != nil {
		return nil, err
	}
	entries = append(entries, deadlineEntries...)

	blockedEntries, err := briefBlockedBucket(pg)
	if err != nil {
		return nil, err
	}
	entries = append(entries, blockedEntries...)

	findingEntries, err := briefFindingBucket(pg)
	if err != nil {
		return nil, err
	}
	entries = append(entries, findingEntries...)

	decisionEntries, err := briefDecisionBucket(pg)
	if err != nil {
		return nil, err
	}
	entries = append(entries, decisionEntries...)

	idleEntries, err := briefIdleBucket(pg)
	if err != nil {
		return nil, err
	}
	entries = append(entries, idleEntries...)

	draftEntries, err := briefDraftBucket(pg)
	if err != nil {
		return nil, err
	}
	entries = append(entries, draftEntries...)

	rank := map[string]int{}
	for i, b := range order {
		rank[b] = i
	}
	for i := range entries {
		entries[i].bucketRank = rank[entries[i].item.Bucket]
	}
	sort.SliceStable(entries, func(i, j int) bool {
		a, b := entries[i], entries[j]
		if a.bucketRank != b.bucketRank {
			return a.bucketRank < b.bucketRank
		}
		if a.item.Bucket == briefBucketFinding && a.severityRank != b.severityRank {
			return a.severityRank < b.severityRank
		}
		if !a.sortTime.Equal(b.sortTime) {
			// 降级/逾期类「越早越急」按时间升序；草稿类同等按 ID 兜底。
			return a.sortTime.Before(b.sortTime)
		}
		return a.sortID < b.sortID
	})

	out := &DailyBrief{
		Policy:      policy,
		GeneratedAt: now.UTC().Format(time.RFC3339),
		Sections: DailyBriefSections{
			NeedsDecision:       []DailyBriefItem{},
			Waitable:            []DailyBriefItem{},
			DraftsPendingReview: []DailyBriefItem{},
		},
		Items:  []DailyBriefItem{},
		Counts: map[string]int{},
	}
	for i, e := range entries {
		item := e.item
		item.Priority = i
		item.Section = briefBucketSection[item.Bucket]
		// 凭据脱敏在产出每条 DailyBriefItem 时统一完成：事件快照与 HTTP 读面
		// 共用脱敏后的 Brief，绝不让 tasks.name / findings.summary 中的凭据原文外泄。
		item.Title, _ = credentialRedact(item.Title)
		item.Body, _ = credentialRedact(item.Body)
		out.Items = append(out.Items, item)
		out.Counts[item.Bucket]++
		switch item.Section {
		case briefSectionNeedsDecision:
			out.Sections.NeedsDecision = append(out.Sections.NeedsDecision, item)
		case briefSectionWaitable:
			out.Sections.Waitable = append(out.Sections.Waitable, item)
		case briefSectionDrafts:
			out.Sections.DraftsPendingReview = append(out.Sections.DraftsPendingReview, item)
		}
	}
	return out, nil
}

// briefDeadlineBucket：48h 内临近或已逾期的活任务截止时间。
func briefDeadlineBucket(pg *db.DB, now time.Time) ([]briefEntry, error) {
	rows, err := pg.Query(`
SELECT t.id, COALESCE(NULLIF(t.name,''), '任务 '||t.id::text), t.status, t.deadline_at,
       d.id, d.project_id
FROM tasks t
LEFT JOIN delegations d ON d.task_id=t.id
WHERE t.deleted_at IS NULL AND t.status IN ('created','running','paused')
  AND t.deadline_at IS NOT NULL AND t.deadline_at < now() + make_interval(hours => $1)
ORDER BY t.deadline_at ASC, t.id ASC, d.id ASC`, briefDeadlineSoonHours)
	if err != nil {
		return nil, fmt.Errorf("每日 Brief 扫描临近/逾期任务失败: %w", err)
	}
	defer rows.Close()
	out := []briefEntry{}
	seen := map[int64]bool{}
	for rows.Next() {
		var (
			tid      int64
			name     string
			status   string
			deadline time.Time
			delegID  sql.NullInt64
			proj     *int64
		)
		if err := rows.Scan(&tid, &name, &status, &deadline, &delegID, &proj); err != nil {
			return nil, fmt.Errorf("每日 Brief 读取临近/逾期任务失败: %w", err)
		}
		if seen[tid] {
			continue
		}
		seen[tid] = true
		overdue := deadline.Before(now)
		title := "临近截止"
		if overdue {
			title = "已逾期"
		}
		label := "任务 #" + strconv.FormatInt(tid, 10)
		if name != "" {
			label = "「" + name + "」"
		}
		body := label + " 截止 " + deadline.UTC().Format(time.RFC3339) + "（状态 " + status + "）"
		if overdue {
			body += "，已过截止时间仍未完成"
		} else {
			body += "，距截止不足 48 小时"
		}
		out = append(out, briefEntry{
			item: DailyBriefItem{
				Bucket:       briefBucketDeadline,
				Title:        title + "：" + name,
				Body:         body,
				DeepLink:     briefTaskLink(tid),
				ProjectID:    proj,
				TaskID:       briefInt64Ptr(tid),
				DelegationID: briefInt64Ptr(delegID.Int64),
				DeadlineAt:   deadline.UTC().Format(time.RFC3339),
			},
			sortTime: deadline,
			sortID:   tid,
		})
		if len(out) >= briefMaxPerBucket {
			break
		}
	}
	return out, rows.Err()
}

// briefBlockedBucket：blocked 委派（等审批/等人工/环境失败/租约回收）。
func briefBlockedBucket(pg *db.DB) ([]briefEntry, error) {
	rows, err := pg.Query(`
SELECT id, project_id, task_id, updated_at
FROM delegations WHERE state='blocked'
ORDER BY updated_at DESC, id ASC`)
	if err != nil {
		return nil, fmt.Errorf("每日 Brief 扫描阻塞委派失败: %w", err)
	}
	defer rows.Close()
	out := []briefEntry{}
	for rows.Next() {
		var id int64
		var proj, task *int64
		var updated time.Time
		if err := rows.Scan(&id, &proj, &task, &updated); err != nil {
			return nil, fmt.Errorf("每日 Brief 读取阻塞委派失败: %w", err)
		}
		// 有 DelegationID 时深链直达委派抽屉（/function/delegations?id=<id>），
		// 否则前端只能落到列表页，无法定位这一条阻塞委派。
		link := "/function/delegations?id=" + strconv.FormatInt(id, 10)
		if task != nil && *task > 0 {
			link = briefTaskLink(*task)
		}
		out = append(out, briefEntry{
			item: DailyBriefItem{
				Bucket:       briefBucketBlocked,
				Title:        "委派 #" + strconv.FormatInt(id, 10) + " 阻塞",
				Body:         "委派处于 blocked（等审批/等人工/环境失败），需要 Owner 关注或干预。",
				DeepLink:     link,
				ProjectID:    proj,
				TaskID:       task,
				DelegationID: &id,
				AgeLabel:     updated.UTC().Format(time.RFC3339),
			},
			sortTime: time.Time{}, // 桶内按委派 id 升序（与提醒扫描一致）
			sortID:   id,
		})
		if len(out) >= briefMaxPerBucket {
			break
		}
	}
	return out, rows.Err()
}

// briefFindingBucket：超 SLA 且仍 pending 的发现（按严重度、落库时间排序）。
func briefFindingBucket(pg *db.DB) ([]briefEntry, error) {
	sla := settingHoursOr(pg, settingFindingReviewSLA, findingReviewSLAHours)
	rows, err := pg.Query(`
SELECT f.id, f.task_id,
       COALESCE(NULLIF(f.name,''), NULLIF(f.vulnclass,''), LEFT(f.summary, 60)),
       f.severity, f.created_at
FROM findings f
WHERE f.status='pending' AND f.created_at < now() - make_interval(hours => $1)
ORDER BY f.created_at ASC, f.id ASC`, int(sla))
	if err != nil {
		return nil, fmt.Errorf("每日 Brief 扫描待复核发现失败: %w", err)
	}
	defer rows.Close()
	out := []briefEntry{}
	for rows.Next() {
		var id int64
		var task *int64
		var label, severity string
		var created time.Time
		if err := rows.Scan(&id, &task, &label, &severity, &created); err != nil {
			return nil, fmt.Errorf("每日 Brief 读取待复核发现失败: %w", err)
		}
		proj, err := briefProjectByTask(pg, derefOrZero(task))
		if err != nil {
			return nil, err
		}
		out = append(out, briefEntry{
			item: DailyBriefItem{
				Bucket:    briefBucketFinding,
				Title:     "发现 #" + strconv.FormatInt(id, 10) + "：" + label,
				Body:      "发现落库已超 " + strconv.FormatInt(sla, 10) + " 小时仍为 pending，等待人工复核。",
				DeepLink:  briefFindingLink(id),
				ProjectID: proj,
				TaskID:    task,
				FindingID: &id,
				Severity:  severity,
				AgeLabel:  created.UTC().Format(time.RFC3339),
			},
			severityRank: briefSeverityRank(severity),
			sortTime:     created,
			sortID:       id,
		})
		if len(out) >= briefMaxPerBucket {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].severityRank != out[j].severityRank {
			return out[i].severityRank < out[j].severityRank
		}
		if !out[i].sortTime.Equal(out[j].sortTime) {
			return out[i].sortTime.Before(out[j].sortTime)
		}
		return out[i].sortID < out[j].sortID
	})
	return out, nil
}

// briefDecisionBucket：待 Owner 确认决策（拦截审批 + 升级提议）。
func briefDecisionBucket(pg *db.DB) ([]briefEntry, error) {
	out := []briefEntry{}

	intercepts, err := pg.Query(`
SELECT id, task_id, tool_name, reason, created_at
FROM intercept_pending WHERE status='pending'
ORDER BY created_at ASC, id ASC LIMIT $1`, briefMaxPerBucket)
	if err != nil {
		return nil, fmt.Errorf("每日 Brief 扫描待审批拦截失败: %w", err)
	}
	type interceptRow struct {
		id           int64
		taskID       sql.NullString
		tool, reason string
		created      time.Time
	}
	rows := []interceptRow{}
	for intercepts.Next() {
		var r interceptRow
		if err := intercepts.Scan(&r.id, &r.taskID, &r.tool, &r.reason, &r.created); err != nil {
			intercepts.Close()
			return nil, fmt.Errorf("每日 Brief 读取待审批拦截失败: %w", err)
		}
		rows = append(rows, r)
	}
	err = intercepts.Err()
	intercepts.Close()
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		tid := briefParseID(r.taskID.String)
		proj, err := briefProjectByTask(pg, tid)
		if err != nil {
			return nil, err
		}
		body := "工具 " + r.tool + " 等待 Owner 允许/拒绝"
		if r.reason != "" {
			body += "（" + r.reason + "）"
		}
		out = append(out, briefEntry{
			item: DailyBriefItem{
				Bucket:    briefBucketDecision,
				Title:     "待确认审批 #" + strconv.FormatInt(r.id, 10),
				Body:      body,
				DeepLink:  "/system/intercept/approvals",
				ProjectID: proj,
				TaskID:    briefInt64Ptr(tid),
				AgeLabel:  r.created.UTC().Format(time.RFC3339),
			},
			sortTime: r.created,
			sortID:   r.id,
		})
	}

	proposals, err := pg.Query(`
SELECT id, title, task_ref, task_id, created_at
FROM task_escalation_proposals WHERE status='pending'
ORDER BY created_at ASC, id ASC LIMIT $1`, briefMaxPerBucket)
	if err != nil {
		return nil, fmt.Errorf("每日 Brief 扫描待裁决升级提议失败: %w", err)
	}
	type proposalRow struct {
		id              int64
		title           string
		taskRef, taskID sql.NullString
		created         time.Time
	}
	prows := []proposalRow{}
	for proposals.Next() {
		var r proposalRow
		if err := proposals.Scan(&r.id, &r.title, &r.taskRef, &r.taskID, &r.created); err != nil {
			proposals.Close()
			return nil, fmt.Errorf("每日 Brief 读取待裁决升级提议失败: %w", err)
		}
		prows = append(prows, r)
	}
	err = proposals.Err()
	proposals.Close()
	if err != nil {
		return nil, err
	}
	for _, r := range prows {
		tid := briefParseID(r.taskRef.String)
		if tid == 0 {
			tid = briefParseID(r.taskID.String)
		}
		proj, err := briefProjectByTask(pg, tid)
		if err != nil {
			return nil, err
		}
		link := "/chat"
		if tid > 0 {
			link = briefTaskLink(tid)
		}
		out = append(out, briefEntry{
			item: DailyBriefItem{
				Bucket:    briefBucketDecision,
				Title:     "待确认升级提议 #" + strconv.FormatInt(r.id, 10) + "：" + r.title,
				Body:      "Agent 提议升级为独立任务，需 Owner 批准后才确定性建任务。",
				DeepLink:  link,
				ProjectID: proj,
				TaskID:    briefInt64Ptr(tid),
				AgeLabel:  r.created.UTC().Format(time.RFC3339),
			},
			sortTime: r.created,
			sortID:   r.id,
		})
	}
	return out, nil
}

// briefIdleBucket：active/paused 项目超闲置阈值（与提醒同口径）。
func briefIdleBucket(pg *db.DB) ([]briefEntry, error) {
	days := settingHoursOr(pg, settingProjectIdleDays, projectIdleDays)
	rows, err := pg.Query(`
SELECT p.id, p.name, p.updated_at FROM personal_projects p
LEFT JOIN delegations d ON d.project_id=p.id
LEFT JOIN tasks t ON t.id=d.task_id AND t.deleted_at IS NULL
WHERE p.status IN ('active','paused')
GROUP BY p.id, p.name, p.updated_at
HAVING GREATEST(p.updated_at, COALESCE(MAX(t.updated_at), p.updated_at)) < now() - make_interval(days => $1)
ORDER BY p.id`, int(days))
	if err != nil {
		return nil, fmt.Errorf("每日 Brief 扫描闲置项目失败: %w", err)
	}
	defer rows.Close()
	out := []briefEntry{}
	for rows.Next() {
		var id int64
		var name string
		var updated time.Time
		if err := rows.Scan(&id, &name, &updated); err != nil {
			return nil, fmt.Errorf("每日 Brief 读取闲置项目失败: %w", err)
		}
		out = append(out, briefEntry{
			item: DailyBriefItem{
				Bucket:    briefBucketIdle,
				Title:     "项目闲置：" + name,
				Body:      "渗透测试项目已超过 " + strconv.FormatInt(days, 10) + " 天无任务活动，确认是否暂停或收尾。",
				DeepLink:  "/function/projects",
				ProjectID: &id,
				AgeLabel:  updated.UTC().Format(time.RFC3339),
			},
			sortTime: updated,
			sortID:   id,
		})
		if len(out) >= briefMaxPerBucket {
			break
		}
	}
	return out, rows.Err()
}

// briefDraftBucket：草稿待审（kb_drafts 的 state='draft'，人工审批后才生效）。
func briefDraftBucket(pg *db.DB) ([]briefEntry, error) {
	rows, err := pg.Query(`
SELECT id, kind,
       COALESCE(NULLIF(payload->>'title',''), NULLIF(payload->>'template',''), kind),
       created_at
FROM kb_drafts WHERE state='draft'
ORDER BY created_at ASC, id ASC LIMIT $1`, briefMaxPerBucket)
	if err != nil {
		return nil, fmt.Errorf("每日 Brief 扫描待审草稿失败: %w", err)
	}
	defer rows.Close()
	out := []briefEntry{}
	for rows.Next() {
		var id int64
		var kind, label string
		var created time.Time
		if err := rows.Scan(&id, &kind, &label, &created); err != nil {
			return nil, fmt.Errorf("每日 Brief 读取待审草稿失败: %w", err)
		}
		if len(label) > 80 {
			label = label[:80] + "…"
		}
		out = append(out, briefEntry{
			item: DailyBriefItem{
				Bucket:   briefBucketDraft,
				Title:    "草稿待审 #" + strconv.FormatInt(id, 10) + "（" + kind + "）",
				Body:     label + " —— 新打法一律走人工审批，不自动生效。",
				DeepLink: "/strategies/proposals",
				AgeLabel: created.UTC().Format(time.RFC3339),
			},
			sortTime: created,
			sortID:   id,
		})
	}
	return out, rows.Err()
}

// briefPayload 是落 events 表的确定性 Brief 快照（不含 LLM 输出）。
func briefPayload(b *DailyBrief) json.RawMessage {
	title := "每日 Brief · "
	switch b.Policy {
	case "severity_first":
		title += "严重度优先"
	case "balanced":
		title += "均衡"
	default:
		title += "截止优先"
	}
	body := "需你决策 " + strconv.Itoa(len(b.Sections.NeedsDecision)) +
		" · 可等待 " + strconv.Itoa(len(b.Sections.Waitable)) +
		" · 草稿待审 " + strconv.Itoa(len(b.Sections.DraftsPendingReview))
	raw, err := json.Marshal(map[string]any{
		"title": title, "body": body, "brief": b,
	})
	if err != nil {
		return json.RawMessage(`{"title":"每日 Brief","body":""}`)
	}
	return raw
}
