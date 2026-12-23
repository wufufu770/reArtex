package sodpolicy

// C-MSG-1（0.18.120）：结构化拒绝文案。独立新文件，不改既有测试。

import (
	"strings"
	"testing"
)

func TestBaselineBlockMessageStructured(t *testing.T) {
	v := BaselineVerdict{Reason: ReasonDestructiveAction, Hit: "rm -rf", SegmentIndex: 2, Segment: "rm -rf /tmp/x"}
	msg := BaselineBlockMessage(v)
	for _, want := range []string{"平台管控", "规则：锁定基线", "命中：rm -rf", "命令段 2", "判定面：", "继续方式："} {
		if !strings.Contains(msg, want) {
			t.Fatalf("基线文案缺 %q：\n%s", want, msg)
		}
	}
	// 平台配置类走另一条规则名。
	v2 := BaselineVerdict{Reason: ReasonPlatformBaseline, Hit: "create_mcp"}
	if msg := BaselineBlockMessage(v2); !strings.Contains(msg, "平台自身配置") {
		t.Fatalf("平台配置类规则名不对：\n%s", msg)
	}
}

func TestMergedGateBlockMessageKeepsPinnedShapes(t *testing.T) {
	note := `目标 "example.com" 不在本任务的授权范围内`
	msg := MergedGateBlockMessage("out_of_scope", note, "Bash")
	// 首行形态：升级计数从 reason_code= 抠码。
	first := strings.SplitN(msg, "\n", 2)[0]
	if !strings.HasPrefix(first, "[SoD] 拒绝执行：reason_code=out_of_scope") {
		t.Fatalf("首行必须保持 reason_code 形态：%q", first)
	}
	// note 原样保留（含被钉的目标句）。
	if !strings.Contains(msg, note) {
		t.Fatalf("note 必须原样保留：\n%s", msg)
	}
	for _, want := range []string{"工具：Bash", "判定面：", "继续方式："} {
		if !strings.Contains(msg, want) {
			t.Fatalf("合并闸文案缺 %q：\n%s", want, msg)
		}
	}
	// 空 note 也有可读占位，不产出空行。
	if msg := MergedGateBlockMessage("tier2_inconsistent", "", "Write"); !strings.Contains(msg, "未提供判定说明") {
		t.Fatalf("空 note 应有占位：\n%s", msg)
	}
}
