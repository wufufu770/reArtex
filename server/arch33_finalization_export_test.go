package server

// ARCH-3.3 终态渲染闭环红→绿断言（0.18.527 → 3.3）：
//  1. 任务落终态自动生成确定性报告 / 证据包 / 有界无头渲染，失败 best-effort
//     留痕且不阻塞终态落库；
//  2. 四个终态落点 + 超时全覆盖，同一任务按终态原因只生成一次；
//  3. 受 1.6 finalization 缓冲与 renderSlots=3 约束，无 PNG / 无渲染器时
//     确定性降级并给出明确失败原因；
//  4. 不动 ExportVetoResponses / amber / knowledge 既有行为。

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderpipeline"
	"github.com/Autumn-27/artex/report"
)

type arch33FinalizationResult struct {
	TaskID      string   `json:"task_id"`
	Reason      string   `json:"reason"`
	Generation  int      `json:"generation"`
	GeneratedAt string   `json:"generated_at"`
	PNG         bool     `json:"png"`
	Bundle      bool     `json:"bundle"`
	SkipReason  string   `json:"skip_reason"`
	ReportBytes int      `json:"report_bytes"`
	Files       []string `json:"files"`
}

func arch33FinalizationDir(s *Server, taskID string) string {
	return filepath.Join(s.m.dir, "artifacts", "task-finalization", taskID)
}

func arch33ReadFinalizationResult(t *testing.T, s *Server, taskID string) arch33FinalizationResult {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(arch33FinalizationDir(s, taskID), "finalization.json"))
	if err != nil {
		t.Fatalf("终态导出结果缺失（emitTaskTokenTotal 未触发终态渲染闭环）: %v", err)
	}
	var res arch33FinalizationResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("解析 finalization.json: %v", err)
	}
	return res
}

