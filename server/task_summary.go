package server

// J-05（0.15.223）任务进度与结果总结。
//
// 两面（卡面口径）：
//   - TaskProgress：跑动中任务的确定性进度面——D-02 Plan DAG 已完成节点/总节点
//     （现状核对：D-02 已落地，plan_nodes 按 exploration_id 挂任务，不再需要
//     卡面预留的 frontier 兜底口径）、已确认漏洞按严重度分布、委派阻塞标记、
//     G-06 token 预算已用百分比（任务级预算优先，缺配置回落全局档，再缺则只
//     报用量不报百分比）。
//   - TaskResult：终态任务的结果面——目标 x/y（C-05 口径）、发现总数/人工确认数
//     （E-05 验证队列口径：confirmed 即人工确认）、最高严重度、最高影响层级
//     （C-04A impact_level，0-4）、复测分布（reproduced/fixed/inconclusive）、
//     C-03 评级。终态收口处生成一次，headline 用 LLM 一句话 + 确定性模板兜底。
//
// LLM 数字校验纪律：LLM 只产文案，数字必须过确定性校验——文案里必须出现全部
// 非零关键数字（目标 x/y、发现数、确认数、复现数）；缺任何一个即判不一致，
// 丢弃 LLM 文本落模板并把 llm_rejected 置真。生成失败同样走模板（有 gen 且
// 失败/被拒 ⇒ llm_rejected=true；无 gen（未装配模型）⇒ 模板 + false——flag 的
// 语义是「LLM 产出过但没用上」，不是「没用 LLM」）。
//
// 终态收口点：SetTaskStatusGuarded（终态唯一 guarded 写入通道）落库后调
// noteTaskSummary，与 noteTaskGrade 同点同守卫语义——生成失败只记日志，
// 不阻塞终态、不回滚状态。人工编辑（PATCH）置 edited_by，此后自动重算在
// 数据库层被拒（SaveTaskSummaryAuto 的 WHERE edited_by='' 守卫）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmrec"
	"github.com/Autumn-27/norma/llm"
)

// ── TaskProgress（跑动面）────────────────────────────────────────────────────

type taskSummaryBudget struct {
	Used    int64   `json:"used"`
	Limit   int64   `json:"limit"`    // 0 = 未配预算
	UsedPct float64 `json:"used_pct"` // Limit=0 时恒 0
}

// TaskProgress 是跑动中任务的确定性进度汇总。全部字段来自既有确定性事实
// （plan_nodes / findings / delegations / token_budgets / llm_usage），零模型判断。
type TaskProgress struct {
	TaskID            int64             `json:"task_id"`
	Status            string            `json:"status"`
	PlanTotal         int64             `json:"plan_total"`
	PlanCompleted     int64             `json:"plan_completed"`
	FindingsTotal     int64             `json:"findings_total"`
	FindingsPending   int64             `json:"findings_pending"`
	FindingsConfirmed int64             `json:"findings_confirmed"`
	FindingsBySev     map[string]int64  `json:"findings_by_severity"`
	DelegationBlocked bool              `json:"delegation_blocked"`
	Budget            taskSummaryBudget `json:"budget"`
}

