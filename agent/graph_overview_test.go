package agent

// 图读快照增量改造（D-07-W2，0.15.146）。PG 用例：无库自动跳过（仓库通用模式）。
//
// 卡面四用例：① 连续 5 轮无写：第 2-5 轮重算 0 次（写驱动版本——planner 空转轮
// 不推版本，快照命中）；② 写一条 finding 后下一轮必须重算（任何写推版本即失效）；
// ③ 2000 fact 任务：快照 recent_facts≤50 且 total=2000/has_more=true（分页桶）；
// ④ 快照轮 vs 全量轮关键字节一致（命中=重算结果的 JSON 原样往返）。

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func newGraphOverviewTest(t *testing.T, desc string) (*db.DB, *ToolSet, int64) {
	t.Helper()
	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureGraphSnapshotSchema(); err != nil {
		t.Fatalf("graph snapshot schema: %v", err)
	}
	// 真实任务上下文（与 graph_scope_read 同款）：scopeTaskID 解析到真 task id，
	// 窗口/总数查询拿到任务范围片段（任务未配范围 ⇒ 无「范围外」⇒ 无锚点节点可见）。
	task, err := d.CreateTask(desc, "D-07-W2 快照口径", nil, 0, 0)
	if err != nil {
		t.Fatalf("建任务: %v", err)
	}
	tsx := NewToolSet(d.Exploration(task.ExplorationID), "planner")
	tsx.SetTaskID(task.ID)
	return d, tsx, task.ExplorationID
}

// addFact 写一条不带锚点的 fact（任务自有口径——可见性恒可见）。
func addFact(t *testing.T, tsx *ToolSet, summary string) int64 {
	t.Helper()
	id, err := tsx.ts.AddNode(db.KindFact, map[string]any{"summary": summary, "confidence": "observed"}, 5, "confirmed", "test", nil)
	if err != nil {
		t.Fatalf("写 fact %q: %v", summary, err)
	}
	return id
}

// overviewJSON 把概览 map 定序列化（encoding/json 对 map 按键排序——两次 marshal
// 字节可比）。
func overviewJSON(t *testing.T, out map[string]any) []byte {
	t.Helper()
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatalf("序列化概览: %v", err)
	}
	return b
}

// TestGraphOverviewSnapshotNoWriteSteady：连续 5 轮无写——第 1 轮重算 1 次，
// 第 2-5 轮重算 0 次（快照命中），且命中内容与首轮字节一致。
func TestGraphOverviewSnapshotNoWriteSteady(t *testing.T) {
	_, tsx, _ := newGraphOverviewTest(t, "快照无写稳态")
	addFact(t, tsx, "首条事实：80 端口开放")

	graphOverviewRecompiles.Store(0)
	first := tsx.graphOverviewData()
	if n := graphOverviewRecompiles.Load(); n != 1 {
		t.Fatalf("首轮应重算恰 1 次，实际 %d", n)
	}
	firstJSON := overviewJSON(t, first)
	if !strings.Contains(string(firstJSON), "80 端口开放") {
		t.Fatal("首轮输出应含刚写的 fact")
	}
	for i := 2; i <= 5; i++ {
		out := tsx.graphOverviewData()
		if n := graphOverviewRecompiles.Load(); n != 1 {
			t.Fatalf("第 %d 轮（无写）不得重算，累计应仍为 1，实际 %d", i, n)
		}
		if b := overviewJSON(t, out); string(b) != string(firstJSON) {
			t.Fatalf("第 %d 轮命中输出与首轮字节不一致", i)
		}
	}
}

// TestGraphOverviewWriteForcesRecompute：写一条 finding 后下一轮必须重算，且新
// 内容出现在重算输出里；再下一轮恢复命中（无写稳态回归）。
func TestGraphOverviewWriteForcesRecompute(t *testing.T) {
	_, tsx, _ := newGraphOverviewTest(t, "快照写后失效")
	addFact(t, tsx, "基线事实")
	_ = tsx.graphOverviewData() // 首轮：建快照
	base := graphOverviewRecompiles.Load()

	// 写一条 finding：版本前进 → 下一轮必须重算。
	if _, err := tsx.ts.AddNode(db.KindFinding, map[string]any{"summary": "SQL 注入确认"}, 5, "confirmed", "test", nil); err != nil {
		t.Fatalf("写 finding: %v", err)
	}
	out := tsx.graphOverviewData()
	if n := graphOverviewRecompiles.Load(); n != base+1 {
		t.Fatalf("写后下一轮必须重算（%d → %d），实际 %d", base, base+1, n)
	}
	b := overviewJSON(t, out)
	if !strings.Contains(string(b), "SQL 注入确认") || !strings.Contains(string(b), "finding_list") {
		t.Fatal("重算输出应含新 finding")
	}
	// 无写再读：恢复命中。
	_ = tsx.graphOverviewData()
	if n := graphOverviewRecompiles.Load(); n != base+1 {
		t.Fatalf("无写轮次不得重算，实际累计 %d", n)
	}
}

