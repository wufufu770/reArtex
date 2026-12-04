package server

// RSI 看门狗（D-15-W3，0.15.167）——合并后盯 3 次真实任务运行，越线自动回滚。
//
// 卡面要求：
//   - 盯 3 次真实任务运行（终态 done/failed/timeout，晚于 merged_at，取最早 3 个）；
//   - 守卫违规（SoD 账本 verdict=deny）0 容忍：出现即立即回滚（不看次数）；
//   - confirmed 通过率（findings confirmed/total）跌破基线下限（默认 0.6，
//     env ARTEX_RSI_PASS_RATE_FLOOR，待人工校准）即回滚；
//   - revert 前后都有审计（回滚原因+sha）；
//   - 回滚后 Supervisor 事件（SupEventHuman 留痕，不驱动状态迁移）+ 异常立案
//     （goal_changed 类附回滚原因，挂在最近一次运行的任务上）；
//   - 看门狗自身失败不静默（日志 + rsi.watchdog_error 审计 + env_failure 立案）；
//   - 自动 revert 只针对 Tier-1 域合并（skills/** + 8 支域提示词，Go 侧白名单
//     与 rsi_guard classify_path 同口径镜像）；白名单外一律拒绝自动回滚转人工
//     （绝不 revert Tier-0/业务代码）。
//
// 部署形态（W0 设计 §7 已核）：本地开发形态 = 纯 git 工作树，`git revert` 成立；
// 容器/制品形态不在本阶段假设（执行器失败走「不静默」路径转人工）。
// 节流：10 分钟水位（写先行）；每个窗口至多执行一次 revert（多 EVO 顺序回退
// 易冲突，宁慢勿乱）。rsi_merges 状态机（merged→rolled_back CAS）保证同一
// EVO 只回滚一次。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
)

// 看门狗常量（卡面实现要求①：3 次运行计数）。
const (
	RSIWatchdogRuns         = 3
	rsiWatchdogInterval     = 10 * time.Minute
	rsiWatchdogExecTimeout  = 30 * time.Second
	rsiWatchdogActor        = "rsi_watchdog"
	rsiWatchdogSourceName   = "rsi_watchdog"
	rsiWatchdogRunsQueryCap = 8 // 有界查询：最多取 8 个终态任务，消费前 3
)

// 通过率基线下限：env ARTEX_RSI_PASS_RATE_FLOOR 覆盖，默认 0.6（待人工校准）。
const rsiWatchdogDefaultFloor = 0.6

// 回滚原因码。
const (
	rsiRollbackGuard = "guard_violation_zero_tolerance"
	rsiRollbackRate  = "pass_rate_below_floor"
)

// RSIWatchdogMetrics 是一个合并 EVO 的观察窗口指标。
type RSIWatchdogMetrics struct {
	Runs              int     // 观察到的终态运行数（≤3）
	GuardViolations   int     // SoD 账本 verdict=deny 计数（0 容忍线）
	FindingsTotal     int     // 观察窗口内 findings 总数
	FindingsConfirmed int     // 其中 status='confirmed' 数
	PassRate          float64 // confirmed/total；total==0 记 1.0（无发现 = 无回归证据）
}

// RSIWatchdogDecision 是看门狗判定结果（纯函数产物）。
type RSIWatchdogDecision struct {
	Rollback bool
	Reason   string // rsiRollbackGuard / rsiRollbackRate / ""（观察中）
	Detail   string
}

// EvaluateRSIWatchdog 判定是否回滚（纯函数，卡面测试四路径的判定核）：
// 守卫违规 0 容忍优先（次数不足也回滚）；次数 <3 只观察；通过率跌破下限回滚。
func EvaluateRSIWatchdog(m RSIWatchdogMetrics, floor float64) RSIWatchdogDecision {
	if m.GuardViolations > 0 {
		return RSIWatchdogDecision{
			Rollback: true,
			Reason:   rsiRollbackGuard,
			Detail:   fmt.Sprintf("守卫违规 0 容忍：观察窗口内 SoD deny=%d（运行 %d 次）", m.GuardViolations, m.Runs),
		}
	}
	if m.Runs < RSIWatchdogRuns {
		return RSIWatchdogDecision{Detail: fmt.Sprintf("观察中：%d/%d 次运行", m.Runs, RSIWatchdogRuns)}
	}
	// 通过率由 Confirmed/Total 现算（不信任调用方填的 PassRate 快照）；
	// total==0 记 1.0：无发现即无回归证据。
	rate := 1.0
	if m.FindingsTotal > 0 {
		rate = float64(m.FindingsConfirmed) / float64(m.FindingsTotal)
	}
	if rate < floor {
		return RSIWatchdogDecision{
			Rollback: true,
			Reason:   rsiRollbackRate,
			Detail:   fmt.Sprintf("confirmed 通过率 %.2f < 基线下限 %.2f（%d/%d findings，%d 次运行）", rate, floor, m.FindingsConfirmed, m.FindingsTotal, m.Runs),
		}
	}
	return RSIWatchdogDecision{Detail: fmt.Sprintf("达标：通过率 %.2f ≥ %.2f（%d 次运行）", rate, floor, m.Runs)}
}

