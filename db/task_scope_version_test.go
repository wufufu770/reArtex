package db

// AUTO-45（0.18.21）任务授权范围版本的单测。
//
// 钉住的行为：
//  1. task_scope 的 INSERT / UPDATE / DELETE 都让该任务版本 +1（行级，不漏）；
//  2. DeleteTaskScope 撤销范围时版本递增，而既有水位 ScopeVersionForTask 不变
//     （甚至回落）——审批侧因此禁止用水位；
//  3. 外键级联删除（删资产 / 删公司）同样递增——这是应用层递增会漏掉的面；
//  4. 归档恢复的「整任务删 + 回填」递增（旧审批失效）；
//  5. 并发写入不丢增量；
//  6. ScopeVersionOf 对不存在的任务报错（fail-closed），不静默返回 0；
//  7. 迁移幂等：重复应用 DDL 不报错、不重复递增、不重复建触发器。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
)

func scopeVersionSetup(t *testing.T) *DB {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

func scopeVersionTask(t *testing.T, d *DB, name string) int64 {
	t.Helper()
	tk, err := d.CreateTask(name, "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(tk.ID) })
	return tk.ID
}

// insertScopeRow 插一条 root_domain 范围行并返回其 id（domain 唯一，避免撞
// uq_task_scope_v2 去重键）。
func insertScopeRow(t *testing.T, d *DB, taskID int64, domain string) int64 {
	t.Helper()
	var id int64
	if err := d.QueryRow(`INSERT INTO task_scope(task_id, kind, domain, source)
VALUES ($1,'root_domain',$2,'agent') RETURNING id`, taskID, domain).Scan(&id); err != nil {
		t.Fatalf("插入范围行: %v", err)
	}
	return id
}

func mustScopeVersion(t *testing.T, d *DB, taskID int64) int64 {
	t.Helper()
	v, err := d.ScopeVersionOf(context.Background(), taskID)
	if err != nil {
		t.Fatalf("ScopeVersionOf(%d): %v", taskID, err)
	}
	return v
}

func mustWatermark(t *testing.T, d *DB, taskID int64) int64 {
	t.Helper()
	v, err := d.ScopeVersionForTask(taskID)
	if err != nil {
		t.Fatalf("ScopeVersionForTask(%d): %v", taskID, err)
	}
	return v
}

// 连续两次授权变更 → 版本递增两次；UPDATE 同样递增；别的任务的变更不影响本任务。
func TestScopeVersionIncrementsOnScopeWrites(t *testing.T) {
	d := scopeVersionSetup(t)
	taskID := scopeVersionTask(t, d, "AUTO-45 写入递增")
	otherID := scopeVersionTask(t, d, "AUTO-45 写入递增-对照")

	v0 := mustScopeVersion(t, d, taskID)
	insertScopeRow(t, d, taskID, "one.example")
	v1 := mustScopeVersion(t, d, taskID)
	if v1 != v0+1 {
		t.Fatalf("第一次插入后版本应 +1: %d -> %d", v0, v1)
	}
	rowID := insertScopeRow(t, d, taskID, "two.example")
	v2 := mustScopeVersion(t, d, taskID)
	if v2 != v1+1 {
		t.Fatalf("第二次插入后版本应 +1: %d -> %d", v1, v2)
	}
	if _, err := d.Exec(`UPDATE task_scope SET reason='AUTO-45' WHERE id=$1`, rowID); err != nil {
		t.Fatalf("更新范围行: %v", err)
	}
	v3 := mustScopeVersion(t, d, taskID)
	if v3 != v2+1 {
		t.Fatalf("UPDATE 后版本应 +1: %d -> %d", v2, v3)
	}
	// 对照任务自己的变更不影响本任务。
	insertScopeRow(t, d, otherID, "other.example")
	if v := mustScopeVersion(t, d, taskID); v != v3 {
		t.Fatalf("别的任务变更不应影响本任务版本: %d -> %d", v3, v)
	}
}

// DeleteTaskScope 撤销范围 → 版本递增；既有水位不变（删非最大行）甚至回落
// （删最大行）——这条断言就是「审批侧禁止用水位」的依据。
func TestScopeVersionIncrementsOnScopeDelete(t *testing.T) {
	d := scopeVersionSetup(t)
	taskID := scopeVersionTask(t, d, "AUTO-45 撤销递增")
	older := insertScopeRow(t, d, taskID, "older.example")
	newer := insertScopeRow(t, d, taskID, "newer.example")

	markBefore := mustWatermark(t, d, taskID)
	v0 := mustScopeVersion(t, d, taskID)

	// 删掉非最大 id 的行：水位纹丝不动，版本照样 +1。
	ok, err := d.Assets().DeleteTaskScope(taskID, older)
	if err != nil || !ok {
		t.Fatalf("DeleteTaskScope(older): ok=%v err=%v", ok, err)
	}
	v1 := mustScopeVersion(t, d, taskID)
	if v1 != v0+1 {
		t.Fatalf("撤销后版本应 +1: %d -> %d", v0, v1)
	}
	if mark := mustWatermark(t, d, taskID); mark != markBefore {
		t.Fatalf("删非最大行后水位不应变化（这正是水位不可用于审批绑定的原因）: %d -> %d", markBefore, mark)
	}

	// 删掉最大 id 的行：水位回落，版本仍 +1。
	ok, err = d.Assets().DeleteTaskScope(taskID, newer)
	if err != nil || !ok {
		t.Fatalf("DeleteTaskScope(newer): ok=%v err=%v", ok, err)
	}
	v2 := mustScopeVersion(t, d, taskID)
	if v2 != v1+1 {
		t.Fatalf("第二次撤销后版本应 +1: %d -> %d", v1, v2)
	}
	if mark := mustWatermark(t, d, taskID); mark >= markBefore {
		t.Fatalf("删最大行后水位应回落（MAX(id) 不是单调计数）: %d -> %d", markBefore, mark)
	}

	// 删不存在的行：不产生变更，版本不动。
	ok, err = d.Assets().DeleteTaskScope(taskID, newer)
	if err != nil || ok {
		t.Fatalf("重复删除应返回 false: ok=%v err=%v", ok, err)
	}
	if v := mustScopeVersion(t, d, taskID); v != v2 {
		t.Fatalf("无实际删除不应递增: %d -> %d", v2, v)
	}
}

// 外键级联删除（删资产 / 删公司）→ task_scope 行被静默删掉 → 版本递增。
// 应用层递增会漏掉这一面，所以版本由 DB 触发器维护。
func TestScopeVersionIncrementsOnForeignKeyCascade(t *testing.T) {
	d := scopeVersionSetup(t)
	taskID := scopeVersionTask(t, d, "AUTO-45 级联删除")

	var companyID int64
	if err := d.QueryRow(`INSERT INTO companies(name,nkey) VALUES($1,$2) RETURNING id`,
		fmt.Sprintf("auto45-company-%d", taskID), fmt.Sprintf("auto45-company-%d", taskID)).Scan(&companyID); err != nil {
		t.Fatalf("建企业: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM companies WHERE id=$1`, companyID) })
	var assetID int64
	if err := d.QueryRow(`INSERT INTO assets(type,domain,root_domain) VALUES('root_domain',$1,$1) RETURNING id`,
		fmt.Sprintf("auto45-%d.example", taskID)).Scan(&assetID); err != nil {
		t.Fatalf("建资产: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, assetID) })

	if _, err := d.Exec(`INSERT INTO task_scope(task_id, kind, asset_id, source) VALUES ($1,'asset',$2,'manual')`,
		taskID, assetID); err != nil {
		t.Fatalf("插入资产范围: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO task_scope(task_id, kind, company_id, source) VALUES ($1,'company',$2,'agent')`,
		taskID, companyID); err != nil {
		t.Fatalf("插入企业范围: %v", err)
	}
	v0 := mustScopeVersion(t, d, taskID)
	markBefore := mustWatermark(t, d, taskID)

	// 删资产 ⇒ task_scope(kind='asset') 行被 ON DELETE CASCADE 静默删掉。
	if _, err := d.Exec(`DELETE FROM assets WHERE id=$1`, assetID); err != nil {
		t.Fatalf("删资产: %v", err)
	}
	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1 AND kind='asset'`, taskID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("资产范围行应被级联删除，剩 %d 行", rows)
	}
	v1 := mustScopeVersion(t, d, taskID)
	if v1 != v0+1 {
		t.Fatalf("资产级联删除后版本应 +1: %d -> %d", v0, v1)
	}

	// 删公司 ⇒ task_scope(kind='company') 行同样被级联删除。
	if _, err := d.Exec(`DELETE FROM companies WHERE id=$1`, companyID); err != nil {
		t.Fatalf("删企业: %v", err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1 AND kind='company'`, taskID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("企业范围行应被级联删除，剩 %d 行", rows)
	}
	v2 := mustScopeVersion(t, d, taskID)
	if v2 != v1+1 {
		t.Fatalf("企业级联删除后版本应 +1: %d -> %d", v1, v2)
	}
	if mark := mustWatermark(t, d, taskID); mark >= markBefore {
		t.Fatalf("级联删除后水位不应抬升（再次证明水位不覆盖撤销）: %d -> %d", markBefore, mark)
	}
}

// 归档恢复的「整任务删 + 回填」→ 版本递增（删 N 行 + 回填 N 行 = +2N）。
// 用的就是 db/task_archives_restore.go 的两句：DELETE FROM task_scope WHERE
// task_id=$1（:94）与 restoreTaskScopes（:631）。归档状态机本身（Queue/Claim/
// Complete）不在本用例范围，见差异登记。
func TestScopeVersionIncrementsOnArchiveRestoreScopeRebuild(t *testing.T) {
	d := scopeVersionSetup(t)
	taskID := scopeVersionTask(t, d, "AUTO-45 归档恢复")
	insertScopeRow(t, d, taskID, "archived-one.example")
	insertScopeRow(t, d, taskID, "archived-two.example")

	var raw []byte
	if err := d.QueryRow(`SELECT COALESCE(json_agg(row_to_json(t)),'[]'::json)::text
FROM task_scope t WHERE t.task_id=$1`, taskID).Scan(&raw); err != nil {
		t.Fatalf("导出范围行: %v", err)
	}
	var archived []map[string]any
	if err := json.Unmarshal(raw, &archived); err != nil {
		t.Fatalf("解析范围行: %v", err)
	}
	if len(archived) != 2 {
		t.Fatalf("归档行数应为 2，实得 %d", len(archived))
	}
	v0 := mustScopeVersion(t, d, taskID)

	tx, err := d.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`DELETE FROM task_scope WHERE task_id=$1`, taskID); err != nil {
		t.Fatalf("恢复前整任务删范围: %v", err)
	}
	if _, err := restoreTaskScopes(tx, raw); err != nil {
		t.Fatalf("restoreTaskScopes: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var rows int
	if err := d.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1`, taskID).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("回填后范围行应为 2，实得 %d", rows)
	}
	v1 := mustScopeVersion(t, d, taskID)
	if v1 != v0+4 {
		t.Fatalf("恢复（删 2 行 + 回填 2 行）版本应 +4: %d -> %d", v0, v1)
	}
}

// 并发递增不丢增量：8 个 goroutine × 10 次插入，最终版本 = 起始 + 80。
func TestScopeVersionConcurrentIncrementsNoLoss(t *testing.T) {
	d := scopeVersionSetup(t)
	taskID := scopeVersionTask(t, d, "AUTO-45 并发递增")
	base := mustScopeVersion(t, d, taskID)

	const workers, perWorker = 8, 10
	var wg sync.WaitGroup
	errCh := make(chan error, workers*perWorker)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				if _, err := d.Exec(`INSERT INTO task_scope(task_id, kind, domain, source)
VALUES ($1,'root_domain',$2,'agent')`, taskID, fmt.Sprintf("c-%d-%d.example", w, i)); err != nil {
					errCh <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("并发插入范围行: %v", err)
	}

	got := mustScopeVersion(t, d, taskID)
	if want := base + workers*perWorker; got != want {
		t.Fatalf("并发递增丢增量: 期望 %d 实得 %d", want, got)
	}
}

// ScopeVersionOf 对不存在的任务报错（fail-closed），不静默返回 0；
// 存在但从未变更过范围的任务返回 0。
func TestScopeVersionOfMissingTask(t *testing.T) {
	d := scopeVersionSetup(t)
	if err := d.EnsureTaskScopeVersionSchema(); err != nil {
		t.Fatal(err)
	}

	var missing int64
	if err := d.QueryRow(`SELECT COALESCE(MAX(id),0)+1 FROM tasks`).Scan(&missing); err != nil {
		t.Fatal(err)
	}
	if v, err := d.ScopeVersionOf(context.Background(), missing); !errors.Is(err, ErrScopeVersionTaskNotFound) || v != 0 {
		t.Fatalf("不存在的任务应报 ErrScopeVersionTaskNotFound 且不返回值: v=%d err=%v", v, err)
	}
	if v, err := d.ScopeVersionOf(context.Background(), 0); !errors.Is(err, ErrScopeVersionTaskNotFound) || v != 0 {
		t.Fatalf("taskID<=0 应报 ErrScopeVersionTaskNotFound: v=%d err=%v", v, err)
	}

	// 存在但无范围行的任务：0 且无错误（0 是合法版本值）。
	taskID := scopeVersionTask(t, d, "AUTO-45 空范围任务")
	if v, err := d.ScopeVersionOf(context.Background(), taskID); err != nil || v != 0 {
		t.Fatalf("无范围变更的任务版本应为 0: v=%d err=%v", v, err)
	}
}

// 硬删任务（task_scope 被 tasks 的外键级联删掉）不得因版本表回写而失败：
// 版本表刻意不加 tasks 外键（加了会在级联中报 23503 把整条 DELETE 打掉）。
// 删完后 ScopeVersionOf 必须报「任务不存在」，而不是把孤儿版本行当成 0。
func TestScopeVersionSurvivesTaskHardDelete(t *testing.T) {
	d := scopeVersionSetup(t)
	tk, err := d.CreateTask("AUTO-45 硬删任务", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	insertScopeRow(t, d, tk.ID, "doomed.example")
	if v := mustScopeVersion(t, d, tk.ID); v < 1 {
		t.Fatalf("删除前版本应 >=1，实得 %d", v)
	}
	if err := d.DeleteTask(tk.ID); err != nil {
		t.Fatalf("硬删任务不应因范围版本回写而失败: %v", err)
	}
	if v, err := d.ScopeVersionOf(context.Background(), tk.ID); !errors.Is(err, ErrScopeVersionTaskNotFound) || v != 0 {
		t.Fatalf("任务已删应报 ErrScopeVersionTaskNotFound: v=%d err=%v", v, err)
	}
}

// 迁移幂等：重复应用 DDL 不报错、不重复递增、不重复建触发器；回填对已有版本行
// 不覆盖（ON CONFLICT DO NOTHING）。
func TestScopeVersionSchemaIdempotent(t *testing.T) {
	d := scopeVersionSetup(t)
	taskID := scopeVersionTask(t, d, "AUTO-45 幂等")
	insertScopeRow(t, d, taskID, "idempotent.example")
	v0 := mustScopeVersion(t, d, taskID)

	if err := d.EnsureTaskScopeVersionSchema(); err != nil {
		t.Fatalf("首次 Ensure: %v", err)
	}
	if err := d.EnsureTaskScopeVersionSchema(); err != nil {
		t.Fatalf("重复 Ensure: %v", err)
	}
	for i := 0; i < 2; i++ {
		if _, err := d.Exec(taskScopeVersionSchemaSQL); err != nil {
			t.Fatalf("第 %d 次重放 DDL: %v", i+1, err)
		}
	}
	if v := mustScopeVersion(t, d, taskID); v != v0 {
		t.Fatalf("重放 DDL 不应递增版本: %d -> %d", v0, v)
	}
	var triggers int
	if err := d.QueryRow(`SELECT count(*) FROM pg_trigger
WHERE tgrelid='task_scope'::regclass AND tgname='trg_task_scope_version' AND NOT tgisinternal`).Scan(&triggers); err != nil {
		t.Fatal(err)
	}
	if triggers != 1 {
		t.Fatalf("触发器应恰有 1 个，实得 %d", triggers)
	}

	// 回填：删掉版本行后重放 DDL，有范围行的任务回到基线 1（不是 1+1）。
	if _, err := d.Exec(`DELETE FROM task_scope_version WHERE task_id=$1`, taskID); err != nil {
		t.Fatalf("清版本行: %v", err)
	}
	if _, err := d.Exec(taskScopeVersionSchemaSQL); err != nil {
		t.Fatalf("回填重放: %v", err)
	}
	if v := mustScopeVersion(t, d, taskID); v != 1 {
		t.Fatalf("回填基线应为 1，实得 %d", v)
	}
}
