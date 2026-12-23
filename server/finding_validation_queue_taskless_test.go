package server

// RETEST-TASKLESS-1（0.18.122）：无任务身份的 finding 直接判死转人工，
// 不再白烧 attempts。复用既有 newRetestServer 夹具，独立新文件。

import (
	"context"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

func TestValidateOneAbandonsTasklessFinding(t *testing.T) {
	s, _ := newRetestServer(t)
	setRetestProvider(s, retestProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		t.Error("无任务 finding 不应启动复测会话/调用模型")
		return llm.Message{}, "", llm.Usage{}, nil
	}})
	pg := s.m.pg

	fid, err := pg.AddFinding(0, 0, "SQL注入", "无任务夹具", "high", "s", "夹具证据：请求与响应全文已捕获于流量证据", "worker-a", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.DeleteFinding(fid) })
	if err := pg.EnsureFindingValidationQueueSchema(); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`DELETE FROM finding_validation_queue WHERE finding_id=$1`, fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM finding_validation_queue WHERE finding_id=$1`, fid) })
	if err := pg.EnqueueFindingValidation(t.Context(), fid, 0); err != nil {
		t.Fatal(err)
	}
	items, err := pg.LeaseDueValidations(t.Context(), "taskless-owner", 50, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var it *db.QueuedValidation
	for _, x := range items {
		if x.FindingID == fid {
			it = x
		}
	}
	if it == nil {
		t.Fatal("未取到测试租约")
	}

	s.validateOne(pg, "taskless-owner", it)

	row, err := pg.LatestValidationForFinding(t.Context(), fid)
	if err != nil || row == nil {
		t.Fatalf("读队列行: %v %+v", err, row)
	}
	if row.Status != db.ValidationDead || row.ReasonCode != "taskless_finding" {
		t.Fatalf("无任务 finding 应直接判死并带明确原因: %+v", row)
	}
	// 不再创建 retester 会话。
	if rets, err := pg.ListFindingRetests(fid); err != nil || len(rets) != 0 {
		t.Fatalf("不得创建 retester 会话: %v %+v", err, rets)
	}
}
