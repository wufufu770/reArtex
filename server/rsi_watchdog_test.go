package server

// D-15-W3 RSI 看门狗单测（0.15.167）。
// 卡面四路径：① 3 次运行指标达标不回滚；② 守卫违规立即回滚（0 容忍）；
// ③ 通过率跌破回滚（判定矩阵）；④ 回滚审计（前后双留痕）+ goal_changed 立案。
// 共享派生库纪律：postMergeRuns 全局取最早 3 个终态任务——merged_at 锚定
// now()-3s，先行测试的终态任务（更新时间更早）被排除在观察窗外。

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ── ① 判定矩阵（纯函数，含通过率跌破路径） ────────────────────────────────────

func TestRSIWatchdogDecisionMatrix(t *testing.T) {
	const floor = 0.6
	cases := []struct {
		name    string
		m       RSIWatchdogMetrics
		wantRB  bool
		wantWhy string
	}{
		{"达标不回滚", RSIWatchdogMetrics{Runs: 3, FindingsTotal: 6, FindingsConfirmed: 5}, false, ""},
		{"通过率跌破回滚", RSIWatchdogMetrics{Runs: 3, FindingsTotal: 4, FindingsConfirmed: 1}, true, rsiRollbackRate},
		{"守卫违规立即回滚（次数不足也回滚）", RSIWatchdogMetrics{Runs: 1, GuardViolations: 1}, true, rsiRollbackGuard},
		{"守卫违规压倒达标率", RSIWatchdogMetrics{Runs: 3, FindingsTotal: 6, FindingsConfirmed: 6, GuardViolations: 2}, true, rsiRollbackGuard},
		{"次数不足只观察", RSIWatchdogMetrics{Runs: 2}, false, ""},
		{"零发现无回归证据不回滚", RSIWatchdogMetrics{Runs: 3}, false, ""},
		{"通过率恰在下限不回滚", RSIWatchdogMetrics{Runs: 3, FindingsTotal: 5, FindingsConfirmed: 3}, false, ""}, // 0.6 == floor
	}
	for _, c := range cases {
		got := EvaluateRSIWatchdog(c.m, floor)
		if got.Rollback != c.wantRB || got.Reason != c.wantWhy {
			t.Fatalf("%s: got %+v want rollback=%v reason=%q", c.name, got, c.wantRB, c.wantWhy)
		}
	}
	if d := EvaluateRSIWatchdog(RSIWatchdogMetrics{Runs: 2}, floor); !strings.Contains(d.Detail, "2/3") {
		t.Fatalf("观察中 Detail 应含进度: %q", d.Detail)
	}
}

// ── ② Tier-1 白名单（与 rsi_guard 同口径镜像） ────────────────────────────────

func TestRSIWatchdogTier1Whitelist(t *testing.T) {
	yes := []string{"skills/demo/SKILL.md", "skills/a/b/c.md", "agent/prompts/arbiter.md", "agent/prompts/edge-exec.md"}
	no := []string{"agent/prompts/policy-gate.md", "agent/prompts/intent-normalizer.md", // Tier-2
		"server/main.go", "guard/g.go", "scripts/rsi_guard.py", "", "skillsuffix/x.md"}
	for _, p := range yes {
		if !rsiPathIsTier1(p) {
			t.Fatalf("%q 应属 Tier-1", p)
		}
	}
	for _, p := range no {
		if rsiPathIsTier1(p) {
			t.Fatalf("%q 不得属 Tier-1", p)
		}
	}
}

// ── git 夹具：临时仓库 + Tier-1 提交，返回执行器与该提交 sha ─────────────────

