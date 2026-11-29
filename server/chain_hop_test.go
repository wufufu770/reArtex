package server

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// D-08-W2（0.15.138）：确定性续跳派发器。PG 用例：无库自动跳过。
// 派发器绝不执行动作——测试只断言「frontier 出现了什么意图」，无任何执行面。

func newChainHopTest(t *testing.T, desc string) (*Server, *db.DB, *Task, int64) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	if err := pg.EnsureChainHopsSchema(); err != nil {
		t.Fatalf("chain hops schema: %v", err)
	}
	if err := pg.EnsureFindingValidationSchema(); err != nil {
		t.Fatalf("finding validation schema: %v", err)
	}
	task, tid := concurrencyTestTask(t, s, pg, desc)
	return s, pg, task, tid
}

// confirmedFinding 造一条 confirmed finding（节点 + findings 行 + 分诊态）。
func confirmedFinding(t *testing.T, pg *db.DB, task *Task, tid int64, vulnclass, severity string, impact int) (int64, int64) {
	t.Helper()
	nodeID, err := task.Store.AddNode(db.KindFinding, map[string]any{
		"vulnclass": vulnclass, "severity": severity, "summary": "测试 finding",
	}, 9, "confirmed", "worker-a", nil)
	if err != nil {
		t.Fatalf("建 finding 节点: %v", err)
	}
	fid, err := pg.AddFinding(tid, nodeID, vulnclass, fmt.Sprintf("目标 %s 漏洞", vulnclass), severity, "测试 finding 摘要", "证据", "worker-a", nil)
	if err != nil {
		t.Fatalf("建 findings 行: %v", err)
	}
	// AddFinding 不带 impact 参数（列默认 1）——按 C-04 口径补写。
	if _, err := pg.Exec(`UPDATE findings SET impact_level=$2 WHERE id=$1`, fid, impact); err != nil {
		t.Fatalf("写 impact_level: %v", err)
	}
	if n, err := pg.SetFindingStatus(fid, db.FindingConfirmed); err != nil || n != 1 {
		t.Fatalf("置 confirmed: n=%d err=%v", n, err)
	}
	return fid, nodeID
}

// hopIntentOf 过滤 frontier 里 from_finding==fid 的续跳意图。
func hopIntentOf(t *testing.T, task *Task, fid int64) []*db.Node {
	t.Helper()
	fr, err := task.Store.Frontier(50)
	if err != nil {
		t.Fatalf("读 frontier: %v", err)
	}
	var out []*db.Node
	for _, n := range fr {
		var p struct {
			Hop *struct {
				FromFinding int64 `json:"from_finding"`
			} `json:"hop"`
		}
		if json.Unmarshal(n.Payload, &p) != nil || p.Hop == nil || p.Hop.FromFinding != fid {
			continue
		}
		out = append(out, n)
	}
	return out
}

// hopFields 解析续跳意图 payload 的关键字段。
func hopFields(t *testing.T, n *db.Node) (toKind string, depth int, target int, tier3 bool) {
	t.Helper()
	var p struct {
		Kind string `json:"kind"`
		Hop  *struct {
			ToKind string `json:"to_kind"`
		} `json:"hop"`
		HopDepth          int  `json:"hop_depth"`
		TargetImpactLevel int  `json:"target_impact_level"`
		Tier3Required     bool `json:"tier3_required"`
	}
	if err := json.Unmarshal(n.Payload, &p); err != nil {
		t.Fatalf("解 payload: %v", err)
	}
	if p.Hop != nil {
		toKind = p.Hop.ToKind
	}
	return toKind, p.HopDepth, p.TargetImpactLevel, p.Tier3Required
}

