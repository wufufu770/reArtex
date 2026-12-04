package db

import (
	"errors"
	"testing"
)

// E-06（0.15.172）写回守卫审计闭环：越权锚定拒绝必须留 writeback_rejected 审计
// 痕（拒绝是事实，与事务回滚无关）；放行路径不得有噪声审计。守卫判定本身
// （anchorAssetsInScope 唯一入口、整单拒绝、防存在性探测）由 anchor_scope_test
// 钉死，本文件只钉审计面。

func writebackAuditCount(t *testing.T, d *DB) int {
	t.Helper()
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM audit_events WHERE action='writeback_rejected'`).Scan(&n); err != nil {
		t.Fatalf("查审计: %v", err)
	}
	return n
}

func TestRecordFindingTxWritebackRejectedAudit(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()

	fx := newAnchorScopeFixture(t, d)
	before := writebackAuditCount(t, d)

	_, err := d.Exploration(fx.expA).RecordFinding(t.Context(), RecordFindingInput{
		TaskID:        fx.taskA,
		ExplorationID: fx.expA,
		Summary:       "越权锚定外任务资产的漏洞",
		Severity:      "low",
		AssetIDs:      []int64{fx.assetB},
		Worker:        "test",
	})
	if !errors.Is(err, ErrAnchorOutOfScope) {
		t.Fatalf("范围外资产必须被拒，实际：%v", err)
	}
	if after := writebackAuditCount(t, d); after != before+1 {
		t.Fatalf("拒绝应恰增 1 条 writeback_rejected 审计：before=%d after=%d", before, after)
	}
	var taskID, reason string
	var assetIDs []byte
	if err := d.QueryRow(`
SELECT payload::jsonb->>'task_id', payload::jsonb->>'reason', payload::jsonb->'asset_ids'
FROM audit_events WHERE action='writeback_rejected' ORDER BY id DESC LIMIT 1`).Scan(&taskID, &reason, &assetIDs); err != nil {
		t.Fatalf("读审计 payload: %v", err)
	}
	if reason != "foreign_asset" {
		t.Fatalf("reason 应为 foreign_asset: %q", reason)
	}
	if taskID == "" || len(assetIDs) == 0 {
		t.Fatalf("审计应含 task_id 与 asset_ids: task=%q assets=%s", taskID, assetIDs)
	}
	// 重试同样被拒且同样记审计（拒绝不是一次性事件）。
	_, _ = d.Exploration(fx.expA).RecordFinding(t.Context(), RecordFindingInput{
		TaskID: fx.taskA, ExplorationID: fx.expA, Summary: "重试同样越权", Severity: "low",
		AssetIDs: []int64{fx.assetB}, Worker: "test",
	})
	if after := writebackAuditCount(t, d); after != before+2 {
		t.Fatalf("重试拒绝也应记审计：after=%d", after)
	}
}

func TestRecordFindingTxInScopeNoWritebackAudit(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()

	fx := newAnchorScopeFixture(t, d)
	before := writebackAuditCount(t, d)
	if _, err := d.Exploration(fx.expA).RecordFinding(t.Context(), RecordFindingInput{
		TaskID:        fx.taskA,
		ExplorationID: fx.expA,
		Summary:       "范围内资产的合法漏洞",
		Severity:      "low",
		AssetIDs:      []int64{fx.assetA},
		Worker:        "test",
	}); err != nil {
		t.Fatalf("范围内资产应放行: %v", err)
	}
	if after := writebackAuditCount(t, d); after != before {
		t.Fatalf("放行路径不得有 writeback_rejected 审计：before=%d after=%d", before, after)
	}
}
