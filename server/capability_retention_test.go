package server

// AUTO-35（11.4 单 Agent 能力保留测试）server 侧腿：原始证据结构化保留
// （activity tool_result 环）与 E-03→E-05 验证链（证据状态生命周期触发自动
// 入队——主 agent 说"已验证"不算，链上有台账行才算）。agent 侧其余七腿见
// agent/capability_retention_test.go。

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestCapabilityEvidenceRetentionAndValidationChain 钉卡面④⑥：
// ④ 工具原始输出全文进 activity 环（结构化证据存储），不被任何摘要层吞掉；
// ⑥ E-03 证据状态生命周期：bogus 值拒绝（三态白名单）、unverified 不入队、
//
//	verified 的瞬间自动触发 E-05 验证队列入队（台账行=链上存在，不是口头）。
func TestCapabilityEvidenceRetentionAndValidationChain(t *testing.T) {
	f := newExceptionCenterFixture(t, "capret-能力保留", "11.4 证据保留与验证链")
	expID := f.task.ExpID
	// 验证队列表按需补齐（fixture 环境未必已建——Ensure 幂等）。
	if err := f.pg.EnsureFindingValidationQueueSchema(); err != nil {
		t.Fatalf("补验证队列表: %v", err)
	}

	// ④ 原始证据全文进环、原样读回。
	const rawEvidence = "HTTP/1.1 200 OK\\nuid=0(root) gid=0(groups) EVID-RAW-MARKER-4471"
	if _, err := f.pg.Exploration(expID).AppendActivity(db.Activity{
		Kind: "tool_result", Tool: "curl", ToolUseID: "capret-1", Detail: rawEvidence,
	}); err != nil {
		t.Fatalf("写 tool_result 环: %v", err)
	}
	ring, err := f.pg.ListActivityToolResults(context.Background(), expID, 10)
	if err != nil {
		t.Fatalf("读 tool_result 环: %v", err)
	}
	found := false
	for _, r := range ring {
		if strings.Contains(r, "EVID-RAW-MARKER-4471") {
			found = true
		}
	}
	if !found {
		t.Fatalf("原始输出应全文保留在环内（不被摘要损失）: %d 行", len(ring))
	}

	// 建 finding（worker marker 清场；node 置空直插不挂探索节点）。
	var fid int64
	if err := f.pg.QueryRow(`INSERT INTO findings(task_id, vulnclass, name, severity, summary, evidence, worker)
		VALUES ($1,'sqli','capret-finding','high','s','原始证据文本','capret-test') RETURNING id`,
		f.taskIDInt(t)).Scan(&fid); err != nil {
		t.Fatalf("建 finding: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pg.Exec(`DELETE FROM finding_validation_queue WHERE finding_id IN (SELECT id FROM findings WHERE worker='capret-test')`)
		_, _ = f.pg.Exec(`DELETE FROM findings WHERE worker='capret-test'`)
	})
	queueCount := func(t *testing.T) int64 {
		t.Helper()
		var n int64
		if err := f.pg.QueryRow(`SELECT COUNT(*) FROM finding_validation_queue WHERE finding_id=$1`, fid).Scan(&n); err != nil {
			t.Fatalf("查验证队列: %v", err)
		}
		return n
	}

	// ⑥-1 三态白名单：带外值直接拒绝（静默写未知态会让 fail-closed 失对照）。
	if _, err := f.pg.SetFindingEvidenceStatus(fid, "模型说已验证"); err == nil {
		t.Fatal("带外 evidence_status 必须拒绝")
	}
	// ⑥-2 unverified 不入队（先补证据）。
	if _, err := f.pg.SetFindingEvidenceStatus(fid, "unverified"); err != nil {
		t.Fatalf("置 unverified: %v", err)
	}
	if n := queueCount(t); n != 0 {
		t.Fatalf("unverified 不得入队: %d", n)
	}
	// ⑥-3 verified 的瞬间自动入队（E-03 通过 → E-05 队列，台账行=链上存在）。
	if _, err := f.pg.SetFindingEvidenceStatus(fid, db.FindingEvidenceStatusVerified); err != nil {
		t.Fatalf("置 verified: %v", err)
	}
	if n := queueCount(t); n != 1 {
		t.Fatalf("verified 应自动入队恰一行（E-03→E-05 链）: %d", n)
	}
}
