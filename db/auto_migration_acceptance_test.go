package db

// AUTO-36（12.1 老任务迁移）验收层。迁移语义本体是 AUTO-05 交付的
// （db/schema_auto_execution.sql + ApplyTaskAutoDecision 的 CASE 保护，
// 0.17.10），本文件按卡面五条逐条对账钉住，生产面零改动：
//
//   卡面第 1 条（老任务标 manual 不被重算）→ TestAutoMigrationLegacyStamping：
//     共享库上让「老行先于迁移存在」真实发生——丢九列还原 pre-upgrade 形状
//     →裸插老行→新连接池 Open 重跑 DDL（ADD COLUMN DEFAULT 'manual' 存量
//     标 manual → SET DEFAULT 'auto' 新任务走 AUTO）→老行判定越不过锁。
//   卡面第 2 条（新任务默认 auto）→ 同测迁移后新任务腿 + 既有
//     TestAutoExecutionCreateDefaults。
//   卡面第 3 条（老 execution_mode 明确设置保留；未设置按难度+深度解析）
//     → TestAutoMigrationExecutionModePreserved。
//   卡面第 4 条（老绑定保留、resolved_topology 与 task binding 建好）
//     → TestAutoMigrationTopologyBindingCompat。
//   卡面第 5 条（老 L1/L2/L3 run profile 不自动转换）→
//     TestAutoMigrationProfileNotConverted。
//
// 共享库卫生：所有行带 am36 标记，t.Cleanup 逆序清（先任务后 exploration/
// profile）。丢列只发生在本测窗口内——每个测试各自 Open 新池且 Open 期
// 无条件补 schema，本测若中断，下一个测试的 Open 也会把列补回（自愈）。

import (
	"testing"
)