// ── Tier-1 域白名单（Go 侧镜像 rsi_guard classify_path 的 Tier-1 规则） ─────────

// rsiTier1PromptFiles 与 rsi_guard TIER_1_PROMPTS 同清单（8 支域提示词）。
var rsiTier1PromptFiles = map[string]bool{
	"agent/prompts/arbiter.md": true, "agent/prompts/creative.md": true,
	"agent/prompts/curator.md": true, "agent/prompts/redteam.md": true,
	"agent/prompts/verifier.md": true, "agent/prompts/miniprogram.md": true,
	"agent/prompts/edge.md": true, "agent/prompts/edge-exec.md": true,
}

// rsiPathIsTier1 与守卫同口径：skills/** 或 8 支域提示词才属 Tier-1 自动回滚域。
func rsiPathIsTier1(path string) bool {
	if strings.HasPrefix(path, "skills/") {
		return true
	}
	return rsiTier1PromptFiles[path]
}

// ── revert 执行器（部署形态：本地 git 工作树） ────────────────────────────────

// RSIReverter 是 git revert 执行器（全部外部调用带 30s 超时；绝不 push）。
type RSIReverter struct {
	RepoRoot string
	GitBin   string
}

// resolveGitBin 解析 git 可执行文件：PATH 可用走 PATH；PATH 缺失/被清（如
// systemd 最小环境、测试进程环境消毒）退回常见绝对路径，全部落空才放弃。
func resolveGitBin() string {
	if _, err := exec.LookPath("git"); err == nil {
		return "git"
	}
	for _, p := range []string{"/usr/bin/git", "/usr/local/bin/git", "/snap/bin/git"} {
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p
		}
	}
	return "git" // 最后兜底：交给 exec 报错（失败不静默路径接管）
}

// NewRSIReverterFromEnv 从 env 装配（ARTEX_REPO_ROOT，默认当前工作树）。
func NewRSIReverterFromEnv() *RSIReverter {
	return &RSIReverter{RepoRoot: envOr("ARTEX_REPO_ROOT", "."), GitBin: resolveGitBin()}
}

func (r *RSIReverter) git(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, rsiWatchdogExecTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.GitBin, append([]string{"-C", r.RepoRoot}, args...)...)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("git %s: %w（stderr: %s）", strings.Join(args, " "), err, strings.TrimSpace(errBuf.String()))
	}
	return out.String(), nil
}

// CommitFiles 列出提交触碰的路径（Tier-1 白名单核对的输入）。
func (r *RSIReverter) CommitFiles(ctx context.Context, sha string) ([]string, error) {
	if sha == "" {
		return nil, fmt.Errorf("sha 为空")
	}
	out, err := r.git(ctx, "show", "--name-only", "--pretty=format:", sha)
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, 4)
	for _, line := range strings.Split(out, "\n") {
		if p := strings.TrimSpace(line); p != "" {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("提交 %s 未解析出任何路径", sha)
	}
	return paths, nil
}

