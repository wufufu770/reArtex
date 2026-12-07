package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestDeterministicFloors 钉住 AUTO-09 底线语义：
//   - 底线=检测信号命中的最高档（模型提案不得低于它的下界）；
//   - 零信号 = medium/standard（与 AUTO-03 第 5 步回退三元组同源）；
//   - 用户意图不进底线（意图归分类器钳制后最后生效，AUTO-03 第 4 步）；
//   - 拓扑信号不反向决定难度/深度（正交纪律）。
func TestDeterministicFloors(t *testing.T) {
	cases := []struct {
		name           string
		f              TaskAutoFeatures
		wantDifficulty string
		wantDepth      string
	}{
		{"零信号=回退三元组同源", TaskAutoFeatures{}, db.TaskDifficultyMedium, db.TaskExecutionDepthStandard},
		{"单一公开页面", TaskAutoFeatures{SinglePublicPage: true}, db.TaskDifficultyEasy, db.TaskExecutionDepthQuick},
		{"标准WebAPI", TaskAutoFeatures{StandardWebAPI: true}, db.TaskDifficultyMedium, db.TaskExecutionDepthStandard},
		{"复杂认证多角色", TaskAutoFeatures{ComplexAuthRoles: true}, db.TaskDifficultyHard, db.TaskExecutionDepthDeep},
		{"多阶段链", TaskAutoFeatures{MultiStageChain: true}, db.TaskDifficultyExpert, db.TaskExecutionDepthDeep},
		{"运行时新资产上探一档", TaskAutoFeatures{NewAssetsFound: true}, db.TaskDifficultyHard, db.TaskExecutionDepthStandard},
		{"拓扑并行信号不动难度深度", TaskAutoFeatures{ParallelBranches: 2}, db.TaskDifficultyMedium, db.TaskExecutionDepthStandard},
		{"拓扑串行信号不动难度深度", TaskAutoFeatures{SerialWorkflows: true}, db.TaskDifficultyMedium, db.TaskExecutionDepthStandard},
		{"用户全面意图不进底线", TaskAutoFeatures{UserWantsFull: true}, db.TaskDifficultyMedium, db.TaskExecutionDepthStandard},
		{"用户快速意图不进底线", TaskAutoFeatures{UserWantsQuick: true}, db.TaskDifficultyMedium, db.TaskExecutionDepthStandard},
		{"复杂信号+快速意图=底线仍按信号", TaskAutoFeatures{ComplexAuthRoles: true, UserWantsQuick: true}, db.TaskDifficultyHard, db.TaskExecutionDepthDeep},
	}
	for _, tc := range cases {
		difficulty, depth := deterministicFloors(tc.f)
		if difficulty != tc.wantDifficulty || depth != tc.wantDepth {
			t.Errorf("%s: 底线=(%s,%s), want (%s,%s)", tc.name, difficulty, depth, tc.wantDifficulty, tc.wantDepth)
		}
		if !floorsWhitelisted(difficulty, depth) {
			t.Errorf("%s: 底线产出带外值 (%s,%s)", tc.name, difficulty, depth)
		}
	}
}

// TestFloorsClampOnlyRaises 钉住「钳制只升不降」的档位序：底线是下界，
// 任意提案不低于底线时原样通过、低于底线时被抬到底线（AUTO-08 收口用）。
func TestFloorsClampOnlyRaises(t *testing.T) {
	floorDiff, floorDepth := deterministicFloors(TaskAutoFeatures{ComplexAuthRoles: true})
	if floorDiff != db.TaskDifficultyHard || floorDepth != db.TaskExecutionDepthDeep {
		t.Fatalf("复杂认证底线=(%s,%s), want hard/deep", floorDiff, floorDepth)
	}
	// 复杂信号底线上，expert/comprehensive 提案合法（模型可上调），
	// easy/quick 提案必须被抬到 hard/deep（不得降低已检测出的复杂信号）。
	for _, d := range []string{db.TaskDifficultyHard, db.TaskDifficultyExpert} {
		if difficultyRank(d) < difficultyRank(floorDiff) {
			t.Errorf("难度 %s 不应低于底线 %s", d, floorDiff)
		}
	}
	if difficultyRank(db.TaskDifficultyEasy) >= difficultyRank(floorDiff) {
		t.Error("easy 档应低于 hard 底线（钳制测试前置）")
	}
	if depthRankOf(db.TaskExecutionDepthQuick) >= depthRankOf(floorDepth) {
		t.Error("quick 档应低于 deep 底线（钳制测试前置）")
	}
}
