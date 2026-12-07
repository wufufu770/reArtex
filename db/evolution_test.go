package db

// CRSI-05（4.2 推荐 PostgreSQL 表）SIM 主账本存储层验收。
//
// 五表 DDL 是卡面 SQL 逐字（schema_evolution.sql）；本测试钉：幂等应用、
// run 建/读回环（status 默认 queued+UNIQUE run_key）、problem 按 key 幂等
// upsert（默认 open）、attempt UNIQUE(run,round,candidate)、trial 的
// partition CHECK 与七元组 UNIQUE、lineage 的 relation CHECK 与三元组 UNIQUE。
// 共享库纪律：run_key 带纳秒 marker，清理按 FK 依赖序删。

import (
	"database/sql"
	"fmt"
	"testing"
	"time"
)

// nid 把 int64 收成可空 FK 传参（0 值=NULL）。
func nid(id int64) sql.NullInt64 {
	if id <= 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: id, Valid: true}
}

func TestEvolutionSchemaAndStore(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	// ① 幂等：连应用两次不炸。
	if err := d.EnsureEvolutionSchema(); err != nil {
		t.Fatalf("应用 evolution schema: %v", err)
	}
	if err := d.EnsureEvolutionSchema(); err != nil {
		t.Fatalf("二次应用应幂等: %v", err)
	}

	marker := fmt.Sprintf("crsi05-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM evolution_eval_trials WHERE run_id IN (SELECT id FROM evolution_runs WHERE run_key=$1)`, marker)
		_, _ = d.Exec(`DELETE FROM evolution_lineage WHERE attempt_id IN (SELECT id FROM evolution_attempts WHERE run_id IN (SELECT id FROM evolution_runs WHERE run_key=$1))`, marker)
		_, _ = d.Exec(`DELETE FROM evolution_attempts WHERE run_id IN (SELECT id FROM evolution_runs WHERE run_key=$1)`, marker)
		_, _ = d.Exec(`DELETE FROM evolution_problems WHERE problem_key=$1`, marker)
		_, _ = d.Exec(`DELETE FROM evolution_runs WHERE run_key=$1`, marker)
	})

	// ② run 建读回环：status 空串落默认 queued；字段逐个回读。
	runID, err := d.CreateEvolutionRun(&EvolutionRun{
		RunKey: marker, Mode: EvolutionModeSource, Domain: "pentest-web",
		BaseHarnessSHA: "sha-base", IncumbentHarnessSHA: "sha-inc",
		PolicyModel: "glm-5.3", ContractVersion: "cc-v1",
	})
	if err != nil {
		t.Fatalf("建 run: %v", err)
	}
	got, err := d.GetEvolutionRun(marker)
	if err != nil || got == nil {
		t.Fatalf("读回 run: %v %v", got, err)
	}
	if got.Status != EvolutionRunQueued {
		t.Fatalf("status 应默认 queued, got %q", got.Status)
	}
	if got.Mode != EvolutionModeSource || got.Domain != "pentest-web" || got.PolicyModel != "glm-5.3" {
		t.Fatalf("run 字段回读漂移: %+v", got)
	}
	if _, err := d.CreateEvolutionRun(&EvolutionRun{RunKey: marker, Mode: EvolutionModeSource, Domain: "x",
		BaseHarnessSHA: "a", IncumbentHarnessSHA: "b", PolicyModel: "m", ContractVersion: "c"}); err == nil {
		t.Fatalf("run_key UNIQUE 应拒重复")
	}
	// 不存在返回 nil,nil（不是错误）。
	if missing, err := d.GetEvolutionRun(marker + "-missing"); err != nil || missing != nil {
		t.Fatalf("不存在 run 应 nil,nil: %v %v", missing, err)
	}

	// ③ problem 按 key 幂等 upsert（默认 open）。
	pid, err := d.UpsertEvolutionProblem(marker, "重复空转", "工具组排序", "loop_efficiency", nid(runID))
	if err != nil {
		t.Fatalf("建 problem: %v", err)
	}
	pid2, err := d.UpsertEvolutionProblem(marker, "重复空转(改名)", "工具组排序", "loop_efficiency", nid(runID))
	if err != nil || pid2 != pid {
		t.Fatalf("problem upsert 应幂等同 id: %d vs %d %v", pid, pid2, err)
	}
	var status string
	if err := d.QueryRow(`SELECT status FROM evolution_problems WHERE id=$1`, pid).Scan(&status); err != nil || status != "open" {
		t.Fatalf("problem status 应默认 open: %q %v", status, err)
	}

	// ④ attempt：UNIQUE(run,round,candidate)。
	attemptID, err := d.CreateEvolutionAttempt(runID, nid(pid), 1, 1, "sha-base", "重排工具组")
	if err != nil {
		t.Fatalf("建 attempt: %v", err)
	}
	if _, err := d.CreateEvolutionAttempt(runID, nid(pid), 1, 1, "sha-base", "重复候选号"); err == nil {
		t.Fatalf("attempt UNIQUE(run,round,candidate) 应拒重复")
	}

	// ⑤ eval trial：partition CHECK + 七元组 UNIQUE + evaluator_version 必填。
	trialID, err := d.CreateEvolutionEvalTrial(runID, nid(attemptID), "suite-1", "evolve", "task-1", "glm-5.3", "sha-base", "eval-v1", true)
	if err != nil {
		t.Fatalf("建 trial: %v", err)
	}
	if _, err := d.CreateEvolutionEvalTrial(runID, nid(attemptID), "suite-1", "evolve", "task-2", "glm-5.3", "sha-base", "", true); err == nil {
		t.Fatalf("trial 缺 evaluator_version 应拒")
	}
	if _, err := d.CreateEvolutionEvalTrial(runID, nid(attemptID), "suite-1", "bogus", "task-2", "glm-5.3", "sha-base", "eval-v1", true); err == nil {
		t.Fatalf("partition CHECK 应拒 bogus")
	}
	if _, err := d.CreateEvolutionEvalTrial(runID, nid(attemptID), "suite-1", "evolve", "task-1", "glm-5.3", "sha-base", "eval-v1", true); err == nil {
		t.Fatalf("trial 七元组 UNIQUE 应拒重复")
	}

	// ⑥ lineage：relation CHECK + 三元组 UNIQUE。
	if _, err := d.CreateEvolutionLineage("sha-base", "sha-cand", nid(attemptID), "candidate"); err != nil {
		t.Fatalf("建 lineage: %v", err)
	}
	if _, err := d.CreateEvolutionLineage("sha-base", "sha-cand", nid(attemptID), "candidate"); err == nil {
		t.Fatalf("lineage 三元组 UNIQUE 应拒重复")
	}
	if _, err := d.CreateEvolutionLineage("sha-a", "sha-b", nid(attemptID), "bogus"); err == nil {
		t.Fatalf("lineage relation CHECK 应拒 bogus")
	}
	_ = trialID
}
