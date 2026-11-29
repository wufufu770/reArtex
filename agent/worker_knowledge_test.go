package agent

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// D-04-W3（0.15.135）：planner 注入块渲染。PG 用例：无库自动跳过（仓库通用模式）。

// TestWorkerKnowledgeRenderInjection：注入块的字段、排序、低置信过滤、
// retired 排除、空形态与 nil 安全。
func TestWorkerKnowledgeRenderInjection(t *testing.T) {
	if got := renderWorkerKnowledge(nil); got != "" {
		t.Errorf("nil store 应返回空串，实际 %q", got)
	}

	d := testDB(t)
	t.Cleanup(func() { _ = d.Close() })
	if err := d.EnsureWorkerKnowledgeSchema(); err != nil {
		t.Fatalf("schema: %v", err)
	}
	expID, err := d.CreateExploration("knowledge-render 测试探索", "验证注入块")
	if err != nil {
		t.Fatalf("建探索: %v", err)
	}
	st := d.Exploration(expID)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	})

	// 空任务：不改变既有 prompt 形状。
	if got := renderWorkerKnowledge(st); got != "" {
		t.Fatalf("无知识行应返回空串，实际 %q", got)
	}

	intentID, err := st.AddNode(db.KindIntent, map[string]any{"text": "目录枚举"}, 0, "open", "test", nil)
	if err != nil {
		t.Fatalf("建意图: %v", err)
	}
	highID, err := st.AddWorkerKnowledge(intentID, "recon", "对目标做目录枚举", "高置信：/admin 未授权可访问")
	if err != nil {
		t.Fatalf("写知识: %v", err)
	}
	midID, err := st.AddWorkerKnowledge(intentID, "exploit", "", "中置信：登录接口无验证码")
	if err != nil {
		t.Fatalf("写知识: %v", err)
	}
	lowID, err := st.AddWorkerKnowledge(intentID, "verify", "", "低置信：疑似存在 SSRF")
	if err != nil {
		t.Fatalf("写知识: %v", err)
	}
	retiredID, err := st.AddWorkerKnowledge(intentID, "recon", "", "已退役：旧版首页指纹")
	if err != nil {
		t.Fatalf("写知识: %v", err)
	}
	setK := func(id int64, conf float64, status string) {
		t.Helper()
		if _, err := d.Exec(`UPDATE worker_knowledge SET confidence=$2, status=$3 WHERE id=$1`, id, conf, status); err != nil {
			t.Fatalf("调置信: %v", err)
		}
	}
	setK(highID, 0.9, "candidate")
	setK(midID, 0.7, "candidate")
	setK(lowID, 0.2, "candidate")    // 低于 0.3：不注入
	setK(retiredID, 0.95, "retired") // 退役：永不注入

	got := renderWorkerKnowledge(st)
	if got == "" {
		t.Fatal("有阈上知识应产出注入块")
	}
	for _, want := range []string{
		"同任务结构化知识",
		"[recon] 高置信：/admin 未授权可访问",
		"（适用条件：对目标做目录枚举）",
		"[exploit] 中置信：登录接口无验证码",
		"candidate 态",
		"不要把候选知识直接当结论引用",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("注入块缺 %q\n---\n%s", want, got)
		}
	}
	if strings.Contains(got, "低置信：疑似存在 SSRF") {
		t.Error("低于 0.3 的行不得注入")
	}
	if strings.Contains(got, "已退役：旧版首页指纹") {
		t.Error("retired 行不得注入")
	}
	if i := strings.Index(got, "高置信"); i >= 0 {
		if j := strings.Index(got, "中置信"); j >= 0 && j < i {
			t.Error("注入顺序应 confidence DESC（高置信在前）")
		}
	}
}