// TestChainHopDispatchSixSeeds：四种来源类别各造 critical confirmed finding →
// frontier 出现且仅出现对应映射的意图（sqli→2、upload→2、xss→1、ssrf→1，
// 共 6 条），kind/优先级/层级推进逐项断言。
func TestChainHopDispatchSixSeeds(t *testing.T) {
	s, pg, task, tid := newChainHopTest(t, "六种子映射")
	_ = pg
	cases := []struct {
		vulnclass string
		severity  string
		impact    int
		wantKinds []string
		wantPrio  int
		wantTier3 bool
	}{
		{"sqli", "critical", 3, []string{"exploit", "recon"}, 90, true}, // target L4 → Tier3 标注
		{"upload", "high", 2, []string{"exploit", "verify"}, 70, false}, // target L3
		{"xss", "high", 2, []string{"exploit"}, 70, false},              // target L3
		{"ssrf", "high", 2, []string{"exploit"}, 70, false},             // target L3
	}
	for _, tc := range cases {
		fid, _ := confirmedFinding(t, pg, task, tid, tc.vulnclass, tc.severity, tc.impact)
		s.m.chainHop.OnFindingConfirmed(fid)
		hops := hopIntentOf(t, task, fid)
		if len(hops) != len(tc.wantKinds) {
			t.Fatalf("%s 应派 %d 跳，实际 %d", tc.vulnclass, len(tc.wantKinds), len(hops))
		}
		for i, n := range hops {
			toKind, depth, target, tier3 := hopFields(t, n)
			if toKind != tc.wantKinds[i] {
				t.Errorf("%s 第 %d 跳 to_kind 应 %s，实际 %s", tc.vulnclass, i, tc.wantKinds[i], toKind)
			}
			if depth != 1 {
				t.Errorf("%s 首跳 hop_depth 应 1，实际 %d", tc.vulnclass, depth)
			}
			if want := tc.impact + 1; target != want {
				t.Errorf("%s target_impact_level 应 %d，实际 %d", tc.vulnclass, want, target)
			}
			if tier3 != tc.wantTier3 {
				t.Errorf("%s 目标 L%d tier3_required 应 %v，实际 %v", tc.vulnclass, target, tc.wantTier3, tier3)
			}
			if n.Priority != tc.wantPrio {
				t.Errorf("%s（%s）优先级应 %d，实际 %d", tc.vulnclass, tc.severity, tc.wantPrio, n.Priority)
			}
			if n.Origin != "chain-hop" {
				t.Errorf("origin 应 chain-hop，实际 %q", n.Origin)
			}
		}
	}
}

// TestChainHopMediumNoTrigger：medium finding 不派发（min_severity=high 闸）。
func TestChainHopMediumNoTrigger(t *testing.T) {
	s, pg, task, tid := newChainHopTest(t, "medium 不触发")
	fid, _ := confirmedFinding(t, pg, task, tid, "sqli", "medium", 2)
	s.m.chainHop.OnFindingConfirmed(fid)
	if hops := hopIntentOf(t, task, fid); len(hops) != 0 {
		t.Errorf("medium 不得派发，实际 %d 跳", len(hops))
	}
}

// TestChainHopDuplicateDispatchOnce：同一 finding 重复派发只派一次（HopDispatched
// 去重 + 派发即写边）。
func TestChainHopDuplicateDispatchOnce(t *testing.T) {
	s, pg, task, tid := newChainHopTest(t, "重复派发去重")
	fid, _ := confirmedFinding(t, pg, task, tid, "sqli", "critical", 3)
	s.m.chainHop.OnFindingConfirmed(fid)
	s.m.chainHop.OnFindingConfirmed(fid)
	s.m.chainHop.OnFindingConfirmed(fid)
	if hops := hopIntentOf(t, task, fid); len(hops) != 2 {
		t.Errorf("三次派发应仍只 2 跳，实际 %d", len(hops))
	}
}

