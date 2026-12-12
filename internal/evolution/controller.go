package evolution

import (
	"fmt"
)

// controller（卡 CRSI-16：6.1 D-15 替换为 CRSI 主控制器）。
//
// 卡面落点建议逐行对账（现状盘点）：
//   - evolution/contracts.go = internal/evolution/contracts.go（CRSI-09 已落）
//   - evolution/problem.go   = internal/evolution/matching.go（CRSI-07；命名
//     差异登记：仓内以 matching.go 承载 root cause 与 problem identity）
//   - evolution/sim.go       = internal/evolution/sim.go+simupdate.go+
//     transfer.go（CRSI-04/13/14：SIM 读写/追加/transfer）
//   - evolution/context.go   = 本包 contextfp.go（本卡：上下文指纹）
//   - evolution/history.go   = 本包 history.go（本卡：尝试历史查询）
//   - db/evolution.go+schema_evolution.sql = CRSI-05 已落
//   - server/evolution/* 11 个编排文件（controller/collector/diagnosis/
//     proposer/candidate/evaluator/selector/promoter/canary/rollback/api/
//     veto_adapter）= 宿主编排面——跨层接口按执行约束拆子任务：确定性转迁
//     状态机本卡落 controller.go，编排文件随剩余 CRSI 卡逐个落（veto_adapter
//     随 CRSI-17、golden/holdout 随 CRSI-18）；老 D-15 面（server/rsi_trigger
//     .go/rsi_gate.go/rsi_watchdog.go）在编排栈落地前不删（不得删除现有能力）
//     =差异登记。
//   - evals/golden|dynamic|holdout|contracts = CRSI-18 承接+差异登记（0.18.12 起
//     评测资产随外置测评器单独建库，本仓只留合同面）。
//
// 本文件是 run 生命周期的确定性转迁表（对齐 db evolution_runs status 七值
// CHECK，CRSI-05）——编排层只允许走表内转迁。

// RunStatus 与 db 七值同键（internal/evolution 不 import db——键面重复冻结，
// 以 schema CHECK 为唯一权威，改一处须同步改另一处并评审）。
const (
	RunQueued    = "queued"
	RunRunning   = "running"
	RunSelecting = "selecting"
	RunCanary    = "canary"
	RunPromoted  = "promoted"
	RunStopped   = "stopped"
	RunFailed    = "failed"
)

// runTransitions 是合法转迁表（确定性；注释=转迁依据）。
var runTransitions = map[string][]string{
	RunQueued:    {RunRunning, RunFailed},              // 启动 / 启动即失败
	RunRunning:   {RunSelecting, RunFailed},            // 评测完成进选择 / 评测崩溃
	RunSelecting: {RunCanary, RunStopped, RunFailed},   // 有 winner 进 canary / no-op H[t+1]=H[t]（CRSI-12）/ 硬条件崩
	RunCanary:    {RunPromoted, RunStopped, RunFailed}, // canary 过晋升 / canary 败回滚停（attempt 记 rolled_back，CRSI-13）/ canary 崩
	RunPromoted:  {},                                   // 终态
	RunStopped:   {},                                   // 终态（含 no-op 与回滚停）
	RunFailed:    {},                                   // 终态
}

