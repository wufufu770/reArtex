package server

// AUTO-41（Phase 2 AUTO Difficulty+Execution Depth）收口验收层。
//
// 完成条件的组合腿：「新任务无需人选择难度、深度或资源档位」+「每个任务
// 都带自动分类理由、置信度、执行档位」经 API 详情视图（GET /api/tasks/{id}）
// 复合钉住——intake ⑤ 规则回退判定落库后，详情响应回显 auto_reason（理由
// 原文）+ auto_confidence + auto_fallback + difficulty_mode + execution_depth
// 全套判定档。既有专测各钉单面（AUTO-05 落库/AUTO-06 创建+锁定+审计响应面/
// AUTO-08 分类器/AUTO-09 规则引擎/AUTO-36 老任务兼容迁移）——本腿补的是
// 「判定落库 → 详情回显理由」跨面收口（实抓缺口：taskLevelView 此前不回
// 显 auto_reason）。卡面第 3 条（扩展 C-01/C-02/D-13/C-06）与第 5 条（老
// 任务兼容迁移不自动重分类）分别由 C 系列既有卡与 AUTO-36 专测承载，引用
// 不重复。
//
// 覆盖目标面：详情响应同时断言 coverage 键在（coverage_enabled 由创建面
// 维护，AUTO-06/H1 既有）——理由/置信度/档位/覆盖目标四件套齐全。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestPhaseTwoAutoProfileDetailFace(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}

	companyID, _, err := m.pg.Companies().UpsertCompany("phase2-co", "")
	if err != nil {
		t.Fatalf("建公司失败: %v", err)
	}

	// ① AUTO 腿：intake（nil 分类器=规则回退）建任务 → 详情回显判定四件套。
	sessID, err := m.pg.CreateSession(&db.Session{Name: "phase2-auto", Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}
	intake := NewTaskIntake(s, nil)
	res, err := intake.EnsureTask(context.Background(), sessID, UserTaskRequest{
		Description: "phase2 回退腿",
		Goal:        "验证详情回显自动理由",
		CompanyIDs:  []int64{companyID},
	})
	if err != nil {
		t.Fatalf("intake 创建: %v", err)
	}
	if !res.Decided || !res.Fallback {
		t.Fatalf("前置失效: 应为规则回退判定 %+v", res)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(res.Task.ID, DeleteTaskOptions{}) })

	code, out := do(http.MethodGet, "/api/tasks/"+res.Task.ID, "")
	if code != 200 {
		t.Fatalf("详情 %d: %v", code, out)
	}
	if out["difficulty_mode"] != db.TaskAutoModeAuto {
		t.Fatalf("详情 difficulty_mode = %v, want auto", out["difficulty_mode"])
	}
	if out["execution_depth"] != db.TaskExecutionDepthStandard {
		t.Fatalf("详情 execution_depth = %v, want standard", out["execution_depth"])
	}
	if out["execution_depth_mode"] != db.TaskAutoModeAuto {
		t.Fatalf("详情 execution_depth_mode = %v, want auto", out["execution_depth_mode"])
	}
	if out["auto_fallback"] != true {
		t.Fatalf("详情 auto_fallback = %v, want true", out["auto_fallback"])
	}
	if v, ok := out["auto_confidence"].(float64); !ok || v != 0 {
		t.Fatalf("详情 auto_confidence = %v, want 0（回退无置信）", out["auto_confidence"])
	}
	// 理由原文：intake 规则回退 rationale 进详情（完成条件「带自动分类理由」）。
	rawReason, _ := json.Marshal(out["auto_reason"])
	if !strings.Contains(string(rawReason), "rationale") || string(rawReason) == "{}" {
		t.Fatalf("详情 auto_reason 应携带回退理由: %s", rawReason)
	}
	if _, ok := out["coverage_enabled"]; !ok {
		t.Fatalf("详情应带覆盖面键（覆盖目标四件套之一）: %v", out)
	}

	// ② 锁定对照腿：显式深度创建 → 详情 depth_mode=manual、判定痕仍空档
	// （用户锁定不是 AUTO 判定产物——理由/置信保持零值形状）。
	code, out = do(http.MethodPost, "/api/tasks",
		`{"description":"phase2-locked","goal":"锁定档对照","execution_depth":"deep","company_ids":[`+
			jsonInt(companyID)+`]}`)
	if code != 201 {
		t.Fatalf("锁定创建 %d: %v", code, out)
	}
	id2, _ := out["id"].(string)
	t.Cleanup(func() { _, _ = m.DeleteTask(id2, DeleteTaskOptions{}) })
	code, out = do(http.MethodGet, "/api/tasks/"+id2, "")
	if code != 200 {
		t.Fatalf("锁定详情 %d: %v", code, out)
	}
	if out["execution_depth"] != db.TaskExecutionDepthDeep || out["execution_depth_mode"] != db.TaskAutoModeManual {
		t.Fatalf("锁定详情档 = %v/%v, want deep/manual", out["execution_depth"], out["execution_depth_mode"])
	}
	if out["auto_fallback"] != false {
		t.Fatalf("锁定腿 auto_fallback 应为 false: %v", out["auto_fallback"])
	}
}