func rsiGitFixture(t *testing.T) (*RSIReverter, string) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		cmd := exec.Command(resolveGitBin(), append([]string{"-C", dir}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("init")
	run("config", "user.email", "watchdog@test")
	run("config", "user.name", "watchdog-test")
	if err := os.MkdirAll(filepath.Join(dir, "skills", "demo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "skills", "demo", "SKILL.md"), []byte("# demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-m", "feat: evo tier1 change")
	sha := strings.TrimSpace(run("rev-parse", "HEAD"))
	return &RSIReverter{RepoRoot: dir, GitBin: resolveGitBin()}, sha
}

func TestRSIWatchdogReverterCommitFilesAndRevert(t *testing.T) {
	rev, sha := rsiGitFixture(t)
	ctx := context.Background()

	paths, err := rev.CommitFiles(ctx, sha)
	if err != nil || len(paths) != 1 || paths[0] != "skills/demo/SKILL.md" {
		t.Fatalf("CommitFiles: paths=%v err=%v", paths, err)
	}
	for _, p := range paths {
		if !rsiPathIsTier1(p) {
			t.Fatalf("夹具提交应全 Tier-1: %s", p)
		}
	}
	newSHA, err := rev.Revert(ctx, sha)
	if err != nil || newSHA == "" || newSHA == sha {
		t.Fatalf("Revert: newSHA=%q err=%v", newSHA, err)
	}
	// 非 git 仓库执行失败不静默（错误带 stderr）。
	bad := &RSIReverter{RepoRoot: filepath.Join(t.TempDir(), "nope"), GitBin: "git"}
	if _, err := bad.CommitFiles(ctx, sha); err == nil {
		t.Fatal("无效仓库必须报错")
	}
}

// ── DB sweep 夹具 ────────────────────────────────────────────────────────────

// rsiWatchdogFixture 建 merged 台账行（merged_at=now()-3s 隔离先行测试）+ N 个终态运行，
// 返回锚点（最近一次运行）任务的 exploration id。前置：把其他用例（如 gate 登记）
// 遗留的 merged 行关闭——它们的 sha 不在本用例临时仓库里，且 merged_at 更早会
// 占据 ASC 队首吞噬回滚窗口（同套件顺序安全：断言已在其自身用例内完成）。
func rsiWatchdogFixture(t *testing.T, f *exceptionCenterFixture, evoID, sha string, runs int, findingsConfirmed, findingsTotal int) int64 {
	t.Helper()
	if err := f.pg.EnsureRSIMergesSchema(); err != nil { // 断言先于首轮 sweep 时需显式建表
		t.Fatalf("应用 rsi_merges schema: %v", err)
	}
	if _, err := f.pg.Exec(
		`UPDATE rsi_merges SET status='rolled_back', rollback_reason='watchdog-fixture-cleanup'
		 WHERE status='merged' AND evo_id<>$1`,
		evoID,
	); err != nil {
		t.Fatalf("清理其他 merged 行: %v", err)
	}
	if _, err := f.pg.Exec(
		`INSERT INTO rsi_merges (evo_id, sha, status, merged_at, merged_by)
		 VALUES ($1, $2, 'merged', now() - interval '3 seconds', 'fixture')`,
		evoID, sha,
	); err != nil {
		t.Fatalf("插 merged 台账: %v", err)
	}
	inserted, confirmed := 0, 0
	lastExp := int64(0)
	for i := 0; i < runs; i++ {
		fx := f
		if i > 0 {
			fx = newExceptionCenterFixture(t, fmt.Sprintf("看门狗运行%d-%s", i, evoID), "验证看门狗")
		}
		lastExp = fx.task.ExpID
		if _, err := fx.pg.Exec(
			`UPDATE tasks SET status='done', updated_at=now() WHERE id=$1`, fx.task.ID,
		); err != nil {
			t.Fatalf("置终态: %v", err)
		}
		if inserted >= findingsTotal {
			continue
		}
		st := "pending"
		if confirmed < findingsConfirmed {
			st = "confirmed"
			confirmed++
		}
		if _, err := fx.pg.Exec(
			`INSERT INTO findings (task_id, status) VALUES ($1, $2)`, fx.task.ID, st,
		); err != nil {
			t.Fatalf("插 finding: %v", err)
		}
		inserted++
	}
	return lastExp
}

func rsiAuditCountByEvo(t *testing.T, f *exceptionCenterFixture, action, evoID string) int {
	t.Helper()
	var n int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM audit_events WHERE action=$1 AND payload::jsonb->>'evo_id'=$2`,
		action, evoID,
	).Scan(&n); err != nil {
		t.Fatalf("查审计 %s: %v", action, err)
	}
	return n
}

// ── ③+④ 守卫违规立即回滚 + 前后双审计 + goal_changed 立案 ────────────────────

func TestRSIWatchdogSweepGuardViolationRollsBack(t *testing.T) {
	resetRSIWatchdogWatermark()
	t.Cleanup(resetRSIWatchdogWatermark)
	f := newExceptionCenterFixture(t, "看门狗-守卫违规", "验证 0 容忍回滚")
	rev, sha := rsiGitFixture(t)
	old := rsiWatchdogReverter
	rsiWatchdogReverter = rev
	t.Cleanup(func() { rsiWatchdogReverter = old })

	evoID := "EVO-20990101-101"
	anchorExp := rsiWatchdogFixture(t, f, evoID, sha, 3, 0, 0)
	// 运行 1 上一条 deny（0 容忍线）。
	if _, err := f.pg.Exec(
		`INSERT INTO sod_decisions (task_id, verdict, reason_code) VALUES
		 ((SELECT id FROM tasks WHERE exploration_id=$1), 'deny', 'test_deny')`,
		f.task.ExpID,
	); err != nil {
		t.Fatalf("插 deny: %v", err)
	}

	sc := &Scheduler{s: f.server, pg: f.server.m.pg, now: time.Now}
	// 复位后立即手动 sweep：fixture 的后台调度器每 5s tick 一次 step()，其中的
	// sweepRSIWatchdogs 与本调用共享包级 10min 水位——后台 tick 若落在「merged
	// 已插、deny 未插」的窗口里会先消费水位（此时无守卫违规=不回滚），手动调用
	// 就会 not-due 空跑（启动期 DDL 时序漂移即可触发的竞态）。复位放在 deny 插入
	// 之后：此后即便被后台 tick 抢跑，它看到的也是完整现场（deny 在）→ 回滚照样
	// 发生，断言不受交错影响。
	resetRSIWatchdogWatermark()
	sc.sweepRSIWatchdogs()

	var status, reason string
	if err := f.pg.QueryRow(
		`SELECT status, rollback_reason FROM rsi_merges WHERE evo_id=$1`, evoID,
	).Scan(&status, &reason); err != nil {
		t.Fatalf("台账行: %v", err)
	}
	if status != "rolled_back" || !strings.Contains(reason, rsiRollbackGuard) {
		t.Fatalf("应回滚且原因守卫违规: status=%s reason=%q", status, reason)
	}
	if n := rsiAuditCountByEvo(t, f, "rsi.rollback_started", evoID); n != 1 {
		t.Fatalf("前置审计应恰 1: %d", n)
	}
	if n := rsiAuditCountByEvo(t, f, "rsi.rollback_done", evoID); n != 1 {
		t.Fatalf("后置审计应恰 1: %d", n)
	}
	var newSHA string
	if err := f.pg.QueryRow(
		`SELECT payload::jsonb->>'new_sha' FROM audit_events
		 WHERE action='rsi.rollback_done' AND payload::jsonb->>'evo_id'=$1`, evoID,
	).Scan(&newSHA); err != nil || newSHA == "" || newSHA == sha {
		t.Fatalf("后置审计应含新 sha: %q err=%v", newSHA, err)
	}
	// goal_changed 立案挂在锚点任务（最近一次运行 = 第 3 个 fixture）上，附回滚原因。
	var exceptions int
	if err := f.pg.QueryRow(
		`SELECT count(*) FROM exceptions WHERE task_id=$1 AND kind='goal_changed'
		 AND payload::jsonb->>'evo_id'=$2`,
		anchorExp, evoID,
	).Scan(&exceptions); err != nil {
		t.Fatal(err)
	}
	if exceptions != 1 {
		t.Fatalf("goal_changed 立案应恰 1: %d", exceptions)
	}
	// 水位内重复 sweep：不重复回滚（CAS + 水位双保险）。
	sc.sweepRSIWatchdogs()
	if n := rsiAuditCountByEvo(t, f, "rsi.rollback_started", evoID); n != 1 {
		t.Fatalf("水位内不得重复回滚: %d", n)
	}
}

// ── ① 达标不回滚（DB 级） ────────────────────────────────────────────────────

func TestRSIWatchdogSweepHealthyKeepsMerged(t *testing.T) {
	resetRSIWatchdogWatermark()
	t.Cleanup(resetRSIWatchdogWatermark)
	f := newExceptionCenterFixture(t, "看门狗-达标", "验证达标不动")
	rev, sha := rsiGitFixture(t)
	old := rsiWatchdogReverter
	rsiWatchdogReverter = rev
	t.Cleanup(func() { rsiWatchdogReverter = old })

	evoID := "EVO-20990101-102"
	rsiWatchdogFixture(t, f, evoID, sha, 3, 2, 2) // 通过率 1.0 ≥ 0.6

	sc := &Scheduler{s: f.server, pg: f.server.m.pg, now: time.Now}
	// 同上：复位水位再手动 sweep，避开后台 tick 抢跑消费水位的竞态。
	resetRSIWatchdogWatermark()
	sc.sweepRSIWatchdogs()

	var status string
	if err := f.pg.QueryRow(
		`SELECT status FROM rsi_merges WHERE evo_id=$1`, evoID,
	).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "merged" {
		t.Fatalf("达标必须保持 merged: %s", status)
	}
	if n := rsiAuditCountByEvo(t, f, "rsi.rollback_started", evoID); n != 0 {
		t.Fatalf("达标不得有回滚审计: %d", n)
	}
}