// ValidRunTransition 校验转迁在表内（表外转迁=编排错误，拒绝）。
func ValidRunTransition(from, to string) bool {
	for _, t := range runTransitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// IsTerminalRunStatus 报告终态（promoted/stopped/failed 无出边）。
func IsTerminalRunStatus(s string) bool {
	return len(runTransitions[s]) == 0 && KnownRunStatus(s)
}

// KnownRunStatus 报告状态在七值内。
func KnownRunStatus(s string) bool {
	_, ok := runTransitions[s]
	return ok
}

// AttemptHistoryFilter 是尝试历史查询条件（history.go 面：attempted/accepted
// /rejected/rolled-back history）。全零=全量（完整历史不截断，CRSI-15 纪律）。
type AttemptHistoryFilter struct {
	ProblemKey string             // 按根因条目
	RunKey     string             // 按演化 run
	States     []SIMAttemptStatus // 按状态（空=不过滤）
}

// FilterAttempts 确定性过滤（保序；不删改输入）。
func FilterAttempts(attempts []SIMAttempt, f AttemptHistoryFilter) []SIMAttempt {
	out := make([]SIMAttempt, 0, len(attempts))
	for _, a := range attempts {
		if f.ProblemKey != "" && a.ProblemKey != f.ProblemKey {
			continue
		}
		if f.RunKey != "" && a.RunKey != f.RunKey {
			continue
		}
		if len(f.States) > 0 {
			hit := false
			for _, st := range f.States {
				if a.DeployState == st {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
		}
		out = append(out, a)
	}
	return out
}

// CountAttemptsByState 按状态计数（历史面汇总；不改变完整历史本身）。
func CountAttemptsByState(attempts []SIMAttempt) map[SIMAttemptStatus]int {
	out := map[SIMAttemptStatus]int{}
	for _, a := range attempts {
		out[a.DeployState]++
	}
	return out
}

// ControllerSelfCheck 机器自检：七值齐全；终态无出边且非终态有出边；关键转
// 迁在表（no-op 走 selecting→stopped；canary 败走 canary→stopped）；表外转迁
// 拒；历史过滤三条件+全零全量。
func ControllerSelfCheck() error {
	for _, s := range []string{RunQueued, RunRunning, RunSelecting, RunCanary, RunPromoted, RunStopped, RunFailed} {
		if !KnownRunStatus(s) {
			return fmt.Errorf("run 状态 %s 缺席（应对齐 db 七值）", s)
		}
	}
	for _, t := range []string{RunPromoted, RunStopped, RunFailed} {
		if len(runTransitions[t]) != 0 {
			return fmt.Errorf("终态 %s 不应有出边", t)
		}
	}
	for _, t := range []string{RunQueued, RunRunning, RunSelecting, RunCanary} {
		if len(runTransitions[t]) == 0 {
			return fmt.Errorf("非终态 %s 应有出边", t)
		}
	}
	keyPairs := [][2]string{
		{RunQueued, RunRunning}, {RunRunning, RunSelecting},
		{RunSelecting, RunCanary}, {RunSelecting, RunStopped}, // no-op 通道
		{RunCanary, RunPromoted}, {RunCanary, RunStopped}, // 回滚停通道
	}
	for _, p := range keyPairs {
		if !ValidRunTransition(p[0], p[1]) {
			return fmt.Errorf("关键转迁 %s→%s 缺席", p[0], p[1])
		}
	}
	if ValidRunTransition(RunQueued, RunPromoted) || ValidRunTransition(RunPromoted, RunRunning) {
		return fmt.Errorf("表外转迁应拒（queued↛promoted/promoted 无出边）")
	}
	a1 := SIMAttempt{RunKey: "r1", ProblemKey: "pk-1", DeployState: SIMAttemptRejected}
	a2 := SIMAttempt{RunKey: "r2", ProblemKey: "pk-1", DeployState: SIMAttemptDeployed}
	a3 := SIMAttempt{RunKey: "r1", ProblemKey: "pk-2", DeployState: SIMAttemptRollback}
	all := []SIMAttempt{a1, a2, a3}
	if got := FilterAttempts(all, AttemptHistoryFilter{ProblemKey: "pk-1", States: []SIMAttemptStatus{SIMAttemptRejected}}); len(got) != 1 || got[0].RunKey != "r1" {
		return fmt.Errorf("历史过滤（problem+state）失效: %+v", got)
	}
	if got := FilterAttempts(all, AttemptHistoryFilter{}); len(got) != 3 {
		return fmt.Errorf("全零过滤=全量（完整历史不截断）: %d", len(got))
	}
	if c := CountAttemptsByState(all); c[SIMAttemptRejected] != 1 || c[SIMAttemptRollback] != 1 || c[SIMAttemptDeployed] != 1 {
		return fmt.Errorf("状态计数失效: %+v", c)
	}
	return nil
}