// TestChainHopBloodEdge：派发后血缘边存在（finding 节点 --derived_from--> 意图）。
func TestChainHopBloodEdge(t *testing.T) {
	s, pg, task, tid := newChainHopTest(t, "血缘边")
	fid, nodeID := confirmedFinding(t, pg, task, tid, "sqli", "critical", 3)
	s.m.chainHop.OnFindingConfirmed(fid)
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM exploration_edges
WHERE src_id=$1 AND rel='derived_from' AND dst_id IN (SELECT id FROM exploration_nodes WHERE kind='intent' AND payload->'hop' IS NOT NULL)`,
		nodeID).Scan(&n); err != nil {
		t.Fatalf("数血缘边: %v", err)
	}
	if n != 2 {
		t.Errorf("sqli 应有 2 条续跳血缘边，实际 %d", n)
	}
}

// TestChainHopDepthLimit：hop_depth 逐跳 +1 到 max_hops 停——深度 2 的链派发
// 且新意图 depth=3；深度 3 的链不再派发（防环）。
func TestChainHopDepthLimit(t *testing.T) {
	s, pg, task, tid := newChainHopTest(t, "防环上限")
	makeDeepFinding := func(hopDepthOfSource int) (int64, int64) {
		t.Helper()
		// 链上源意图（payload.hop.hop_depth=hopDepthOfSource）--yields--> finding 节点
		//（RecordFinding 的真实连边形态）。
		srcIntent, err := task.Store.AddNode(db.KindIntent, map[string]any{
			"text": "链上意图", "hop": map[string]any{"to_kind": "exploit", "hop_depth": hopDepthOfSource},
			"hop_depth": hopDepthOfSource,
		}, 0, "done", "chain-hop", nil)
		if err != nil {
			t.Fatalf("建链上意图: %v", err)
		}
		nodeID, err := task.Store.AddNode(db.KindFinding, map[string]any{
			"vulnclass": "sqli", "severity": "critical", "summary": "深链 finding",
		}, 9, "confirmed", "worker-a", nil)
		if err != nil {
			t.Fatalf("建深链 finding 节点: %v", err)
		}
		if err := task.Store.Link(srcIntent, db.RelYields, nodeID); err != nil {
			t.Fatalf("连产出边: %v", err)
		}
		fid, err := pg.AddFinding(tid, nodeID, "sqli", "深链 sqli", "critical", "摘要", "证据", "worker-a", nil)
		if err != nil {
			t.Fatalf("建 findings 行: %v", err)
		}
		if _, err := pg.SetFindingStatus(fid, db.FindingConfirmed); err != nil {
			t.Fatalf("置 confirmed: %v", err)
		}
		return fid, nodeID
	}

	// 深度 2 的链：还能派一跳（新意图 depth=3）。
	fid2, _ := makeDeepFinding(2)
	s.m.chainHop.OnFindingConfirmed(fid2)
	hops := hopIntentOf(t, task, fid2)
	if len(hops) != 2 {
		t.Fatalf("深度 2 应派 2 跳，实际 %d", len(hops))
	}
	for _, n := range hops {
		if _, depth, _, _ := hopFields(t, n); depth != 3 {
			t.Errorf("新意图 hop_depth 应 3，实际 %d", depth)
		}
	}

	// 深度 3 的链：max_hops=3 → 停止派发。
	fid3, _ := makeDeepFinding(3)
	s.m.chainHop.OnFindingConfirmed(fid3)
	if hops := hopIntentOf(t, task, fid3); len(hops) != 0 {
		t.Errorf("深度 3 ≥ max_hops 不得再派，实际 %d 跳", len(hops))
	}
}

// TestChainHopL4Tier3：目标层级到 L4 的续跳意图强制 tier3_required=true
// （卡面⑤：L4 数据·资金一律走 Tier3，执行面据此强制人工）。
func TestChainHopL4Tier3(t *testing.T) {
	s, pg, task, tid := newChainHopTest(t, "L4 Tier3 标注")
	// impact=3 → target=4 → tier3_required=true。
	fid, _ := confirmedFinding(t, pg, task, tid, "sqli", "critical", 3)
	s.m.chainHop.OnFindingConfirmed(fid)
	for _, n := range hopIntentOf(t, task, fid) {
		_, _, target, tier3 := hopFields(t, n)
		if target != 4 || !tier3 {
			t.Errorf("impact=3 → target 应 4 且 tier3_required=true，实际 target=%d tier3=%v", target, tier3)
		}
	}
	// impact=1 → target=2 → 无 tier3 标注。
	fid2, _ := confirmedFinding(t, pg, task, tid, "upload", "high", 1)
	s.m.chainHop.OnFindingConfirmed(fid2)
	for _, n := range hopIntentOf(t, task, fid2) {
		_, _, target, tier3 := hopFields(t, n)
		if target != 2 || tier3 {
			t.Errorf("impact=1 → target 应 2 且无 tier3 标注，实际 target=%d tier3=%v", target, tier3)
		}
	}
}

// TestChainHopValidateFindingCallback：验证态触发点回环——validate_finding 的
// confirmed 裁决（verifier.go 一行 → db.NotifyChainHop → Manager 闭包 → 派发器）
// 全链打通；提出人自验被确定性层挡下、不触发派发。
func TestChainHopValidateFindingCallback(t *testing.T) {
	_, pg, task, tid := newChainHopTest(t, "验证态回调")
	// finding 节点（pending 验证态，origin=worker-a）+ findings 行。
	nodeID, err := task.Store.AddNode(db.KindFinding, map[string]any{
		"vulnclass": "ssrf", "severity": "high", "summary": "待验证 SSRF",
	}, 9, "pending", "worker-a", nil)
	if err != nil {
		t.Fatalf("建 pending finding 节点: %v", err)
	}
	fid, err := pg.AddFinding(tid, nodeID, "ssrf", "内网 SSRF", "high", "摘要", "证据", "worker-a", nil)
	if err != nil {
		t.Fatalf("建 findings 行: %v", err)
	}

	// 提出人自验：被确定性层拒绝 → 不派发。
	if err := task.Store.ValidateFinding(db.FindingValidationInput{
		NodeID: nodeID, Verdict: db.FindingValidationConfirmed, Verifier: "worker-a",
	}); err == nil {
		t.Fatal("提出人自验应被确定性层拒绝")
	}
	if hops := hopIntentOf(t, task, fid); len(hops) != 0 {
		t.Fatalf("被拒绝的裁决不得派发，实际 %d 跳", len(hops))
	}

	// 异体复核 confirmed（validate_finding 工具的成功路径同款调用）→ 派发。
	if err := task.Store.ValidateFinding(db.FindingValidationInput{
		NodeID: nodeID, Verdict: db.FindingValidationConfirmed, Verifier: "reviewer-b",
	}); err != nil {
		t.Fatalf("异体复核应通过: %v", err)
	}
	db.NotifyChainHop(nodeID) // verifier.go confirmed 成功路径的那一行
	if hops := hopIntentOf(t, task, fid); len(hops) != 1 {
		t.Fatalf("验证态 confirmed 应派 1 跳（ssrf→exploit），实际 %d", len(hops))
	}
}
