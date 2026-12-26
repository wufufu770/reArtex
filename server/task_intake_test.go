package server

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// mustInt64 把任务字符串 id 收成库 id（测试专用）。
func mustInt64(t *testing.T, s string) int64 {
	t.Helper()
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("任务 id 非法 %q: %v", s, err)
	}
	return id
}

// TestTaskIntakeEnsureTask 钉住 AUTO-13 任务自动入口的四段状态流：
//   - scope 门：无显式授权面 → ErrScopeRequired，不建任务（第 5 步唯一不可
//     猜的前置；宿主只问 scope 这一个关键问题）；
//   - 创建腿：建任务+探索、company 授权面随任务、绑回会话、AUTO 判定落库
//     （nil 分类器 = 模型未接线形态 → 规则回退判定，Decided=true）；
//   - 复用腿：会话已有活任务 → 直接复用不重复创建（卡面原文）；
//   - 首个为准腿：绑定的是软删任务 → 走重建、新任务绑不上（Bound=false）、
//     不回滚创建。
func TestTaskIntakeEnsureTask(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	intake := NewTaskIntake(s, nil) // nil 分类器=模型未接线形态
	pg := m.pg

	companyID, _, err := pg.Companies().UpsertCompany("intake-scope-co", "")
	if err != nil {
		t.Fatalf("建公司失败: %v", err)
	}

	// ① scope 门：无授权面 → ErrScopeRequired 且不建任务（会话都不存在也
	// 不放行——scope 判定在复用检查之后、创建之前）。
	var before int
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE deleted_at IS NULL`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := intake.EnsureTask(context.Background(), 99999, UserTaskRequest{Goal: "黑盒一把"}); !errors.Is(err, ErrScopeRequired) {
		t.Fatalf("无 scope 应 ErrScopeRequired, got %v", err)
	}
	var after int
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE deleted_at IS NULL`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatalf("scope 门拦住了但建了任务: %d → %d", before, after)
	}

	// ② 创建腿：会话 + 显式授权面 → 建任务+绑定+回退判定落库。
	sessID, err := pg.CreateSession(&db.Session{Name: "intake-create", Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	req := UserTaskRequest{
		Description: "intake 创建腿",
		Goal:        "验证任务自动入口",
		CompanyIDs:  []int64{companyID},
	}
	res, err := intake.EnsureTask(context.Background(), sessID, req)
	if err != nil {
		t.Fatalf("创建腿 error: %v", err)
	}
	if res.Reused || !res.Bound || !res.Decided || !res.Fallback {
		t.Fatalf("创建腿状态流不符: %+v（want Reused=false Bound=true Decided=true Fallback=true）", res)
	}
	// 绑定落库核对（sessions.task_id）。
	if gotID, ok, _ := pg.SessionTaskID(sessID); !ok || gotID == 0 {
		t.Fatalf("绑定未落库: session %d task_id 未设置", sessID)
	}
	// 判定面落库核对：nil 分类器 → 规则回退三元组（零特征）。
	row := s.taskRowOf(res.Task.ID)
	if row == nil || row.Difficulty != db.TaskDifficultyMedium || row.ExecutionDepth != db.TaskExecutionDepthStandard || !row.AutoFallback {
		t.Fatalf("回退判定落库不符: %+v", row)
	}

	// ③ 复用腿：同一会话再来一次任务请求 → 直接复用当前任务，不重复建。
	res2, err := intake.EnsureTask(context.Background(), sessID, req)
	if err != nil {
		t.Fatalf("复用腿 error: %v", err)
	}
	if !res2.Reused || res2.Task.ID != res.Task.ID {
		t.Fatalf("复用腿应返回同一任务: got Reused=%v Task=%s want %s", res2.Reused, res2.Task.ID, res.Task.ID)
	}

	// ④ 首个为准腿：新会话绑定指向 manager 无感知的活任务（绕过 manager
	// 直接建，模拟进程外创建）→ 复用查找落空走重建，BindSessionTask
	// 「首个为准」拒绝改绑 → Bound=false，任务照常创建不回滚。
	sessID2, err := pg.CreateSession(&db.Session{Name: "intake-firstwins", Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建第二会话失败: %v", err)
	}
	pgOnly, err := pg.CreateTaskWithOptions("intake 进程外任务", "scope 已配", db.TaskCreateOptions{CompanyIDs: []int64{companyID}})
	if err != nil {
		t.Fatalf("pg 直建任务失败: %v", err)
	}
	pgTaskID := pgOnly.ID // db 层任务 id 是 int64（manager 面才是 string）
	if ok, err := pg.BindSessionTask(sessID2, pgTaskID); err != nil || !ok {
		t.Fatalf("预绑定失败: ok=%v err=%v", ok, err)
	}
	res3, err := intake.EnsureTask(context.Background(), sessID2, req)
	if err != nil {
		t.Fatalf("首个为准腿 error: %v", err)
	}
	if res3.Reused {
		t.Fatal("manager 无感知的绑定任务不应走复用（会话路由以 manager 活任务为准）")
	}
	if res3.Bound {
		t.Fatal("首个为准：绑定仍指向旧任务，新任务应 Bound=false")
	}
	if strconv.FormatInt(pgTaskID, 10) == res3.Task.ID {
		t.Fatal("应创建新任务而非复用进程外任务")
	}
	// 卫生清理（每个 manager 是独立临时库，防本函数内行数漂移即可）。
	_ = pg.DeleteTask(mustInt64(t, res3.Task.ID))
	_ = pg.DeleteTask(pgTaskID)
}

// TestTaskIntakeNotATool 钉住卡面红线：TaskIntake 不是模型工具——agent 工具
// 注册面（LeanCore 常驻清单）里不存在任何 create/intake 任务工具。
func TestTaskIntakeNotATool(t *testing.T) {
	for _, name := range agent.LeanCoreTools {
		if name == "create_task" || name == "task_intake" {
			t.Fatalf("agent 工具面出现了任务创建工具 %q（AUTO-13 红线：宿主触发，agent 无权建任务）", name)
		}
	}
}

// TestTaskIntakeAutoExecutionFlagOff AUTO-37（12.2）：ARTEX_AUTO_EXECUTION_ENABLED=
// false ⇒ intake ⑤ 整步跳过——任务照常创建/绑定（create/bind 不受开关牵连），
// 但不做 AUTO 判定（Decided=false、无 auto_fallback/auto_decided_at 痕）；
// 开关回默认（空串=未设置语义）后判定照常落库（对照腿）。
func TestTaskIntakeAutoExecutionFlagOff(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	intake := NewTaskIntake(s, nil) // nil 分类器=模型未接线形态
	pg := m.pg

	companyID, _, err := pg.Companies().UpsertCompany("intake-flag-co", "")
	if err != nil {
		t.Fatalf("建公司失败: %v", err)
	}
	req := UserTaskRequest{Description: "intake ⑤ 开关腿", Goal: "验证开关跳过判定",
		CompanyIDs: []int64{companyID}}

	// 开关关闭：创建+绑定照常，判定不落。
	t.Setenv("ARTEX_AUTO_EXECUTION_ENABLED", "false")
	sessID, err := pg.CreateSession(&db.Session{Name: "intake-flag-off", Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	res, err := intake.EnsureTask(context.Background(), sessID, req)
	if err != nil {
		t.Fatalf("关开关创建腿 error: %v", err)
	}
	if res.Reused || !res.Bound {
		t.Fatalf("创建+绑定不应受开关牵连: %+v", res)
	}
	if res.Decided || res.Fallback {
		t.Fatalf("开关关闭仍做了 AUTO 判定: %+v", res)
	}
	row := s.taskRowOf(res.Task.ID)
	if row == nil {
		t.Fatal("任务行缺失")
	}
	if row.AutoFallback || row.AutoDecidedAt != nil {
		t.Fatalf("判定痕应全空: fallback=%v at=%v", row.AutoFallback, row.AutoDecidedAt)
	}

	// 对照：开关回默认 → 同形态请求判定照常（新会话，避开复用腿）。
	t.Setenv("ARTEX_AUTO_EXECUTION_ENABLED", "")
	sess2, err := pg.CreateSession(&db.Session{Name: "intake-flag-on", Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建对照会话失败: %v", err)
	}
	res2, err := intake.EnsureTask(context.Background(), sess2, req)
	if err != nil {
		t.Fatalf("对照腿 error: %v", err)
	}
	if res2.Reused || !res2.Decided || !res2.Fallback {
		t.Fatalf("回默认后判定应照常: %+v", res2)
	}
}
