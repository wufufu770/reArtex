package server

// AUTO-44（Phase 5：AutoRecovery + 控制台 + 质量验证）收口验收层。
//
// 卡面四条的承载面（现状盘点，引用不重复）：
//  1. D-12 → AutoRecovery = AUTO-30 已交付（既有专测承载）；
//  2. D-10 控制台增加 AUTO 决策、深度、拓扑和删除待确认 = 本卡生产增量：
//     control_center_api.go ccSummaryResponse 新增 auto_profile（AUTO 判定档
//     六字段，tasks 行现读）+ delete_pending（pending 删除审批计数）两分区，
//     走既有 ccDataSource 可替换数据源模式（单分区失败进 Errors 不拖垮摘要）；
//  3. 端到端 Golden Eval 与 canary = AUTO-32 golden I-08 载体已交付；
//  4. single vs old multi-agent 质量对比 = live 操作者对比面（人工执行），
//     差异登记不落地为单测。
//
// 完成条件「人工审批仅在删除时出现」的控制台面 = delete_pending 只数
// pending（approved/consumed/expired/denied 不占待确认）——② 腿批准后计数
// 回落即钉此语义。「不以 agent 数量减少为唯一成功标准」= AUTO 档位面独立
// 于拓扑计数回显（① 腿四档位字段齐全）。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func TestPhaseFiveControlCenterAutoFace(t *testing.T) {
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

	companyID, _, err := m.pg.Companies().UpsertCompany("phase5-co", "")
	if err != nil {
		t.Fatalf("建公司失败: %v", err)
	}
	sessID, err := m.pg.CreateSession(&db.Session{Name: "phase5-auto", Kind: db.SessionKindChat})
	if err != nil {
		t.Fatalf("建会话失败: %v", err)
	}

	// ① AUTO 判定档控制台面：intake 规则回退建任务 → summary 的 auto_profile
	// 四档位+回退痕齐全（AUTO 决策/深度/拓扑三面一次回显）。
	intake := NewTaskIntake(s, nil)
	res, err := intake.EnsureTask(context.Background(), sessID, UserTaskRequest{
		Description: "phase5 控制台腿",
		Goal:        "验证控制台 AUTO 档位与删除待确认",
		CompanyIDs:  []int64{companyID},
	})
	if err != nil {
		t.Fatalf("intake 创建: %v", err)
	}
	if !res.Decided || !res.Fallback {
		t.Fatalf("前置失效: 应为规则回退判定 %+v", res)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(res.Task.ID, DeleteTaskOptions{}) })

	code, out := do(http.MethodGet, "/api/control-center/summary?task="+res.Task.ID, "")
	if code != 200 {
		t.Fatalf("summary %d: %v", code, out)
	}
	prof, _ := out["auto_profile"].(map[string]any)
	if prof == nil {
		t.Fatalf("summary 应带 auto_profile 分区: %v", out)
	}
	if prof["difficulty_mode"] != db.TaskAutoModeAuto || prof["execution_depth"] != db.TaskExecutionDepthStandard ||
		prof["execution_depth_mode"] != db.TaskAutoModeAuto || prof["resolved_topology"] != db.TaskResolvedTopologySingle {
		t.Fatalf("auto_profile 档位不全: %v", prof)
	}
	if prof["auto_fallback"] != true {
		t.Fatalf("auto_profile.auto_fallback = %v, want true", prof["auto_fallback"])
	}

	// ② 删除待确认控制台面：pending 计数随审批生命周期起落——建 pending
	// 审批 0→1；批准后 1→0（只数 pending，人工审批仅在删除时出现）。
	taskID64, err := strconv.ParseInt(res.Task.ID, 10, 64)
	if err != nil || taskID64 <= 0 {
		t.Fatalf("任务 id 非法: %s", res.Task.ID)
	}
	if v, err := s.ccReadDeletePending(context.Background(), mustTask(t, s, res.Task.ID)); err != nil || v.PendingCount != 0 {
		t.Fatalf("初始 pending 应为 0: %+v %v", v, err)
	}
	dap, err := m.pg.CreateDeleteApproval(context.Background(), db.DeleteApprovalRequest{
		TaskID:     taskID64,
		SessionID:  "sess-phase5",
		ToolName:   "delete_file",
		TargetRefs: []string{"/tmp/phase5/cc"},
		Payload:    json.RawMessage(`{"path":"/tmp/phase5/cc"}`),
		Digest:     "digest-phase5-cc",
		ExpiresIn:  15 * time.Minute,
		AgentKey:   "worker",
		IntentID:   1,
		WorkingDir: "/work/intent-1",
	})
	if err != nil {
		t.Fatalf("建删除审批: %v", err)
	}
	t.Cleanup(func() {
		_, _ = m.pg.Exec(`DELETE FROM delete_approvals WHERE id=$1`, dap.ID)
	})
	if v, err := s.ccReadDeletePending(context.Background(), mustTask(t, s, res.Task.ID)); err != nil || v.PendingCount != 1 {
		t.Fatalf("pending 审批在册应计 1: %+v %v", v, err)
	}
	if err := m.pg.ApproveDelete(context.Background(), dap.ID, "operator-phase5"); err != nil {
		t.Fatalf("批准: %v", err)
	}
	if v, err := s.ccReadDeletePending(context.Background(), mustTask(t, s, res.Task.ID)); err != nil || v.PendingCount != 0 {
		t.Fatalf("批准后应回落 0（只数 pending）: %+v %v", v, err)
	}

	// ③ 数据源分区故障面：注入全故障 reader → auto_profile/delete_pending 单
	// 分区进 Errors，不拖垮摘要结构（既有 ccDataSource 模式覆盖新分区）。
	boom := func(_ context.Context, _ *Task) (*ccAutoProfileDTO, error) { return nil, errors.New("boom") }
	boomD := func(_ context.Context, _ *Task) (*ccDeletePendingDTO, error) { return nil, errors.New("boom") }
	ds := s.defaultCCDataSource()
	ds.readAutoProfile = boom
	ds.readDeletePend = boomD
	resp := s.buildControlCenterSummary(context.Background(), &Task{ID: res.Task.ID, ExpID: res.Task.ExpID}, ds)
	if resp.Errors == nil || resp.Errors["auto_profile"] == "" || resp.Errors["delete_pending"] == "" {
		t.Fatalf("新分区故障应进 Errors: %v", resp.Errors)
	}
}

// mustTask 取 manager 内任务指针（summary 构建入参；intake 建的任务在册）。
func mustTask(t *testing.T, s *Server, id string) *Task {
	t.Helper()
	task, ok := s.m.Task(id)
	if !ok || task == nil {
		t.Fatalf("任务 %s 应在 manager 在册", id)
	}
	return task
}