// buildTaskProgress 汇总单任务的跑动进度。任务行不存在返回 sql.ErrNoRows。
func buildTaskProgress(pg *db.DB, taskID int64) (*TaskProgress, error) {
	p := &TaskProgress{TaskID: taskID, FindingsBySev: map[string]int64{}}
	if err := pg.QueryRow(`SELECT status FROM tasks WHERE id=$1 AND deleted_at IS NULL`, taskID).Scan(&p.Status); err != nil {
		return nil, err
	}
	// D-02 Plan DAG：任务 → 探索 → plan_nodes（completed 才算完成；skipped/failed 不算）。
	if err := pg.QueryRow(`SELECT count(*), count(*) FILTER (WHERE status='completed')
FROM plan_nodes WHERE exploration_id=(SELECT exploration_id FROM tasks WHERE id=$1 AND deleted_at IS NULL)`, taskID).
		Scan(&p.PlanTotal, &p.PlanCompleted); err != nil {
		return nil, err
	}
	// 发现按状态/严重度分布（severity 原文计数，不做等级归并——前端自行映射）。
	rows, err := pg.Query(`SELECT status, severity, count(*) FROM findings WHERE task_id=$1 GROUP BY status, severity`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var status, sev string
		var n int64
		if err := rows.Scan(&status, &sev, &n); err != nil {
			return nil, err
		}
		p.FindingsTotal += n
		p.FindingsBySev[sev] += n
		switch status {
		case "pending":
			p.FindingsPending += n
		case "confirmed":
			p.FindingsConfirmed += n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := pg.QueryRow(`SELECT EXISTS(SELECT 1 FROM delegations WHERE task_id=$1 AND state='blocked')`, taskID).
		Scan(&p.DelegationBlocked); err != nil {
		return nil, err
	}
	p.Budget = taskBudgetUsage(pg, strconv.FormatInt(taskID, 10))
	return p, nil
}

// taskBudgetUsage 是 G-06 口径的预算用量：任务级 per_task 预算优先，缺配置回落
// 全局档；都缺则报裸用量（Limit=0、百分比 0——没有配额就没有「用了百分之几」）。
func taskBudgetUsage(pg *db.DB, taskID string) taskSummaryBudget {
	// 与 db.EvaluateTokenBudget(taskID) 同口径：任务级 per_task 预算优先、全局
	// 行兜底，归因一律按入参 taskID；绝不把全局行的 TaskID="" 喂给归因层
	// （那会恒为 0 用量/ok，让全局预算在任务摘要里静默失效）。
	u, err := pg.EvaluateTokenBudget(taskID)
	if err != nil {
		log.Printf("[summary] task %s 预算评估失败: %v", taskID, err)
		return taskSummaryBudget{Used: bareTokenUsage(pg, taskID)}
	}
	if u == nil {
		return taskSummaryBudget{Used: bareTokenUsage(pg, taskID)}
	}
	out := taskSummaryBudget{Used: u.TokensUsed}
	if u.TokenLimit != nil {
		out.Limit = *u.TokenLimit
		out.UsedPct = u.TokenRatio * 100
	}
	return out
}

// bareTokenUsage 无预算配置时的裸用量（TotalTokensForTask：input+output，缓存含在 input）。
func bareTokenUsage(pg *db.DB, taskID string) int64 {
	total, err := pg.TotalTokensForTask(taskID)
	if err != nil {
		return 0
	}
	return total
}

// ── TaskResult（终态面）──────────────────────────────────────────────────────

// TaskResult 是终态任务的结构化结果。数字全是确定性口径（与 C-03 评级输入
// LoadTaskGradeFacts / E-05 confirmed / 复测 verdict 同源），headline 才是文案。
type TaskResult struct {
	TaskID             int64  `json:"task_id"`
	Status             string `json:"status"`
	Grade              string `json:"grade"`
	GradeSummary       string `json:"grade_summary"`
	GoalsMet           int64  `json:"goals_met"`
	GoalsTotal         int64  `json:"goals_total"`
	FindingsTotal      int64  `json:"findings_total"`
	FindingsVerified   int64  `json:"findings_verified"`
	TopSeverity        string `json:"top_severity"`
	TopImpact          int    `json:"top_impact"`
	RetestReproduced   int64  `json:"retest_reproduced"`
	RetestFixed        int64  `json:"retest_fixed"`
	RetestInconclusive int64  `json:"retest_inconclusive"`
}

// buildTaskResult 汇总终态结果。任务不存在返回 sql.ErrNoRows。
func buildTaskResult(pg *db.DB, taskID int64) (*TaskResult, error) {
	r := &TaskResult{TaskID: taskID}
	if err := pg.QueryRow(`SELECT status, COALESCE(grade,''), COALESCE(grade_summary,'')
FROM tasks WHERE id=$1 AND deleted_at IS NULL`, taskID).Scan(&r.Status, &r.Grade, &r.GradeSummary); err != nil {
		return nil, err
	}
	facts, err := pg.LoadTaskGradeFacts(taskID)
	if err != nil {
		return nil, err
	}
	r.GoalsMet = int64(facts.GoalsMet)
	r.GoalsTotal = int64(facts.GoalsTotal)
	r.FindingsTotal = int64(facts.TotalFindings)
	r.FindingsVerified = int64(facts.VerifiedFindings)
	if err := pg.QueryRow(`SELECT COALESCE(MAX(impact_level),0) FROM findings WHERE task_id=$1`, taskID).
		Scan(&r.TopImpact); err != nil {
		return nil, err
	}
	// 最高严重度：critical>high>medium>low>informational（按序取第一个存在的档）。
	if err := pg.QueryRow(`SELECT COALESCE((SELECT severity FROM findings
WHERE task_id=$1 AND severity IN ('critical','high','medium','low','informational')
ORDER BY array_position(ARRAY['critical','high','medium','low','informational'], severity) LIMIT 1), '')`, taskID).
		Scan(&r.TopSeverity); err != nil {
		return nil, err
	}
	if err := pg.QueryRow(`SELECT
count(*) FILTER (WHERE verdict='reproduced'),
count(*) FILTER (WHERE verdict='fixed'),
count(*) FILTER (WHERE verdict='inconclusive')
FROM finding_retests fr
JOIN findings f ON f.id=fr.finding_id WHERE f.task_id=$1 AND fr.status='completed'`, taskID).
		Scan(&r.RetestReproduced, &r.RetestFixed, &r.RetestInconclusive); err != nil {
		return nil, err
	}
	return r, nil
}

// ── headline：LLM 一句话 + 数字校验 + 确定性模板兜底 ────────────────────────

// HeadlineGen 是终态一句话的生成器签名（Manager.TaskHeadlineGen 由 Server 装配期
// 注入；nil = 无模型形态，直接模板）。lang 取 J-01 report_language 偏好（zh/en）。
type HeadlineGen func(ctx context.Context, res TaskResult, lang string) (string, error)

// headlineMaxRunes 防失控：超长文案按拒绝处理（一句话就该是一句话）。
const headlineMaxRunes = 300

// validateHeadline 数字校验：非零关键数字必须全部出现在文案里（目标以 x/y
// 整体出现）。零值不校验（「无发现」类文案不必含「0」）。这是确定性拒绝线：
// 缺任何一个即 llm_rejected，不猜不补。
func validateHeadline(text string, res TaskResult) bool {
	if strings.TrimSpace(text) == "" || len([]rune(strings.TrimSpace(text))) > headlineMaxRunes {
		return false
	}
	need := []string{}
	if res.GoalsTotal > 0 {
		need = append(need, fmt.Sprintf("%d/%d", res.GoalsMet, res.GoalsTotal))
	}
	for _, n := range []int64{res.FindingsTotal, res.FindingsVerified, res.RetestReproduced} {
		if n > 0 {
			need = append(need, strconv.FormatInt(n, 10))
		}
	}
	for _, frag := range need {
		if !strings.Contains(text, frag) {
			return false
		}
	}
	return true
}

// templateHeadline 确定性模板（LLM 缺位/被拒时的兜底，数字永远正确）。
func templateHeadline(res TaskResult, lang string) string {
	grade := res.Grade
	if grade == "" {
		grade = "—"
	}
	if strings.HasPrefix(strings.ToLower(lang), "en") {
		if res.Status == "done" {
			return fmt.Sprintf("Task finished: goals %d/%d, findings %d (%d verified), retests reproduced %d, grade %s.",
				res.GoalsMet, res.GoalsTotal, res.FindingsTotal, res.FindingsVerified, res.RetestReproduced, grade)
		}
		return fmt.Sprintf("Task ended as %s: goals %d/%d, findings %d (%d verified), grade %s.",
			res.Status, res.GoalsMet, res.GoalsTotal, res.FindingsTotal, res.FindingsVerified, grade)
	}
	if res.Status == "done" {
		return fmt.Sprintf("任务完成：目标 %d/%d，发现 %d（人工确认 %d），复测复现 %d，评级 %s。",
			res.GoalsMet, res.GoalsTotal, res.FindingsTotal, res.FindingsVerified, res.RetestReproduced, grade)
	}
	return fmt.Sprintf("任务以 %s 收尾：目标 %d/%d，发现 %d（人工确认 %d），评级 %s。",
		res.Status, res.GoalsMet, res.GoalsTotal, res.FindingsTotal, res.FindingsVerified, grade)
}

// summaryReportLanguage 读 J-01 report_language 偏好（委派挂了项目则项目级
// 优先，回落全局；读失败回落 zh）。chat 恒 0——总结不是会话产物。
func summaryReportLanguage(pg *db.DB, taskID int64) string {
	lang := "zh"
	pm := NewPersonalMemory(pg)
	if pm == nil {
		return lang
	}
	var projRef int64
	if g, err := pg.DelegationByTask(taskID); err == nil && g != nil && g.ProjectID != nil {
		projRef = *g.ProjectID
	}
	if v, ok := pm.ResolvePreference("report_language", 0, projRef); ok && strings.TrimSpace(v) != "" {
		lang = v
	}
	return lang
}

// finalizeTaskSummary 是终态总结的唯一生成入口（SetTaskStatusGuarded 收口调用）：
// 组装确定性数字 → LLM 一句话（可缺位）→ 数字校验（不过即模板+llm_rejected）
// → 自动落行（人工编辑保护在 db 层）。全程失败只记日志，绝不阻塞终态。
func finalizeTaskSummary(pg *db.DB, taskID int64, gen HeadlineGen) {
	res, err := buildTaskResult(pg, taskID)
	if err != nil {
		log.Printf("[summary] task %d 结果汇总失败（不阻塞终态）: %v", taskID, err)
		return
	}
	lang := summaryReportLanguage(pg, taskID)
	headline := ""
	rejected := false
	if gen != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		txt, err := gen(ctx, *res, lang)
		cancel()
		switch {
		case err != nil:
			log.Printf("[summary] task %d LLM 一句话生成失败（模板兜底）: %v", taskID, err)
			rejected = true
		case !validateHeadline(txt, *res):
			log.Printf("[summary] task %d LLM 一句话数字校验不过（丢弃，模板兜底）: %q", taskID, trunc(txt, 120))
			rejected = true
		default:
			headline = strings.TrimSpace(txt)
		}
	}
	if headline == "" {
		headline = templateHeadline(*res, lang)
	}
	resultJSON, _ := json.Marshal(res)
	if err := pg.SaveTaskSummaryAuto(taskID, headline, string(resultJSON), rejected); err != nil {
		log.Printf("[summary] task %d 总结落库失败（不阻塞终态）: %v", taskID, err)
	}
}

// ── Manager 收口挂钩 ─────────────────────────────────────────────────────────

// noteTaskSummary 与 noteTaskGrade 同点调用（SetTaskStatusGuarded 终态落库后）：
// 只在终态生成一次；失败只记日志（状态已落库，不倒成调用方错误）。
func (m *Manager) noteTaskSummary(taskID int64, status string) {
	if m == nil || m.pg == nil || !db.IsTerminal(status) {
		return
	}
	finalizeTaskSummary(m.pg, taskID, m.TaskHeadlineGen)
}

// finalizationHeadlineContext 给终态总结（J-05）挂上任务归属与收尾缓冲用途：
// 主预算耗尽时 provider 链仍可动用独立 10% 缓冲池，不降级为模板兜底。
func (s *Server) finalizationHeadlineContext(ctx context.Context, taskID int64) context.Context {
	return llmrec.WithFinalizationPurpose(llmrec.WithTaskID(ctx, strconv.FormatInt(taskID, 10)))
}

// taskHeadlineFromLLM 是 headline 生成器的生产实现：激活 profile 的一次性
// Complete（无工具调用，同 legacy 蒸馏形态）。profile/provider 任一缺位返回
// 错误——调用方模板兜底，不硬造模型依赖。数字由 validateHeadline 把关，
// 提示词只是把数字钉给模型，真正的拒绝线在校验不在提示。
func (s *Server) taskHeadlineFromLLM(ctx context.Context, res TaskResult, lang string) (string, error) {
	if s == nil || s.m == nil || s.m.pg == nil {
		return "", errors.New("数据库未装配")
	}
	ctx = s.finalizationHeadlineContext(ctx, res.TaskID)
	prof, err := s.m.pg.ActiveProfile()
	if err != nil {
		return "", err
	}
	if prof == nil {
		return "", errors.New("无激活模型 profile")
	}
	prov, _, ok := s.providerForProfile(prof.ID)
	if !ok || prov == nil {
		return "", fmt.Errorf("profile %d 的 provider 不可用", prof.ID)
	}
	req := llm.CompletionRequest{
		System:    []string{"你是渗透测试任务的总结文案员：只输出一句话（不超过 100 字），不用列表、不用 markdown、不加引号。"},
		Messages:  []llm.Message{llm.UserText(taskHeadlinePrompt(res, lang))},
		MaxTokens: 2048, // 同 legacy 蒸馏教训：thinking 模型的推理前缀会吃掉小配额
	}
	msg, _, _, err := prov.Complete(ctx, req)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(msg.Text()), nil
}

// taskHeadlinePrompt 把关键数字钉进提示（语言跟 J-01 report_language 偏好）。
func taskHeadlinePrompt(res TaskResult, lang string) string {
	langLine := "用中文写。"
	if strings.HasPrefix(strings.ToLower(lang), "en") {
		langLine = "Write in English."
	}
	return fmt.Sprintf("用一句话总结这个已收尾的渗透测试任务。以下关键数字必须原样出现在句子里："+
		"目标 %d/%d、发现 %d、人工确认 %d、复测复现 %d、评级 %s、终态 %s。%s",
		res.GoalsMet, res.GoalsTotal, res.FindingsTotal, res.FindingsVerified,
		res.RetestReproduced, res.Grade, res.Status, langLine)
}

// ── HTTP 读/编辑面 ───────────────────────────────────────────────────────────

type taskSummaryView struct {
	TaskID   int64         `json:"task_id"`
	Status   string        `json:"status"`
	Terminal bool          `json:"terminal"`
	Progress *TaskProgress `json:"progress,omitempty"`
	Result   *TaskResult   `json:"result,omitempty"`
	Headline string        `json:"headline"`
	LLMRej   bool          `json:"llm_rejected"`
	EditedBy string        `json:"edited_by"`
}

// taskSummaryGet 返回单任务的进度/结果总结：进度面恒给（跑动与终态都有用），
// 结果面只在终态给；headline/编辑标记来自 task_summaries（可能尚未生成，空串）。
func (s *Server) taskSummaryGet(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "数据库未装配")
		return
	}
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid task id")
		return
	}
	status := ""
	if err := s.m.pg.QueryRow(`SELECT status FROM tasks WHERE id=$1 AND deleted_at IS NULL`, taskID).Scan(&status); err != nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	view := taskSummaryView{TaskID: taskID, Status: status, Terminal: db.IsTerminal(status)}
	if prog, err := buildTaskProgress(s.m.pg, taskID); err == nil {
		view.Progress = prog
	} else {
		log.Printf("[summary] task %d 进度汇总失败: %v", taskID, err)
	}
	if view.Terminal {
		if res, err := buildTaskResult(s.m.pg, taskID); err == nil {
			view.Result = res
		}
	}
	if sum, err := s.m.pg.GetTaskSummary(taskID); err == nil && sum != nil {
		view.Headline = sum.Headline
		view.LLMRej = sum.LLMRejected
		view.EditedBy = sum.EditedBy
	}
	writeJSON(w, http.StatusOK, view)
}