// am36DropAutoColumns 把 tasks 还原到 AUTO-05 落列前的形状（仅测试窗口内）。
// idx_tasks_auto_topology 依赖 resolved_topology 必须先丢；单列 CHECK 约束
// 随列自动消失。
func am36DropAutoColumns(t *testing.T, d *DB) {
	t.Helper()
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS idx_tasks_auto_topology`,
		`ALTER TABLE tasks DROP COLUMN IF EXISTS difficulty_mode,
			DROP COLUMN IF EXISTS execution_depth,
			DROP COLUMN IF EXISTS execution_depth_mode,
			DROP COLUMN IF EXISTS execution_topology,
			DROP COLUMN IF EXISTS resolved_topology,
			DROP COLUMN IF EXISTS auto_confidence,
			DROP COLUMN IF EXISTS auto_reason,
			DROP COLUMN IF EXISTS auto_decided_at,
			DROP COLUMN IF EXISTS auto_fallback`,
	} {
		if _, err := d.Exec(stmt); err != nil {
			t.Fatalf("还原 pre-upgrade 形状: %v", err)
		}
	}
}

// TestAutoMigrationLegacyStamping 卡面第 1+2 条：升级前已存在的老任务
// （difficulty 非空）首落列标 manual 且判定越不过锁；迁移之后的新任务
// 默认 auto×2 + 拓扑 auto/resolved single。
func TestAutoMigrationLegacyStamping(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	// ① 还原 pre-upgrade：AUTO 执行档九列不存在（迁移还没跑过）。
	am36DropAutoColumns(t, d)

	// ② 老行：AUTO-05 之前创建的任务，显式难度 expert，独立 exploration
	//（exploration_id NOT NULL+UNIQUE+FK，裸插必须有真行）。
	expID, err := d.CreateExploration("am36-legacy 迁移探查", "老任务迁移验收")
	if err != nil {
		t.Fatalf("建 exploration: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	var legacyID int64
	if err := d.QueryRow(`INSERT INTO tasks (name, description, goal, exploration_id, difficulty)
		VALUES ('am36-legacy', 'AUTO-05 之前的老任务', '老任务迁移验收', $1, 'expert')
		RETURNING id`, expID).Scan(&legacyID); err != nil {
		t.Fatalf("插老行: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(legacyID) })

	// ③ 新连接池重跑迁移（Open 期启动迁移序：ADD DEFAULT 'manual' →
	// SET DEFAULT 'auto'），对存量行只动列默认不 UPDATE 行。
	d2, err := Open(testDSN(t))
	if err != nil {
		t.Fatalf("迁移连接: %v", err)
	}
	defer d2.Close()

	legacy, err := d2.GetTask(legacyID)
	if err != nil || legacy == nil {
		t.Fatalf("读老行: %v %+v", err, legacy)
	}
	if legacy.Difficulty != TaskDifficultyExpert || legacy.DifficultyMode != TaskAutoModeManual {
		t.Fatalf("老行难度 = %s/%s, want expert/manual（存量不得被翻成 auto）",
			legacy.Difficulty, legacy.DifficultyMode)
	}
	if legacy.ExecutionDepthMode != TaskAutoModeManual || legacy.ExecutionDepth != TaskExecutionDepthStandard {
		t.Fatalf("老行深度 = %s/%s, want manual/standard（存量统一默认档）",
			legacy.ExecutionDepthMode, legacy.ExecutionDepth)
	}
	if legacy.ExecutionTopology != TaskExecutionTopologyAuto || legacy.ResolvedTopology != TaskResolvedTopologySingle {
		t.Fatalf("老行拓扑 = %s/%s, want auto/single（不派生语义）",
			legacy.ExecutionTopology, legacy.ResolvedTopology)
	}

	// 不被 AUTO 重算：判定来了也越不过存量 manual 锁（难度+深度双保护）。
	dec := AutoDecision{Difficulty: TaskDifficultyHard, ExecutionDepth: TaskExecutionDepthDeep,
		ExecutionTopology: TaskExecutionTopologyDelegated, Confidence: 0.75,
		Rationale: "迁移后判定", Fallback: true}
	locked, err := d2.ApplyTaskAutoDecision(legacyID, dec)
	if err != nil || locked == nil {
		t.Fatalf("老行判定: %v %+v", err, locked)
	}
	if locked.Difficulty != TaskDifficultyExpert {
		t.Fatalf("老行难度被判定改写: %s（12.1 第 1 条违规）", locked.Difficulty)
	}
	if locked.ExecutionDepth != TaskExecutionDepthStandard {
		t.Fatalf("老行深度被判定改写: %s", locked.ExecutionDepth)
	}
	if locked.ResolvedTopology != TaskResolvedTopologyDelegated {
		t.Fatalf("拓扑直写未落: %s, want delegated", locked.ResolvedTopology)
	}

	// ④ 迁移后的新任务：默认 auto×2（列默认已翻 auto）+ 拓扑 auto/single。
	newTask, err := d2.CreateTaskWithOptions("am36-new", "迁移后新任务", TaskCreateOptions{})
	if err != nil {
		t.Fatalf("建新任务: %v", err)
	}
	t.Cleanup(func() { _ = d2.DeleteTask(newTask.ID) })
	if newTask.DifficultyMode != TaskAutoModeAuto || newTask.ExecutionDepthMode != TaskAutoModeAuto {
		t.Fatalf("新任务 = %s/%s, want auto/auto", newTask.DifficultyMode, newTask.ExecutionDepthMode)
	}
	if newTask.ExecutionTopology != TaskExecutionTopologyAuto || newTask.ResolvedTopology != TaskResolvedTopologySingle {
		t.Fatalf("新任务拓扑 = %s/%s, want auto/single",
			newTask.ExecutionTopology, newTask.ResolvedTopology)
	}
}

// TestAutoMigrationExecutionModePreserved 卡面第 3 条 db 侧落点：老
// execution_mode 明确设置→保留（判定 UPDATE 结构性不含该列）；未设置
// （空串=跟随难度）→保持空串，不被判定写死档位。
func TestAutoMigrationExecutionModePreserved(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	// 显式覆盖：super_heavy——AUTO 判定不得碰资源模式覆盖（C-02B 语义）。
	idHeavy := mkAutoExecTask(t, d, TaskCreateOptions{})
	if _, err := d.Exec(`UPDATE tasks SET execution_mode='super_heavy' WHERE id=$1`, idHeavy); err != nil {
		t.Fatalf("设 execution_mode: %v", err)
	}
	// 未设置：空串=跟随难度默认（档位不落死在列里）。
	idFollow := mkAutoExecTask(t, d, TaskCreateOptions{})

	dec := AutoDecision{Difficulty: TaskDifficultyHard, ExecutionDepth: TaskExecutionDepthDeep,
		ExecutionTopology: TaskExecutionTopologySingle, Confidence: 0.75,
		Rationale: "资源模式保留", Fallback: false}
	for _, tc := range []struct {
		name string
		id   int64
		want string
	}{
		{"显式 super_heavy 保留", idHeavy, TaskExecutionModeSuperHeavy},
		{"空串跟随语义保留", idFollow, ""},
	} {
		got, err := d.ApplyTaskAutoDecision(tc.id, dec)
		if err != nil || got == nil {
			t.Fatalf("%s: 判定 %v %+v", tc.name, err, got)
		}
		if got.ExecutionMode != tc.want {
			t.Fatalf("%s: execution_mode 被 AUTO 判定改写: %q, want %q",
				tc.name, got.ExecutionMode, tc.want)
		}
	}
}

// TestAutoMigrationTopologyBindingCompat 卡面第 4 条 db 侧落点：老绑定
// （resolved_topology 已解析值）不被 auto 拓扑建议拉走——维持原值是拓扑
// 路由（AUTO-20/43）的职责面；single/delegated 直写分界照常。
func TestAutoMigrationTopologyBindingCompat(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	id := mkAutoExecTask(t, d, TaskCreateOptions{})
	// 老绑定：拓扑路由已解析 delegated（老 multi-agent 语义遗留）。
	if _, err := d.Exec(`UPDATE tasks SET resolved_topology='delegated' WHERE id=$1`, id); err != nil {
		t.Fatalf("设老绑定: %v", err)
	}

	// auto 拓扑建议：resolved 维持原值（迁移/判定不拉回 single）。
	decAuto := AutoDecision{Difficulty: TaskDifficultyMedium, ExecutionDepth: TaskExecutionDepthStandard,
		ExecutionTopology: TaskExecutionTopologyAuto, Confidence: 0.5,
		Rationale: "auto 不改绑定", Fallback: false}
	got, err := d.ApplyTaskAutoDecision(id, decAuto)
	if err != nil || got == nil {
		t.Fatalf("auto 判定: %v %+v", err, got)
	}
	if got.ResolvedTopology != TaskResolvedTopologyDelegated {
		t.Fatalf("auto 判定拉走老 resolved 绑定: %s, want delegated（维持原值）", got.ResolvedTopology)
	}

	// 对照分界：显式 single 直写仍生效（直写权在判定，auto 才维持原值）。
	decSingle := decAuto
	decSingle.ExecutionTopology = TaskExecutionTopologySingle
	got2, err := d.ApplyTaskAutoDecision(id, decSingle)
	if err != nil {
		t.Fatalf("single 直写: %v", err)
	}
	if got2.ResolvedTopology != TaskResolvedTopologySingle {
		t.Fatalf("single 直写未落: %s", got2.ResolvedTopology)
	}
}

// TestAutoMigrationProfileNotConverted 卡面第 5 条：老的 run profile 绑定
// 不被 AUTO 判定转换——任务原 profile 决定运行面，只有新任务按部署默认走
// AUTO bounded profile（那是任务创建/运行面的职责，不是判定落库的职责）。
func TestAutoMigrationProfileNotConverted(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	pid, err := d.SaveProfile(&LLMProfile{Name: "am36-profile", Format: "openai", Model: "am36-model"})
	if err != nil {
		t.Fatalf("建 profile: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteProfile(pid) })

	task, err := d.CreateTaskWithOptions("am36-profile-task", "老 profile 不转换",
		TaskCreateOptions{LLMProfileIDs: []int64{pid}})
	if err != nil {
		t.Fatalf("建绑定任务: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	if task.ActiveLLMProfileID == nil || *task.ActiveLLMProfileID != pid {
		t.Fatalf("前置失效: 绑定未落 active=%v want %d", task.ActiveLLMProfileID, pid)
	}

	dec := AutoFallbackDecision("回退判定不转换 profile")
	got, err := d.ApplyTaskAutoDecision(task.ID, dec)
	if err != nil || got == nil {
		t.Fatalf("判定: %v %+v", err, got)
	}
	if got.LLMProfileID == nil || *got.LLMProfileID != pid ||
		got.ActiveLLMProfileID == nil || *got.ActiveLLMProfileID != pid {
		t.Fatalf("AUTO 判定动了任务 profile 绑定: llm=%v active=%v, want 恒 %d",
			got.LLMProfileID, got.ActiveLLMProfileID, pid)
	}
}