// arch33SeedFinding 插一条固定 CreatedAt 的 finding，保证导出字节可复现。
func arch33SeedFinding(t *testing.T, pg *db.DB, taskID string) int64 {
	t.Helper()
	var id int64
	err := pg.QueryRow(`
INSERT INTO findings(task_id, vulnclass, name, severity, summary, evidence, report, worker, status, created_at)
VALUES ($1,'SQLi','arch33 注入','high','终态导出夹具','proof-of-evidence','## 详细报告','arch33','confirmed','2026-12-28 00:00:00+00')
RETURNING id`, taskID).Scan(&id)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestArch33TerminalExportClosure(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task, err := s.m.CreateTask("arch33 终态导出", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskIDStr := task.ID
	taskIDInt := arch33ParseTaskID(t, taskIDStr)
	t.Cleanup(func() { _ = pg.DeleteTask(taskIDInt) })
	findingID := arch33SeedFinding(t, pg, taskIDStr)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })
	if _, err := s.m.SetTaskStatusGuarded(taskIDStr, "done"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_EVIDENCE_BUNDLE_KEY_FILE", "")

	// 终态汇合点触发有界导出；无渲染器时也确定性降级、报告与证据包必须存在。
	s.engine.emitTaskTokenTotal(&Task{ID: taskIDStr, ExpID: task.ExpID, Store: pg.Exploration(task.ExpID)})
	res := arch33ReadFinalizationResult(t, s, taskIDStr)
	if res.Generation != 1 || res.Reason != "done" {
		t.Fatalf("终态导出应生成一次且记录终态原因: %+v", res)
	}
	if res.GeneratedAt != "2026-12-28 00:00:00" && res.GeneratedAt != "2026-12-28 00:00:00 +0000 UTC" {
		t.Fatalf("导出时间必须由数据派生（确定性），实际 %q", res.GeneratedAt)
	}
	if res.ReportBytes <= 0 {
		t.Fatalf("0 Token 报告必须生成: %+v", res)
	}
	wantFiles := []string{"report.md", "report.html", "report.doc", "report.pdf.html", "report.docx", "evidence.zip"}
	for _, name := range wantFiles {
		info, err := os.Stat(filepath.Join(arch33FinalizationDir(s, taskIDStr), name))
		if err != nil || info.Size() == 0 {
			t.Fatalf("缺少终态导出文件 %s: %v", name, err)
		}
	}
	if !res.Bundle {
		t.Fatalf("终态证据包（Merkle+签名）应生成: %+v", res)
	}
	if _, err := os.Stat(filepath.Join(arch33FinalizationDir(s, taskIDStr), "bundle", "manifest.json")); err != nil {
		t.Fatalf("缺少证据包 manifest.json: %v", err)
	}
	if res.PNG {
		// 测试环境通常没有 playwright；若有则 PNG 必须合法落盘。
		if _, err := os.Stat(filepath.Join(arch33FinalizationDir(s, taskIDStr), "report.png")); err != nil {
			t.Fatalf("声明 PNG 成功但文件缺失: %v", err)
		}
	} else if res.SkipReason == "" {
		t.Fatalf("无 PNG 降级必须给出明确失败原因: %+v", res)
	}
	// 确定性字节：同一份 findings 在两次独立渲染中 report.md 完全一致。
	first, err := os.ReadFile(filepath.Join(arch33FinalizationDir(s, taskIDStr), "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	fs, err := pg.ListFindingsForExport(db.FindingFilter{TaskID: taskIDStr}, nil)
	if err != nil || len(fs) != 1 {
		t.Fatalf("读导出 finding: %v n=%d", err, len(fs))
	}
	want := report.FindingsMarkdown(fs, report.ExportGeneratedAt(fs))
	if string(first) != want {
		t.Fatal("终态 report.md 与 report.FindingsMarkdown 应逐字节一致（确定性）")
	}

	// 同一任务再触发（含不同终态原因）不得重复生成。
	_ = s.m.SetTaskStatus(taskIDStr, "timeout")
	s.engine.emitTaskTokenTotal(&Task{ID: taskIDStr, ExpID: task.ExpID, Store: pg.Exploration(task.ExpID)})
	again := arch33ReadFinalizationResult(t, s, taskIDStr)
	if again.Generation != 1 {
		t.Fatalf("同一任务只能生成一次: first=%+v again=%+v", res, again)
	}
}

func TestArch33AllTerminalPointsInvokeExport(t *testing.T) {
	// AST 级断言：4 个终态落点在 engine.go + 1 个超时落点在 engine_timeout.go，
	// 全部挂 emitTaskTokenTotal，且该函数接入终态导出汇合点。
	files := []string{"engine.go", "engine_timeout.go"}
	callSites := 0
	exportWired := false
	for _, name := range files {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, filepath.Join("..", "server", name), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if sel.Sel.Name == "emitTaskTokenTotal" {
				callSites++
			}
			if sel.Sel.Name == "emitFinalizationExport" {
				exportWired = true
			}
			return true
		})
	}
	if callSites != 5 {
		t.Fatalf("终态汇合点应覆盖 4 终态 + 1 超时共 5 处，实际 %d", callSites)
	}
	if !exportWired {
		t.Fatal("emitTaskTokenTotal 必须接入 emitFinalizationExport 终态渲染闭环")
	}
}

func TestArch33FinalizationBufferAndDegradeReason(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task, err := s.m.CreateTask("arch33 缓冲降级", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskIDStr := task.ID
	taskIDInt := arch33ParseTaskID(t, taskIDStr)
	t.Cleanup(func() { _ = pg.DeleteTask(taskIDInt) })
	findingID := arch33SeedFinding(t, pg, taskIDStr)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })
	budget := int64(1000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: taskIDStr, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	// 收尾缓冲耗尽（10% = 100 tokens 全部消费）→ 0 Token 报告仍生成，PNG 渲染跳过并留明确原因。
	rid, err := pg.ReserveTaskBudget(taskIDStr, 100, db.QuotaPurposeFinalization)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SettleTaskBudget(rid, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.SetTaskStatusGuarded(taskIDStr, "done"); err != nil {
		t.Fatal(err)
	}
	s.engine.emitTaskTokenTotal(&Task{ID: taskIDStr, ExpID: task.ExpID, Store: pg.Exploration(task.ExpID)})
	res := arch33ReadFinalizationResult(t, s, taskIDStr)
	if res.PNG {
		t.Fatalf("收尾缓冲耗尽时不得触发 PNG 渲染: %+v", res)
	}
	if !strings.Contains(res.SkipReason, "缓冲") {
		t.Fatalf("缓冲耗尽降级原因必须明确: %q", res.SkipReason)
	}
	if res.ReportBytes <= 0 || !res.Bundle {
		t.Fatalf("0 Token 报告与证据包仍应生成: %+v", res)
	}
}

func TestArch33FinalizationRenderDegradeReasons(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{fmt.Errorf("wrap: %w", renderpipeline.ErrRendererBusy), "3"},
		{fmt.Errorf("wrap: %w", renderpipeline.ErrRendererUnavailable), "不可用"},
		{fmt.Errorf("wrap: %w", renderpipeline.ErrRenderFailed), "渲染执行失败"},
		{context.DeadlineExceeded, "渲染超时"},
	}
	for _, tc := range cases {
		got := finalizationRenderDegradeReason(tc.err)
		if !strings.Contains(got, tc.want) {
			t.Fatalf("降级原因 %q 应包含 %q (err=%v)", got, tc.want, tc.err)
		}
	}
}

// 确定性假 PNG（合法 magic + IHDR），供注入渲染器断言 PNG 落盘与证据包纳入。
func arch33FakePNG() []byte {
	b := make([]byte, 24)
	copy(b[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	copy(b[12:16], "IHDR")
	binary.BigEndian.PutUint32(b[16:20], 1)
	binary.BigEndian.PutUint32(b[20:24], 1)
	return b
}

func TestArch33FinalizationPNGIncludedInVerifiedBundle(t *testing.T) {
	s, pg := taskHallTestServer(t)
	task, err := s.m.CreateTask("arch33 PNG 闭环", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskIDStr := task.ID
	t.Cleanup(func() { _ = pg.DeleteTask(arch33ParseTaskID(t, taskIDStr)) })
	findingID := arch33SeedFinding(t, pg, taskIDStr)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id=$1`, findingID) })
	if _, err := s.m.SetTaskStatusGuarded(taskIDStr, "done"); err != nil {
		t.Fatal(err)
	}
	png := arch33FakePNG()
	called := 0
	s.engine.finalizationRenderFn = func(_ context.Context, page []byte) ([]byte, error) {
		called++
		if !strings.Contains(string(page), "arch33 注入") || !strings.Contains(string(page), "@page") {
			t.Errorf("渲染页应来自 report.FindingsPrintHTML（含发现与 @page 打印样式）")
		}
		return png, nil
	}
	s.engine.emitTaskTokenTotal(&Task{ID: taskIDStr, ExpID: task.ExpID, Store: pg.Exploration(task.ExpID)})
	res := arch33ReadFinalizationResult(t, s, taskIDStr)
	if called != 1 || !res.PNG || !res.Bundle {
		t.Fatalf("PNG 成功渲染并纳入已验真证据包: called=%d %+v", called, res)
	}
	got, err := os.ReadFile(filepath.Join(arch33FinalizationDir(s, taskIDStr), "report.png"))
	if err != nil || !bytes.Equal(got, png) {
		t.Fatalf("report.png 应为渲染原字节: err=%v len=%d", err, len(got))
	}
	manifest, err := os.ReadFile(filepath.Join(arch33FinalizationDir(s, taskIDStr), "bundle", "manifest.json"))
	if err != nil || !strings.Contains(string(manifest), "report.png") {
		t.Fatalf("已验真证据包清单必须含 report.png: err=%v", err)
	}
}