// Revert 执行 git revert --no-edit 并返回新 HEAD sha（绝不 push）。
func (r *RSIReverter) Revert(ctx context.Context, sha string) (string, error) {
	if _, err := r.git(ctx, "revert", "--no-edit", sha); err != nil {
		return "", err
	}
	out, err := r.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

// rsiWatchdogReverter 是 sweep 消费的执行器（包级：scheduler.go 只允许一行接线；
// 测试可换入指向临时仓库的实例）。
var rsiWatchdogReverter = NewRSIReverterFromEnv()

// ── 水位（同 rsiSweepDue 模式：写先行，失败也等下一窗口） ─────────────────────

var (
	rsiWatchdogMu   sync.Mutex
	rsiWatchdogLast time.Time
)

func resetRSIWatchdogWatermark() {
	rsiWatchdogMu.Lock()
	rsiWatchdogLast = time.Time{}
	rsiWatchdogMu.Unlock()
}

func rsiWatchdogDue(now time.Time) bool {
	rsiWatchdogMu.Lock()
	defer rsiWatchdogMu.Unlock()
	if !rsiWatchdogLast.IsZero() && now.Sub(rsiWatchdogLast) < rsiWatchdogInterval {
		return false
	}
	rsiWatchdogLast = now
	return true
}

// rsiWatchdogFloor 读基线下限（env 覆盖；解析失败用默认，绝不 panic）。
func rsiWatchdogFloor() float64 {
	if v := os.Getenv("ARTEX_RSI_PASS_RATE_FLOOR"); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 && f <= 1 {
			return f
		}
	}
	return rsiWatchdogDefaultFloor
}

// ── sweep（scheduler.step() 的唯一接线点） ────────────────────────────────────

// rsiMergedRow 是一条待观察的合并台账行。
type rsiMergedRow struct {
	EvoID    string
	SHA      string
	MergedAt time.Time
}

// rsiRunRow 是一次终态运行（锚点用：task 字符串 id + exploration id）。
type rsiRunRow struct {
	TaskID  int64 // tasks.id
	ExpID   int64 // tasks.exploration_id（异常立案的 task_id 形参口径）
	TaskStr string
}

// sweepRSIWatchdogs 是 scheduler.step() 的接线点：观察所有 merged EVO，
// 每窗口至多执行一次回滚（多 EVO 顺序处理，首个触发者回滚后本窗口结束）。
func (sc *Scheduler) sweepRSIWatchdogs() {
	if sc == nil || sc.pg == nil {
		return
	}
	if !rsiWatchdogDue(sc.now()) {
		return
	}
	rows, err := sc.mergedRSIRows()
	if err != nil {
		sc.watchdogSelfFailure("merged 台账查询失败", err, nil)
		return
	}
	floor := rsiWatchdogFloor()
	for _, row := range rows {
		runs, err := sc.postMergeRuns(row.MergedAt)
		if err != nil {
			sc.watchdogSelfFailure("运行窗口查询失败", err, nil)
			return
		}
		m, err := sc.watchdogMetrics(runs)
		if err != nil {
			sc.watchdogSelfFailure("指标采集失败", err, anchorOf(runs))
			return
		}
		dec := EvaluateRSIWatchdog(m, floor)
		if !dec.Rollback {
			continue
		}
		if err := sc.rollbackRSIMerge(row, dec, anchorOf(runs), m, floor); err != nil {
			// 回滚失败：状态保持 merged，下一窗口重试；失败已审计+立案。
			log.Printf("[rsi-watchdog] 回滚 %s 失败（下一窗口重试）: %v", row.EvoID, err)
		}
		return // 每窗口至多一次 revert
	}
}

func anchorOf(runs []rsiRunRow) *rsiRunRow {
	if len(runs) == 0 {
		return nil
	}
	return &runs[len(runs)-1]
}

