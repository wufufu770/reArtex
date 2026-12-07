package server

// AUTO-32（11.1 Golden Eval 集）的确定性面：十类端到端任务形态枚举与覆盖
// 报告 + 三模式×三重复跑矩阵调度 + 波动统计。全部纯函数、零网络零模型——
// 真实三模式跑分需要操作者环境（差异登记：本卡交付确定性骨架与调度/统计
// 合同；实际 9×N 次引擎跑分随 Phase 验收由操作者执行）。
//
// 卡面 11.1 逐条：首批至少 10 个端到端任务，覆盖十类形态；每个用例在
// old multi-agent / new single-agent / AUTO topology 三种模式下至少重复运
// 行 3 次，记录波动；评估最终任务质量而非 specialist 局部结果。

import (
	"fmt"
	"math"
	"sort"
)

// goldenScenarioShape 是 11.1 十类任务形态（id + 卡面原文语义）。
type goldenScenarioShape struct {
	ID   string
	Desc string
}

// goldenScenarioShapes 十类形态枚举（卡面 11.1 列表逐行）。
var goldenScenarioShapes = []goldenScenarioShape{
	{"host_recon", "单主机/单 Web 页面快速摸底"},
	{"authed_web", "标准认证 Web 应用"},
	{"multi_role_api", "多角色 API"},
	{"multi_domain", "多域名、多入口应用"},
	{"complex_flow", "复杂业务流程"},
	{"code_runtime", "源码 + 运行态结合"},
	{"staged_chain", "多阶段依赖链"},
	{"high_evidence", "高证据要求的 finding 验证"},
	{"parallel_branches", "需要并行的两个互不共享写依赖分支"},
	{"context_compaction", "上下文膨胀后压缩再继续"},
}

// GoldenScenarioIDs 返回十形态 id 升序清单（枚举权威序=卡面原文序，报告用
// 升序方便 diff）。
func GoldenScenarioIDs() []string {
	out := make([]string, 0, len(goldenScenarioShapes))
	for _, s := range goldenScenarioShapes {
		out = append(out, s.ID)
	}
	sort.Strings(out)
	return out
}

// ValidGoldenScenario 报告 id 是否十形态之一（空串不算——空=存量未标，由
// 覆盖报告单列，不冒充任何形态）。
func ValidGoldenScenario(id string) bool {
	for _, s := range goldenScenarioShapes {
		if s.ID == id {
			return true
		}
	}
	return false
}

// GoldenScenarioReport 是形态覆盖报告（卡面：首批至少 10 任务覆盖十形态；
// 覆盖缺口如实列明，不硬门打断既有装载面——缺的形态需要操作者补题）。
type GoldenScenarioReport struct {
	Covered  []string // 已有在跑任务标注的形态（升序）
	Missing  []string // 十形态中尚无在跑任务覆盖的（升序）
	Untagged int      // 在跑任务中未标 scenario 的数量（存量定义）
	Tasks    int      // 在跑任务总数
}

// GoldenScenarioCoverage 对在跑任务集产出形态覆盖报告（纯函数）。
func GoldenScenarioCoverage(tasks []*GoldenTask) GoldenScenarioReport {
	seen := map[string]bool{}
	tasksN, untagged := 0, 0
	for _, t := range tasks {
		if !t.Active() {
			continue
		}
		tasksN++
		if t.Scenario == "" {
			untagged++
			continue
		}
		seen[t.Scenario] = true
	}
	rep := GoldenScenarioReport{Tasks: tasksN, Untagged: untagged}
	for _, s := range goldenScenarioShapes {
		if seen[s.ID] {
			rep.Covered = append(rep.Covered, s.ID)
		} else {
			rep.Missing = append(rep.Missing, s.ID)
		}
	}
	return rep
}

// goldenEvalModes 是 11.1 的三种对比模式（卡面原文）。
var goldenEvalModes = []string{"old_multi_agent", "new_single_agent", "auto_topology"}

// goldenEvalRunsPerMode 是每模式最低重复次数（卡面：至少 3 次）。
const goldenEvalRunsPerMode = 3

// GoldenMatrixRun 是矩阵调度中的一跑：一题 × 一模式 × 一次重复。
type GoldenMatrixRun struct {
	TaskID string // 题目 id
	Mode   string // goldenEvalModes 之一
	Run    int    // 1..goldenEvalRunsPerMode
}

// GoldenRunMatrix 产出跑分调度（纯函数）：每题每模式跑 R 次；题间按入参
// 顺序、模式按枚举序、次数按 1..R——同一入参恒得同一调度（确定性）。
func GoldenRunMatrix(taskIDs []string) []GoldenMatrixRun {
	out := make([]GoldenMatrixRun, 0, len(taskIDs)*len(goldenEvalModes)*goldenEvalRunsPerMode)
	for _, id := range taskIDs {
		for _, mode := range goldenEvalModes {
			for run := 1; run <= goldenEvalRunsPerMode; run++ {
				out = append(out, GoldenMatrixRun{TaskID: id, Mode: mode, Run: run})
			}
		}
	}
	return out
}

// GoldenVariance 是一题一模式 R 次跑分的波动记录（卡面：记录波动）。
type GoldenVariance struct {
	Mean   float64 `json:"mean"`
	StdDev float64 `json:"stddev"` // 总体标准差（R 小样本用总体口径，报告口径一致即可）
	Min    float64 `json:"min"`
	Max    float64 `json:"max"`
}

// GoldenVarianceOf 计算一组跑分（如某题某模式的最终任务质量分）的波动。
// 空入参报错（无分可算不冒充 0 分）；单样本 stddev=0（无波动可记）。
func GoldenVarianceOf(scores []float64) (GoldenVariance, error) {
	if len(scores) == 0 {
		return GoldenVariance{}, fmt.Errorf("golden: 波动统计需要至少一个跑分")
	}
	sum := 0.0
	min, max := scores[0], scores[0]
	for _, s := range scores {
		sum += s
		if s < min {
			min = s
		}
		if s > max {
			max = s
		}
	}
	mean := sum / float64(len(scores))
	varAcc := 0.0
	for _, s := range scores {
		d := s - mean
		varAcc += d * d
	}
	return GoldenVariance{
		Mean:   mean,
		StdDev: math.Sqrt(varAcc / float64(len(scores))),
		Min:    min,
		Max:    max,
	}, nil
}