// taskSummaryPatch 是人工编辑面：改 headline、置 edited_by='owner'。此后自动
// 重算在数据库层被拒（SaveTaskSummaryAuto 守卫）。编辑落审计链。
func (s *Server) taskSummaryPatch(w http.ResponseWriter, r *http.Request) {
	if s.m == nil || s.m.pg == nil {
		writeErr(w, http.StatusServiceUnavailable, "数据库未装配")
		return
	}
	taskID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || taskID <= 0 {
		writeErr(w, http.StatusBadRequest, "invalid task id")
		return
	}
	var body struct {
		Headline string `json:"headline"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json body")
		return
	}
	headline := strings.TrimSpace(body.Headline)
	if headline == "" {
		writeErr(w, http.StatusBadRequest, "headline 不能为空")
		return
	}
	if len([]rune(headline)) > headlineMaxRunes {
		writeErr(w, http.StatusBadRequest, "headline 超长（"+strconv.Itoa(headlineMaxRunes)+" 字以内）")
		return
	}
	if err := s.m.pg.QueryRow(`SELECT 1 FROM tasks WHERE id=$1 AND deleted_at IS NULL`, taskID).Scan(new(int)); err != nil {
		writeErr(w, http.StatusNotFound, "task not found")
		return
	}
	if err := s.m.pg.SetTaskSummaryHeadline(taskID, headline, "owner"); err != nil {
		writeErr(w, http.StatusInternalServerError, "保存失败: "+err.Error())
		return
	}
	if _, err := s.m.pg.AppendAuditEvent(db.AuditEvent{
		Actor: "owner", ToolName: "task_summary", Action: "task_summary_edited",
		Reason: "人工编辑任务总结文案", Source: "personal",
		Payload: mustJSONValue(map[string]any{"task_id": taskID}),
	}); err != nil {
		log.Printf("[summary] task %d 编辑审计落链失败: %v", taskID, err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "headline": headline, "edited_by": "owner"})
}