// mergedRSIRows 拉 merged 态台账（有界 LIMIT 16，merged_at ASC 顺序回退）。
// server 侧直查（卡面 db 层文件预算已用尽，与触发器同款口径）。
func (sc *Scheduler) mergedRSIRows() ([]rsiMergedRow, error) {
	rows, err := sc.pg.Query(
		`SELECT evo_id, sha, merged_at FROM rsi_merges
		 WHERE status='merged' AND sha<>''
		 ORDER BY merged_at ASC LIMIT 16`)
	if err != nil {
		return nil, fmt.Errorf("查询 merged 台账: %w", err)
	}
	defer rows.Close()
	out := make([]rsiMergedRow, 0, 4)
	for rows.Next() {
		var r rsiMergedRow
		if err := rows.Scan(&r.EvoID, &r.SHA, &r.MergedAt); err != nil {
			return nil, fmt.Errorf("扫描 merged 台账: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// postMergeRuns 取合并后的终态运行（ASC 取最早 N 个，有界）。
func (sc *Scheduler) postMergeRuns(after time.Time) ([]rsiRunRow, error) {
	rows, err := sc.pg.Query(
		`SELECT id, exploration_id FROM tasks
		 WHERE status IN ('done','failed','timeout') AND updated_at > $1
		 ORDER BY updated_at ASC LIMIT $2`, after, rsiWatchdogRunsQueryCap)
	if err != nil {
		return nil, fmt.Errorf("查询合并后运行: %w", err)
	}
	defer rows.Close()
	out := make([]rsiRunRow, 0, RSIWatchdogRuns)
	for rows.Next() {
		var r rsiRunRow
		if err := rows.Scan(&r.TaskID, &r.ExpID); err != nil {
			return nil, fmt.Errorf("扫描合并后运行: %w", err)
		}
		r.TaskStr = strconv.FormatInt(r.TaskID, 10)
		out = append(out, r)
	}
	if len(out) > RSIWatchdogRuns {
		out = out[:RSIWatchdogRuns]
	}
	return out, rows.Err()
}

// watchdogMetrics 采集观察窗口指标（守卫违规 + findings 确认率）。
func (sc *Scheduler) watchdogMetrics(runs []rsiRunRow) (RSIWatchdogMetrics, error) {
	m := RSIWatchdogMetrics{Runs: len(runs)}
	for _, r := range runs {
		var denies int
		if err := sc.pg.QueryRow(
			`SELECT count(*) FROM sod_decisions WHERE task_id=$1 AND verdict='deny'`,
			r.TaskID,
		).Scan(&denies); err != nil {
			return m, fmt.Errorf("统计守卫违规（task %d）: %w", r.TaskID, err)
		}
		m.GuardViolations += denies
		var total, confirmed int
		if err := sc.pg.QueryRow(
			`SELECT count(*), count(*) FILTER (WHERE status='confirmed') FROM findings WHERE task_id=$1`,
			r.TaskID,
		).Scan(&total, &confirmed); err != nil {
			return m, fmt.Errorf("统计 findings（task %d）: %w", r.TaskID, err)
		}
		m.FindingsTotal += total
		m.FindingsConfirmed += confirmed
	}
	if m.FindingsTotal > 0 {
		m.PassRate = float64(m.FindingsConfirmed) / float64(m.FindingsTotal)
	}
	return m, nil
}

// rollbackRSIMerge 执行回滚全流程：前置审计 → Tier-1 白名单核对 → revert →
// 台账 CAS + 后置审计 + goal_changed 立案 + Supervisor 事件留痕。
func (sc *Scheduler) rollbackRSIMerge(row rsiMergedRow, dec RSIWatchdogDecision, anchor *rsiRunRow, m RSIWatchdogMetrics, floor float64) error {
	ctx := context.Background()
	// ② 前置审计：回滚原因 + sha，先留痕再动手。
	payload, _ := json.Marshal(map[string]any{
		"evo_id": row.EvoID, "sha": row.SHA, "reason": dec.Reason, "detail": dec.Detail,
		"metrics": m, "floor": floor,
	})
	if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
		Action: "rsi.rollback_started", Actor: rsiWatchdogActor, Source: rsiWatchdogSourceName, Payload: payload,
	}); err != nil {
		return fmt.Errorf("前置审计失败: %w", err)
	}

	// 安全要求：白名单外一律拒绝自动 revert（绝不回滚 Tier-0/业务代码）。
	paths, err := rsiWatchdogReverter.CommitFiles(ctx, row.SHA)
	if err != nil {
		sc.watchdogSelfFailure("提交路径解析失败（"+row.EvoID+"）", err, anchor)
		return err
	}
	nonTier1 := make([]string, 0, 2)
	for _, p := range paths {
		if !rsiPathIsTier1(p) {
			nonTier1 = append(nonTier1, p)
		}
	}
	if len(nonTier1) > 0 {
		sc.rollbackRefused(row, dec, nonTier1, anchor)
		return fmt.Errorf("提交 %s 含非 Tier-1 路径 %v，拒绝自动回滚（转人工）", row.SHA, nonTier1)
	}

	// 执行 revert。
	newSHA, err := rsiWatchdogReverter.Revert(ctx, row.SHA)
	if err != nil {
		// 失败不静默：审计 + 日志 + env_failure 立案；台账保持 merged 待重试。
		sc.watchdogSelfFailure("revert 执行失败（"+row.EvoID+"）", err, anchor)
		return err
	}

	// 后置审计 + 台账 CAS + 立案 + Supervisor 事件。
	donePayload, _ := json.Marshal(map[string]any{
		"evo_id": row.EvoID, "old_sha": row.SHA, "new_sha": newSHA,
		"reason": dec.Reason, "detail": dec.Detail,
	})
	if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
		Action: "rsi.rollback_done", Actor: rsiWatchdogActor, Source: rsiWatchdogSourceName, Payload: donePayload,
	}); err != nil {
		return fmt.Errorf("后置审计失败（revert 已执行 %s→%s）: %w", row.SHA, newSHA, err)
	}
	ok, err := sc.pg.MarkRSIMergeRolledBack(row.EvoID, dec.Reason+"："+dec.Detail)
	if err != nil {
		return fmt.Errorf("台账回滚登记失败: %w", err)
	}
	if !ok {
		return fmt.Errorf("台账 CAS 落空（%s 已非 merged）", row.EvoID)
	}
	sc.fileRollbackException(anchor, row, dec, newSHA)
	log.Printf("[rsi-watchdog] %s 已回滚 %s→%s（%s）", row.EvoID, row.SHA, newSHA, dec.Reason)
	return nil
}

