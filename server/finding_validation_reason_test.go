package server

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// TestValidationRetestBlockedRequiresToolBinding 工具未绑定 retester 时自动队列
// 前置条件必须返回非空原因码/原因，且 validateOne 绝不跳过验证直接 done。
func TestValidationRetestBlockedRequiresToolBinding(t *testing.T) {
	s, fid := newRetestServer(t)
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		t.Error("未绑定时不应启动复测会话/调用模型")
		return llm.Message{}, "", llm.Usage{}, nil
	}})
	if err := s.m.pg.RemoveAgentFromTool(db.FindingRetestAgentKey, "get_finding_retest_context"); err != nil {
		t.Fatal(err)
	}
	blocked := s.validationRetestBlocked(s.m.pg)
	if blocked == "" || !strings.Contains(blocked, "get_finding_retest_context") {
		t.Fatalf("未绑定工具必须被前置条件拦住并点名工具: %q", blocked)
	}
	pg, ctx := s.m.pg, t.Context()
	if err := pg.EnsureFindingValidationQueueSchema(); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`DELETE FROM finding_validation_queue WHERE finding_id=$1`, fid); err != nil {
		t.Fatal(err)
	}
	if err := pg.EnqueueFindingValidation(ctx, fid, 0); err != nil {
		t.Fatal(err)
	}
	items, err := pg.LeaseDueValidations(ctx, "test-owner", 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var it *db.QueuedValidation
	for _, x := range items {
		if x.FindingID == fid {
			it = x
			break
		}
	}
	if it == nil {
		t.Fatal("未取到测试队列租约")
	}
	s.validateOne(pg, "test-owner", it)
	row, err := pg.LatestValidationForFinding(ctx, fid)
	if err != nil || row == nil {
		t.Fatalf("读队列行: %v %+v", err, row)
	}
	if row.Status == db.ValidationDone {
		t.Fatalf("未绑定工具时不得跳过验证直接 done: %+v", row)
	}
	if row.ReasonCode != "retester_tool_unbound" {
		t.Fatalf("reason_code=%q，期望 retester_tool_unbound: %+v", row.ReasonCode, row)
	}
	if row.LastError == "" {
		t.Fatalf("配置错误必须落 last_error: %+v", row)
	}
}

// TestSeedFindingRetesterRebindsExistingTools 既有工具行绑定被删时，
// seedFindingRetester 通过 AddAgentToToolBinding 幂等补绑。
func TestSeedFindingRetesterRebindsExistingTools(t *testing.T) {
	s, _ := newRetestServer(t)
	keys := []string{"get_finding_retest_context", "record_finding_retest_result"}
	for _, key := range keys {
		if err := s.m.pg.RemoveAgentFromTool(db.FindingRetestAgentKey, key); err != nil {
			t.Fatal(err)
		}
	}
	for _, key := range keys {
		tool, err := s.m.pg.GetTool(key)
		if err != nil || tool == nil {
			t.Fatalf("读工具 %s: %v %+v", key, err, tool)
		}
		if slices.Contains(tool.Agents, db.FindingRetestAgentKey) {
			t.Fatalf("夹具失败：%s 仍绑定 retester: %v", key, tool.Agents)
		}
	}
	if err := s.seedFindingRetester(); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		tool, err := s.m.pg.GetTool(key)
		if err != nil || tool == nil {
			t.Fatalf("补绑后读工具 %s: %v %+v", key, err, tool)
		}
		if !slices.Contains(tool.Agents, db.FindingRetestAgentKey) {
			t.Fatalf("seedFindingRetester 未幂等补绑 %s retester: %v", key, tool.Agents)
		}
	}
}

