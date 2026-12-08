package evolution

import (
	"fmt"
	"strings"
)

// history（卡 CRSI-16 落点建议 evolution/history.go：attempted/accepted/
// rejected/rolled-back history）。
//
// 本文件把「历史面」钉成合同：全量历史完整性（不截断）+按条目/run/状态的
// 确定性视图（FilterAttempts 在 controller.go，本文件补语义面——accepted 集
// 合、败者集合与 lineage 视图），供 selector 完整 lineage 查询（CRSI-15）与
// transfer 降权（CRSI-14）消费。

// AcceptedAttempts 返回被采用（deployed）的尝试视图（accepted history）。
func AcceptedAttempts(attempts []SIMAttempt) []SIMAttempt {
	return FilterAttempts(attempts, AttemptHistoryFilter{States: []SIMAttemptStatus{SIMAttemptDeployed}})
}

// RejectedAttempts 返回被拒的尝试（rejected history——防走弯路上下文）。
func RejectedAttempts(attempts []SIMAttempt) []SIMAttempt {
	return FilterAttempts(attempts, AttemptHistoryFilter{States: []SIMAttemptStatus{SIMAttemptRejected}})
}

// RolledBackAttempts 返回回滚的尝试（rolled-back history）。
func RolledBackAttempts(attempts []SIMAttempt) []SIMAttempt {
	return FilterAttempts(attempts, AttemptHistoryFilter{States: []SIMAttemptStatus{SIMAttemptRollback}})
}

// HistoryComplete 报告历史面完整（结构事实自检）：每个 attempt 都带 run 与
// problem 归属（无归属=记账坏账）；任一条被截断即 false。
func HistoryComplete(attempts []SIMAttempt) error {
	for i, a := range attempts {
		if strings.TrimSpace(a.RunKey) == "" || strings.TrimSpace(a.ProblemKey) == "" {
			return fmt.Errorf("attempt %d 缺 run/problem 归属（历史坏账）", i)
		}
	}
	return nil
}

// HistorySelfCheck 机器自检：四个状态视图互斥覆盖（deployed/rejected/
// rolled_back 各自归位）；坏账（缺归属）被 HistoryComplete 抓到。
func HistorySelfCheck() error {
	aDeploy := SIMAttempt{RunKey: "r1", ProblemKey: "pk-1", DeployState: SIMAttemptDeployed}
	aReject := SIMAttempt{RunKey: "r1", ProblemKey: "pk-1", DeployState: SIMAttemptRejected}
	aRoll := SIMAttempt{RunKey: "r2", ProblemKey: "pk-2", DeployState: SIMAttemptRollback}
	aEval := SIMAttempt{RunKey: "r2", ProblemKey: "pk-2", DeployState: SIMAttemptEvaluated}
	all := []SIMAttempt{aDeploy, aReject, aRoll, aEval}

	if got := AcceptedAttempts(all); len(got) != 1 || got[0].DeployState != SIMAttemptDeployed {
		return fmt.Errorf("accepted 视图失效")
	}
	if got := RejectedAttempts(all); len(got) != 1 || got[0].DeployState != SIMAttemptRejected {
		return fmt.Errorf("rejected 视图失效")
	}
	if got := RolledBackAttempts(all); len(got) != 1 || got[0].DeployState != SIMAttemptRollback {
		return fmt.Errorf("rolled-back 视图失效")
	}
	if err := HistoryComplete(all); err != nil {
		return fmt.Errorf("健康历史应完整: %v", err)
	}
	bad := append([]SIMAttempt{}, all...)
	bad[2] = SIMAttempt{DeployState: SIMAttemptRollback} // 缺 run/problem 归属
	if err := HistoryComplete(bad); err == nil {
		return fmt.Errorf("缺归属的坏账应被拒")
	}
	return nil
}
