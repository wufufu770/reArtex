package db

import (
	"strings"
	"testing"
)

func strPtr(s string) *string { return &s }

// mkAutoExecTask 建一个最小任务并把行清干净（共享库卫生）。
func mkAutoExecTask(t *testing.T, d *DB, opts TaskCreateOptions) int64 {
	t.Helper()
	task, err := d.CreateTaskWithOptions("auto-exec 测试任务", "验证 AUTO 执行档落库", opts)
	if err != nil {
		t.Fatalf("创建任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	return task.ID
}

// TestAutoExecutionCreateDefaults 钉住创建面默认与锁定语义：
// 不传深度 = standard + mode=auto（等判定来写）；显式传深度 = 该档 +
// mode=manual（用户锁定）。显式传难度 = difficulty_mode=manual（C-01 既有
// 选项在 AUTO-05 后的锁定语义）。
func TestAutoExecutionCreateDefaults(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	// 默认腿：AUTO 起步形态。
	id := mkAutoExecTask(t, d, TaskCreateOptions{})
	got, err := d.GetTask(id)
	if err != nil || got == nil {
		t.Fatalf("读回: %v %+v", err, got)
	}
	if got.DifficultyMode != TaskAutoModeAuto {
		t.Fatalf("不传难度应 mode=auto: %s", got.DifficultyMode)
	}
	if got.ExecutionDepth != TaskExecutionDepthStandard || got.ExecutionDepthMode != TaskAutoModeAuto {
		t.Fatalf("默认深度 = %s/%s, want standard/auto", got.ExecutionDepth, got.ExecutionDepthMode)
	}
	if got.ExecutionTopology != TaskExecutionTopologyAuto || got.ResolvedTopology != TaskResolvedTopologySingle {
		t.Fatalf("创建拓扑 = %s/%s, want auto/single", got.ExecutionTopology, got.ResolvedTopology)
	}
	if got.AutoConfidence != 0 || got.AutoFallback || got.AutoDecidedAt != nil {
		t.Fatalf("判定面应全空: conf=%v fb=%v at=%v", got.AutoConfidence, got.AutoFallback, got.AutoDecidedAt)
	}
	if s := strings.TrimSpace(string(got.AutoReason)); s != "" && s != "{}" && s != "null" {
		t.Fatalf("初始 auto_reason 应为空对象语义: %s", s)
	}

	// 锁定腿：显式深度与显式难度都翻 manual。
	deep := TaskExecutionDepthDeep
	id2 := mkAutoExecTask(t, d, TaskCreateOptions{Difficulty: strPtr(TaskDifficultyExpert), ExecutionDepth: &deep})
	got2, _ := d.GetTask(id2)
	if got2.Difficulty != TaskDifficultyExpert || got2.DifficultyMode != TaskAutoModeManual {
		t.Fatalf("显式难度 = %s/%s, want expert/manual", got2.Difficulty, got2.DifficultyMode)
	}
	if got2.ExecutionDepth != TaskExecutionDepthDeep || got2.ExecutionDepthMode != TaskAutoModeManual {
		t.Fatalf("显式深度 = %s/%s, want deep/manual", got2.ExecutionDepth, got2.ExecutionDepthMode)
	}

	// 非法深度拒绝，不留半截任务。
	if _, err := d.CreateTaskWithOptions("x", "y", TaskCreateOptions{ExecutionDepth: strPtr("exhaustive")}); err == nil {
		t.Fatal("非法深度应被拒绝")
	}
}

// TestApplyTaskAutoDecisionPersists 钉住判定落库：单条 UPDATE 同版本写齐
// 判定面（depth/topology/resolved/confidence/reason/fallback/decided_at）；
// manual 锁定不被改写（难度锁定腿 + 深度锁定腿）；任务不存在返回 nil,nil。
func TestApplyTaskAutoDecisionPersists(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	// auto 腿：回退判定整体落库可读。
	id := mkAutoExecTask(t, d, TaskCreateOptions{})
	dec := AutoFallbackDecision("模型 JSON 解析失败")
	applied, err := d.ApplyTaskAutoDecision(id, dec)
	if err != nil || applied == nil {
		t.Fatalf("落库: %v %+v", err, applied)
	}
	if applied.ExecutionDepth != TaskExecutionDepthStandard || !applied.AutoFallback {
		t.Fatalf("判定落库读回: depth=%s fb=%v", applied.ExecutionDepth, applied.AutoFallback)
	}
	if applied.AutoDecidedAt == nil {
		t.Fatal("auto_decided_at 应被写为 now()")
	}
	if !strings.Contains(string(applied.AutoReason), "模型 JSON 解析失败") {
		t.Fatalf("auto_reason 未携带 rationale: %s", applied.AutoReason)
	}
	if applied.ResolvedTopology != TaskResolvedTopologySingle {
		t.Fatalf("resolved = %s, want single", applied.ResolvedTopology)
	}
	// delegated 直写 resolved。置信取 0.75（REAL 列存 float32：0.9 这类
	// 十进制值读回有尾差 0.89999997…，断言必须用二进制精确可表示值，
	// 生产侧比较同理按精度语义）。
	decDelegated := AutoDecision{Difficulty: TaskDifficultyHard, ExecutionDepth: TaskExecutionDepthDeep,
		ExecutionTopology: TaskExecutionTopologyDelegated, Confidence: 0.75,
		Rationale: "两条独立分支", Fallback: false}
	applied2, err := d.ApplyTaskAutoDecision(id, decDelegated)
	if err != nil {
		t.Fatalf("第二次判定: %v", err)
	}
	if applied2.ResolvedTopology != TaskResolvedTopologyDelegated || applied2.ExecutionTopology != TaskExecutionTopologyDelegated {
		t.Fatalf("delegated 未落: %s/%s", applied2.ExecutionTopology, applied2.ResolvedTopology)
	}
	if applied2.AutoFallback || applied2.AutoConfidence != 0.75 {
		t.Fatalf("判定面被上次回退污染: fb=%v conf=%v", applied2.AutoFallback, applied2.AutoConfidence)
	}

	// 锁定腿①：难度 manual 时不被判定改写（深度照常更新）。
	id2 := mkAutoExecTask(t, d, TaskCreateOptions{Difficulty: strPtr(TaskDifficultyExpert)})
	locked, err := d.ApplyTaskAutoDecision(id2, decDelegated)
	if err != nil {
		t.Fatalf("锁定腿判定: %v", err)
	}
	if locked.Difficulty != TaskDifficultyExpert {
		t.Fatalf("manual 锁定难度被判定改写: %s（AUTO-03 第 6 步违规）", locked.Difficulty)
	}
	if locked.ExecutionDepth != TaskExecutionDepthDeep {
		t.Fatalf("深度未被更新: %s", locked.ExecutionDepth)
	}

	// 锁定腿②：深度 manual 时不被判定改写。
	deep := TaskExecutionDepthComprehensive
	id3 := mkAutoExecTask(t, d, TaskCreateOptions{ExecutionDepth: &deep})
	locked2, err := d.ApplyTaskAutoDecision(id3, decDelegated)
	if err != nil {
		t.Fatalf("深度锁定腿: %v", err)
	}
	if locked2.ExecutionDepth != TaskExecutionDepthComprehensive {
		t.Fatalf("manual 锁定深度被判定改写: %s", locked2.ExecutionDepth)
	}

	// 非法判定先于 SQL 拒绝。
	if _, err := d.ApplyTaskAutoDecision(id, AutoDecision{Difficulty: "extreme",
		ExecutionDepth: TaskExecutionDepthStandard, ExecutionTopology: TaskExecutionTopologySingle,
		Rationale: "x"}); err == nil {
		t.Fatal("非法判定应被拒绝")
	}
	// 任务不存在：nil, nil 不报错。
	if t404, err := d.ApplyTaskAutoDecision(999999999, dec); t404 != nil || err != nil {
		t.Fatalf("不存在任务应 nil,nil: %+v %v", t404, err)
	}
}

// TestUpdateTaskFlipsAutoModeToManual 钉住 patch 锁定语义：显式改难度/
// 深度即翻 manual；不改不动 mode；非法深度拒绝。
func TestUpdateTaskFlipsAutoModeToManual(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()
	id := mkAutoExecTask(t, d, TaskCreateOptions{})

	easy := TaskDifficultyEasy
	got, err := d.UpdateTask(id, TaskPatch{Difficulty: &easy})
	if err != nil {
		t.Fatalf("patch 难度: %v", err)
	}
	if got.Difficulty != TaskDifficultyEasy || got.DifficultyMode != TaskAutoModeManual {
		t.Fatalf("改难度应翻 manual: %s/%s", got.Difficulty, got.DifficultyMode)
	}
	quick := TaskExecutionDepthQuick
	got, err = d.UpdateTask(id, TaskPatch{ExecutionDepth: &quick})
	if err != nil {
		t.Fatalf("patch 深度: %v", err)
	}
	if got.ExecutionDepth != TaskExecutionDepthQuick || got.ExecutionDepthMode != TaskAutoModeManual {
		t.Fatalf("改深度应翻 manual: %s/%s", got.ExecutionDepth, got.ExecutionDepthMode)
	}
	if _, err := d.UpdateTask(id, TaskPatch{ExecutionDepth: strPtr("exhaustive")}); err == nil {
		t.Fatal("非法深度 patch 应被拒绝")
	}
}

// TestAutoExecutionConstraintsLanded 钉住 CHECK 约束真的在列上（绕过 Go
// 校验直写 SQL 也必须被库拦——DB 是最后一道）。
func TestAutoExecutionConstraintsLanded(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()
	if err := d.EnsureAutoExecutionSchema(); err != nil {
		t.Fatalf("应用迁移: %v", err)
	}
	id := mkAutoExecTask(t, d, TaskCreateOptions{})
	for tc, sqlText := range map[string]string{
		"depth 非法值":     `UPDATE tasks SET execution_depth='exhaustive' WHERE id=$1`,
		"topology 非法值":  `UPDATE tasks SET execution_topology='swarm' WHERE id=$1`,
		"resolved 非法值":  `UPDATE tasks SET resolved_topology='delegated ' WHERE id=$1`,
		"mode 非法值":      `UPDATE tasks SET difficulty_mode='llm' WHERE id=$1`,
		"resolved=auto": `UPDATE tasks SET resolved_topology='auto' WHERE id=$1`,
	} {
		if _, err := d.Exec(sqlText, id); err == nil {
			t.Fatalf("%s: CHECK 约束未拦（约束没落库）", tc)
		}
	}
}