// TestSpawnValidationRetestSealsWhenSetHandleFails 新建会话后 SetValidationRetest
// 失败（队列行不在 leased）必须把新会话封口为 failed，不能遗留 pending 僵尸。
func TestSpawnValidationRetestSealsWhenSetHandleFails(t *testing.T) {
	s, fid := newRetestServer(t)
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		t.Error("句柄登记失败后不应启动会话")
		return llm.Message{}, "", llm.Usage{}, nil
	}})
	f, err := s.m.pg.GetFinding(fid)
	if err != nil || f == nil {
		t.Fatalf("读 finding: %v %+v", err, f)
	}
	code, reason := s.spawnValidationRetest(context.Background(), s.m.pg, &db.QueuedValidation{ID: 0, FindingID: fid}, f)
	if code != "spawn_failed" || reason == "" {
		t.Fatalf("SetValidationRetest 失败应返回 spawn_failed: code=%q reason=%q", code, reason)
	}
	rows, err := s.m.pg.ListFindingRetests(fid)
	if err != nil || len(rows) != 1 {
		t.Fatalf("复测记录: %v %+v", err, rows)
	}
	if rows[0].Status != "failed" || rows[0].Error != "登记队列会话句柄失败" {
		t.Fatalf("遗留僵尸复测未封口: %+v", rows[0])
	}
}

// TestReapFailedRetestWritesClassificationCode 收割失败会话时 reason_code 必须来自
// RetestFailureClass，last_error 保留 detail/status/retest_id 供排障。
func TestReapFailedRetestWritesClassificationCode(t *testing.T) {
	cases := []struct {
		name         string
		terminal     string
		reason       string
		wantStatus   string
		wantCode     string
		wantContains string
	}{
		{"execution failed", "failed", "test model failed", "failed", "retest_execution_failed", "复测会话执行失败：test model failed"},
		{"no verdict", "completed", "", "failed", "retest_no_verdict", "复测会话正常结束但未调用 record_finding_retest_result 保存结论"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, fid := newRetestServer(t)
			pg, ctx := s.m.pg, t.Context()
			retest, _, created, err := pg.CreateFindingRetest(ctx, fid, "")
			if err != nil || !created {
				t.Fatalf("建复测: %v created=%v", err, created)
			}
			if ok, err := pg.StartFindingRetest(ctx, retest.ID); err != nil || !ok {
				t.Fatalf("启动复测: %v ok=%v", err, ok)
			}
			if err := pg.FinishFindingRetest(retest.ID, tc.terminal, tc.reason); err != nil {
				t.Fatal(err)
			}
			if err := pg.EnsureFindingValidationQueueSchema(); err != nil {
				t.Fatal(err)
			}
			if _, err := pg.Exec(`DELETE FROM finding_validation_queue WHERE finding_id=$1`, fid); err != nil {
				t.Fatal(err)
			}
			if err := pg.EnqueueFindingValidation(ctx, fid, 0); err != nil {
				t.Fatal(err)
			}
			owner := "reaper-owner"
			items, err := pg.LeaseDueValidations(ctx, owner, 50, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			var it *db.QueuedValidation
			for _, x := range items {
				if x.FindingID == fid {
					it = x
					break
				}
			}
			if it == nil {
				t.Fatal("未取到测试队列租约")
			}
			if err := pg.SetValidationRetest(ctx, it.ID, retest.ID); err != nil {
				t.Fatal(err)
			}
			s.reapLeasedValidations(pg, owner)
			row, err := pg.LatestValidationForFinding(ctx, fid)
			if err != nil || row == nil {
				t.Fatalf("读队列行: %v %+v", err, row)
			}
			if row.ReasonCode != tc.wantCode {
				t.Fatalf("reason_code=%q，期望 %q: %+v", row.ReasonCode, tc.wantCode, row)
			}
			if !strings.Contains(row.LastError, tc.wantContains) ||
				!strings.Contains(row.LastError, "status="+tc.wantStatus) ||
				!strings.Contains(row.LastError, fmt.Sprintf("retest_id=%d", retest.ID)) {
				t.Fatalf("last_error 应含 detail/status/retest_id: %q", row.LastError)
			}
		})
	}
}
