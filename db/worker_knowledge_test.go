package db

import (
	"testing"
)

// worker_knowledge 访问层（D-04-W3）。PG 用例：无库自动跳过（仓库通用模式）。

func newKnowledgeTestStore(t *testing.T) (*DB, *ExplorationStore) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureWorkerKnowledgeSchema(); err != nil {
		t.Fatalf("schema 应用失败: %v", err)
	}
	// 幂等：连续应用第二次不报错。
	if err := d.EnsureWorkerKnowledgeSchema(); err != nil {
		t.Fatalf("schema 第二次应用应幂等: %v", err)
	}
	expID, err := d.CreateExploration("worker-knowledge 测试探索", "验证结构化共享知识")
	if err != nil {
		t.Fatalf("建探索失败: %v", err)
	}
	return d, d.Exploration(expID)
}

func knowledgeTestIntent(t *testing.T, st *ExplorationStore) int64 {
	t.Helper()
	id, err := st.AddNode(KindIntent, map[string]any{"text": "对 192.168.1.10 做目录枚举", "kind": "recon"}, 0, "open", "test", nil)
	if err != nil {
		t.Fatalf("建意图节点失败: %v", err)
	}
	return id
}

func knowledgeTestHandoff(t *testing.T, st *ExplorationStore, intentID int64, summary string) {
	t.Helper()
	factID, err := st.AddNode(KindFact, map[string]any{"subtype": "handoff", "summary": summary}, 5, "confirmed", "handoff", nil)
	if err != nil {
		t.Fatalf("建 handoff 事实失败: %v", err)
	}
	if err := st.Link(intentID, RelYields, factID); err != nil {
		t.Fatalf("连产出边失败: %v", err)
	}
}

// TestWorkerKnowledgeHandoffSummaryAndWrite：交接摘要读取（唯一确定性提取源）
// 与 candidate 行写入（confidence 初值 0.5）。
func TestWorkerKnowledgeHandoffSummaryAndWrite(t *testing.T) {
	_, st := newKnowledgeTestStore(t)
	intentID := knowledgeTestIntent(t, st)

	// 无 handoff：ok=false（结算点据此跳过，不产知识行）。
	if _, ok, err := st.IntentHandoffSummary(intentID); err != nil || ok {
		t.Fatalf("无 handoff 应 ok=false，实际 ok=%v err=%v", ok, err)
	}

	knowledgeTestHandoff(t, st, intentID, "发现 /admin 路径未授权可访问")
	got, ok, err := st.IntentHandoffSummary(intentID)
	if err != nil || !ok || got != "发现 /admin 路径未授权可访问" {
		t.Fatalf("读 handoff 摘要: got=%q ok=%v err=%v", got, ok, err)
	}

	id, err := st.AddWorkerKnowledge(intentID, "recon", "对 192.168.1.10 做目录枚举", "发现 /admin 路径未授权可访问")
	if err != nil {
		t.Fatalf("写知识行: %v", err)
	}
	rows, err := st.TopWorkerKnowledge(5, 0.3)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Top-N 应返回 1 行: %v err=%v", rows, err)
	}
	r := rows[0]
	if r.ID != id || r.SourceIntentID != intentID || r.Capability != "recon" ||
		r.Condition != "对 192.168.1.10 做目录枚举" || r.Content != "发现 /admin 路径未授权可访问" ||
		r.Confidence != 0.5 || r.Status != "candidate" {
		t.Errorf("行字段与写入不符: %+v", r)
	}
}

// TestWorkerKnowledgeTopNOrderAndFilter：Top-N 排序（confidence DESC）、低置信
// 过滤（<0.3 不注入）、retired 永不注入、limit 生效。
func TestWorkerKnowledgeTopNOrderAndFilter(t *testing.T) {
	_, st := newKnowledgeTestStore(t)
	intentID := knowledgeTestIntent(t, st)

	// 五条：0.9/0.7 在阈上、0.2/0.1 在阈下、0.95 已退役。
	add := func(cap, cond, content string) int64 {
		t.Helper()
		id, err := st.AddWorkerKnowledge(intentID, cap, cond, content)
		if err != nil {
			t.Fatalf("写知识行: %v", err)
		}
		return id
	}
	high := add("recon", "c1", "高置信知识")
	mid := add("exploit", "c2", "中置信知识")
	add("verify", "c3", "低置信知识甲")  // 0.2
	add("general", "c4", "低置信知识乙") // 0.1
	retired := add("recon", "c5", "已退役知识")
	setConf := func(id int64, conf float64, status string) {
		t.Helper()
		if _, err := st.db.Exec(`UPDATE worker_knowledge SET confidence=$2, status=$3 WHERE id=$1`, id, conf, status); err != nil {
			t.Fatalf("调置信: %v", err)
		}
	}
	setConf(high, 0.9, "candidate")
	setConf(mid, 0.7, "candidate")
	rows := st.db.QueryRow(`SELECT id FROM worker_knowledge WHERE content='低置信知识甲'`)
	var lowA int64
	if err := rows.Scan(&lowA); err != nil {
		t.Fatalf("定位低置信行: %v", err)
	}
	setConf(lowA, 0.2, "candidate")
	rows = st.db.QueryRow(`SELECT id FROM worker_knowledge WHERE content='低置信知识乙'`)
	var lowB int64
	if err := rows.Scan(&lowB); err != nil {
		t.Fatalf("定位低置信行: %v", err)
	}
	setConf(lowB, 0.1, "candidate")
	setConf(retired, 0.95, "retired")

	got, err := st.TopWorkerKnowledge(5, 0.3)
	if err != nil {
		t.Fatalf("Top-N: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("阈上应只剩 2 条（0.2/0.1 被滤、0.95 retired 被滤）: %d 行", len(got))
	}
	if got[0].Content != "高置信知识" || got[1].Content != "中置信知识" {
		t.Errorf("排序应 confidence DESC: [%s, %s]", got[0].Content, got[1].Content)
	}

	// limit 生效：阈值内只有 2 条，limit=1 只取首条。
	got, err = st.TopWorkerKnowledge(1, 0.3)
	if err != nil || len(got) != 1 || got[0].Content != "高置信知识" {
		t.Errorf("limit=1 应只取最高置信一条: %v err=%v", got, err)
	}
}

// TestWorkerKnowledgeCrossTaskIsolation：不跨任务读取——另一探索的行不出现在
// 本探索的 Top-N 里（WHERE exploration_id 是安全边界）。
func TestWorkerKnowledgeCrossTaskIsolation(t *testing.T) {
	d, st := newKnowledgeTestStore(t)
	intentID := knowledgeTestIntent(t, st)
	if _, err := st.AddWorkerKnowledge(intentID, "recon", "本任务知识", "本任务内容"); err != nil {
		t.Fatalf("写知识行: %v", err)
	}
	otherID, err := d.CreateExploration("另一个探索", "隔离验证")
	if err != nil {
		t.Fatalf("建第二探索: %v", err)
	}
	other := d.Exploration(otherID)
	got, err := other.TopWorkerKnowledge(5, 0.0)
	if err != nil {
		t.Fatalf("读第二探索 Top-N: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("第二探索不得看到第一探索的知识行: %+v", got)
	}
}