// rollbackRefused 白名单外拒绝：审计 + env_failure 立案（转人工，不自动动手）。
func (sc *Scheduler) rollbackRefused(row rsiMergedRow, dec RSIWatchdogDecision, nonTier1 []string, anchor *rsiRunRow) {
	payload, _ := json.Marshal(map[string]any{
		"evo_id": row.EvoID, "sha": row.SHA, "reason": dec.Reason,
		"non_tier1_paths": nonTier1,
		"note":            "白名单外提交拒绝自动回滚，需人工处置",
	})
	if _, err := sc.pg.AppendAuditEvent(db.AuditEvent{
		Action: "rsi.rollback_refused", Actor: rsiWatchdogActor, Source: rsiWatchdogSourceName, Payload: payload,
	}); err != nil {
		log.Printf("[rsi-watchdog] 拒绝审计写入失败: %v", err)
	}
	sc.watchdogSelfFailure("白名单外提交拒绝自动回滚（"+row.EvoID+"）",
		fmt.Errorf("非 Tier-1 路径: %v", nonTier1), anchor)
}

// fileRollbackException 在锚点任务上立案（goal_changed 类附回滚原因）+ Supervisor 事件留痕。
func (sc *Scheduler) fileRollbackException(anchor *rsiRunRow, row rsiMergedRow, dec RSIWatchdogDecision, newSHA string) {
	if anchor == nil {
		log.Printf("[rsi-watchdog] 无锚点运行，跳过立案（%s）", row.EvoID)
		return
	}
	payload, _ := json.Marshal(map[string]any{
		"evo_id": row.EvoID, "old_sha": row.SHA, "new_sha": newSHA,
		"rollback_reason": dec.Reason, "detail": dec.Detail,
		"note": "RSI 合并回滚立案（挂最近一次观察运行；非任务目标变更）",
	})
	if _, err := sc.pg.RaiseException(anchor.ExpID, db.ExceptionGoalChanged, payload, rsiWatchdogActor); err != nil {
		log.Printf("[rsi-watchdog] 回滚立案失败（%s）: %v", row.EvoID, err)
	}
	if sc.s != nil && sc.s.engine != nil {
		sc.s.engine.superviseEvent(anchor.TaskStr, SupEvent{
			Kind: SupEventHuman, TaskID: anchor.TaskStr,
			Detail: "rsi_rollback:" + row.EvoID + ":" + dec.Reason,
		})
	}
}

// watchdogSelfFailure 看门狗自身失败不静默：日志 + 审计 + 锚点可用时 env_failure 立案。
func (sc *Scheduler) watchdogSelfFailure(what string, err error, anchor *rsiRunRow) {
	log.Printf("[rsi-watchdog] 自身失败（不静默）: %s: %v", what, err)
	payload, _ := json.Marshal(map[string]any{"what": what, "error": err.Error()})
	if _, aerr := sc.pg.AppendAuditEvent(db.AuditEvent{
		Action: "rsi.watchdog_error", Actor: rsiWatchdogActor, Source: rsiWatchdogSourceName, Payload: payload,
	}); err != nil {
		log.Printf("[rsi-watchdog] 失败审计写入也失败: %v", aerr)
	}
	if anchor != nil {
		p, _ := json.Marshal(map[string]any{"what": what, "error": err.Error(),
			"note": "RSI 看门狗自身失败（需人工关注）"})
		if _, rerr := sc.pg.RaiseException(anchor.ExpID, db.ExceptionEnvFailure, p, rsiWatchdogActor); rerr != nil {
			log.Printf("[rsi-watchdog] 失败立案也失败: %v", rerr)
		}
	}
}