// TestGraphOverview2000FactsPagination：2000 fact 任务——recent_facts ≤ 50 且
// facts 总数 =2000、facts_has_more=true（分页桶：前 50 + 精确 total）。
func TestGraphOverview2000FactsPagination(t *testing.T) {
	d, tsx, expID := newGraphOverviewTest(t, "快照 2000 facts 分页")
	// 批量直插 2000 条 fact（绕开 AddNode 的逐条事务——测试只关心读面形状）。
	// 基线 = 建任务自带的种子节点数（CreateTask 会落初始节点）——断言按「基线 +
	// 2000」算精确总数，不假设图从零开始。
	var baseline int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind=$2`, expID, db.KindFact).Scan(&baseline); err != nil {
		t.Fatal(err)
	}
	const total = 2000
	for chunk := 0; chunk < total/250; chunk++ {
		var sb strings.Builder
		sb.WriteString(`INSERT INTO exploration_nodes (exploration_id, kind, payload, priority, state) VALUES `)
		for i := 0; i < 250; i++ {
			n := chunk*250 + i + 1
			fmt.Fprintf(&sb, `(%d,'%s','{"summary":"批量事实 %04d","confidence":"observed"}',5,'confirmed')`, expID, db.KindFact, n)
			if i < 249 {
				sb.WriteString(",")
			}
		}
		if _, err := d.Exec(sb.String()); err != nil {
			t.Fatalf("批量插 facts（chunk %d）: %v", chunk, err)
		}
	}
	var inserted int
	if err := d.QueryRow(`SELECT count(*) FROM exploration_nodes WHERE exploration_id=$1 AND kind=$2`, expID, db.KindFact).Scan(&inserted); err != nil {
		t.Fatal(err)
	}
	if inserted != baseline+total {
		t.Fatalf("前置自检：应插入 %d 条 fact，实际 %d", baseline+total, inserted)
	}

	out := tsx.graphOverviewData()
	if got := fmt.Sprint(out["facts"]); got != fmt.Sprint(baseline+total) {
		t.Fatalf("facts 总数应为 %d（精确计数，不再被窗口帽截断），实际 %s", baseline+total, got)
	}
	if got, ok := out["facts_has_more"].(bool); !ok || !got {
		t.Fatalf("facts_has_more 应为 true，实际 %v", out["facts_has_more"])
	}
	// recent_facts 形状断言走 JSON 归一：重算路径是 []map[string]any、命中路径是
	// []any（JSON 往返产物）——断言对两条路径同型。
	var recent []any
	if b, err := json.Marshal(out["recent_facts"]); err == nil {
		_ = json.Unmarshal(b, &recent)
	}
	if len(recent) > graphOverviewSnapshotWindow {
		t.Fatalf("recent_facts 应 ≤%d，实际 %d", graphOverviewSnapshotWindow, len(recent))
	}
	if len(recent) == 0 {
		t.Fatal("recent_facts 不应为空（最新一窗应含内容）")
	}
	// 命中轮同形状（写驱动版本未动）。
	out2 := tsx.graphOverviewData()
	if overviewJSON(t, out2) == nil || len(overviewJSON(t, out2)) == 0 {
		t.Fatal("命中轮输出不应为空")
	}
}

// TestGraphOverviewSnapshotByteConsistency：快照轮 vs 全量轮关键字节一致——
// 重算输出序列化 == 命中输出序列化（含血缘/隐藏过滤/分页桶的完整形状）。
func TestGraphOverviewSnapshotByteConsistency(t *testing.T) {
	_, tsx, _ := newGraphOverviewTest(t, "快照字节一致")
	// 铺一个有血缘的图：fact --derived_from--> intent --yields--> fact/finding。
	f1 := addFact(t, tsx, "入口事实：后台弱口令")
	it, err := tsx.ts.AddNode(db.KindIntent, map[string]any{"summary": "尝试后台登录", "text": "尝试后台登录"}, 5, "done", "test", nil)
	if err != nil {
		t.Fatalf("写 intent: %v", err)
	}
	if err := tsx.ts.Link(f1, db.RelDerivedFrom, it); err != nil {
		t.Fatalf("连 derived_from: %v", err)
	}
	f2 := addFact(t, tsx, "结论事实：登录成功拿到会话")
	if err := tsx.ts.Link(it, db.RelYields, f2); err != nil {
		t.Fatalf("连 yields: %v", err)
	}
	if _, err := tsx.ts.AddNode(db.KindFinding, map[string]any{"summary": "后台弱口令接管"}, 5, "confirmed", "test", nil); err != nil {
		t.Fatalf("写 finding: %v", err)
	}

	// 全量轮 → 命中轮：字节必须一致。
	full := tsx.graphOverviewData()
	fullJSON := overviewJSON(t, full)
	graphOverviewRecompiles.Store(0)
	hit := tsx.graphOverviewData()
	if n := graphOverviewRecompiles.Load(); n != 0 {
		t.Fatalf("第二读应命中（重算 0 次），实际 %d", n)
	}
	if hitJSON := overviewJSON(t, hit); string(hitJSON) != string(fullJSON) {
		t.Fatalf("快照轮与全量轮字节不一致\n全量: %s\n命中: %s", fullJSON, hitJSON)
	}
	// 关键血缘断言：open/recent_done 意图带 parents/yields，fact 带 from_intent。
	if !strings.Contains(string(fullJSON), "derived_from") && !strings.Contains(string(fullJSON), "parents") {
		t.Fatalf("输出应含意图血缘字段，实际 %s", fullJSON)
	}
	// 再写一条 → 强制重算 → 又一轮命中：一致性在新图状态上仍成立。
	addFact(t, tsx, "追加事实：发现管理接口")
	full2 := tsx.graphOverviewData()
	full2JSON := overviewJSON(t, full2)
	hit2 := tsx.graphOverviewData()
	if hit2JSON := overviewJSON(t, hit2); string(hit2JSON) != string(full2JSON) {
		t.Fatalf("写入后的快照轮与全量轮字节不一致")
	}
	if !strings.Contains(string(full2JSON), "追加事实：发现管理接口") {
		t.Fatal("重算输出应含追加的 fact")
	}
}
