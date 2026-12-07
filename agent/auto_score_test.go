package agent

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestAutoScoreSuggestionTierMapping 钉住四档特征信号的难度/深度映射
// （§2.4 表逐行；单信号命中，其余零值）。
func TestAutoScoreSuggestionTierMapping(t *testing.T) {
	cases := []struct {
		name     string
		feat     TaskAutoFeatures
		wantDiff string
		wantDep  string
	}{
		{"单一公开页面", TaskAutoFeatures{SinglePublicPage: true},
			db.TaskDifficultyEasy, db.TaskExecutionDepthQuick},
		{"标准WebAPI", TaskAutoFeatures{StandardWebAPI: true},
			db.TaskDifficultyMedium, db.TaskExecutionDepthStandard},
		{"多角色复杂认证", TaskAutoFeatures{ComplexAuthRoles: true},
			db.TaskDifficultyHard, db.TaskExecutionDepthDeep},
		{"多阶段业务链", TaskAutoFeatures{MultiStageChain: true},
			db.TaskDifficultyExpert, db.TaskExecutionDepthDeep},
	}
	for _, tc := range cases {
		d := AutoScoreSuggestion(tc.feat)
		if d.Difficulty != tc.wantDiff || d.ExecutionDepth != tc.wantDep {
			t.Fatalf("%s: got %s/%s, want %s/%s",
				tc.name, d.Difficulty, d.ExecutionDepth, tc.wantDiff, tc.wantDep)
		}
		if err := db.ValidAutoDecision(d); err != nil {
			t.Fatalf("%s: 建议未过 AUTO-03 守检: %v", tc.name, err)
		}
	}
}

// TestAutoScoreSuggestionIntentSemantics 钉住意图语义：显式意图只改深度
// 不动难度（禁止混淆）；快/全矛盾取保守档 quick；comprehensive 理由必须
// 携带「不承诺无遗漏」口径。
func TestAutoScoreSuggestionIntentSemantics(t *testing.T) {
	// 全面意图：难度保持信号档 hard，深度上 comprehensive。
	d := AutoScoreSuggestion(TaskAutoFeatures{ComplexAuthRoles: true, UserWantsFull: true})
	if d.Difficulty != db.TaskDifficultyHard || d.ExecutionDepth != db.TaskExecutionDepthComprehensive {
		t.Fatalf("全面意图: got %s/%s, want hard/comprehensive", d.Difficulty, d.ExecutionDepth)
	}
	if !strings.Contains(d.Rationale, "不承诺无遗漏") {
		t.Fatalf("全面意图理由缺「不承诺无遗漏」口径: %s", d.Rationale)
	}
	// 快速意图叠加高难信号：难度不动 expert，深度压到 quick。
	d = AutoScoreSuggestion(TaskAutoFeatures{MultiStageChain: true, UserWantsQuick: true})
	if d.Difficulty != db.TaskDifficultyExpert || d.ExecutionDepth != db.TaskExecutionDepthQuick {
		t.Fatalf("快速意图: got %s/%s, want expert/quick（难度不被意图直接压档）",
			d.Difficulty, d.ExecutionDepth)
	}
	// 矛盾意图：取保守档 quick，理由留痕。
	d = AutoScoreSuggestion(TaskAutoFeatures{UserWantsQuick: true, UserWantsFull: true})
	if d.ExecutionDepth != db.TaskExecutionDepthQuick {
		t.Fatalf("矛盾意图应取保守档 quick: %s", d.ExecutionDepth)
	}
	if !strings.Contains(d.Rationale, "自相矛盾") {
		t.Fatalf("矛盾意图理由未留痕: %s", d.Rationale)
	}
}

// TestAutoScoreSuggestionTopologyOnlyFromSignals 钉住拓扑纪律：拓扑建议
// 只来自并行/串行信号——高难度高深度但无并行信号 ⇒ 不得建议派生；
// ≥2 独立分支 ⇒ delegated 且深度不动；串行 ⇒ single；新资产 ⇒ 难度上探
// 一档封顶 expert。
func TestAutoScoreSuggestionTopologyOnlyFromSignals(t *testing.T) {
	// 禁止混淆主线：expert+deep 无并行信号 → 拓扑不派生。
	d := AutoScoreSuggestion(TaskAutoFeatures{MultiStageChain: true})
	if d.ExecutionTopology != db.TaskExecutionTopologyAuto {
		t.Fatalf("无并行信号的高难任务拓扑 = %s, want auto（难度深度不决定 agent 数）", d.ExecutionTopology)
	}
	// ≥2 独立分支 → delegated，深度不动。
	d = AutoScoreSuggestion(TaskAutoFeatures{ParallelBranches: 2, StandardWebAPI: true})
	if d.ExecutionTopology != db.TaskExecutionTopologyDelegated || d.ExecutionDepth != db.TaskExecutionDepthStandard {
		t.Fatalf("并行信号: got %s/%s, want delegated/standard", d.ExecutionTopology, d.ExecutionDepth)
	}
	// 串行依赖 → single。
	d = AutoScoreSuggestion(TaskAutoFeatures{SerialWorkflows: true})
	if d.ExecutionTopology != db.TaskExecutionTopologySingle {
		t.Fatalf("串行工作流拓扑 = %s, want single", d.ExecutionTopology)
	}
	// 单条分支（=1）不是派生信号。
	d = AutoScoreSuggestion(TaskAutoFeatures{ParallelBranches: 1})
	if d.ExecutionTopology != db.TaskExecutionTopologyAuto {
		t.Fatalf("单分支拓扑 = %s, want auto", d.ExecutionTopology)
	}
	// 新资产：medium 上探 hard；expert 封顶不再动。
	d = AutoScoreSuggestion(TaskAutoFeatures{StandardWebAPI: true, NewAssetsFound: true})
	if d.Difficulty != db.TaskDifficultyHard {
		t.Fatalf("新资产上探: %s, want hard", d.Difficulty)
	}
	d = AutoScoreSuggestion(TaskAutoFeatures{MultiStageChain: true, NewAssetsFound: true})
	if d.Difficulty != db.TaskDifficultyExpert {
		t.Fatalf("expert 应封顶: %s", d.Difficulty)
	}
}

// TestAutoScoreSuggestionZeroFeatures 零特征 = medium/standard/auto
// （与回退三元组同源的默认档），理由非空可解释。
func TestAutoScoreSuggestionZeroFeatures(t *testing.T) {
	d := AutoScoreSuggestion(TaskAutoFeatures{})
	if d.Difficulty != db.TaskDifficultyMedium || d.ExecutionDepth != db.TaskExecutionDepthStandard ||
		d.ExecutionTopology != db.TaskExecutionTopologyAuto {
		t.Fatalf("零特征 = %s/%s/%s, want medium/standard/auto", d.Difficulty, d.ExecutionDepth, d.ExecutionTopology)
	}
	if d.Rationale == "" {
		t.Fatal("零特征建议理由为空——可解释性缺口")
	}
	if err := db.ValidAutoDecision(d); err != nil {
		t.Fatalf("零特征建议未过守检: %v", err)
	}
}
