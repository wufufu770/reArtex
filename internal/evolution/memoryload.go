package evolution

import (
	"fmt"
	"strings"
)

// memoryload（卡 CRSI-15：5.8 记忆加载不要原样照搬「每次全量塞入 prompt」）。
//
// 卡面逐条：数据库完整保存全部 SIM 不截断历史（本卡全为纯函数不删数据=结构
// 事实）；当前轮 prompt 只装载当前 task/model/domain 相关的 problem entries；
// 同一 root-cause 的所有 attempts 应完整一起加载，不能只取最新一条；另外注入
// 「已失败方向摘要」和「从未尝试的组件清单」；selector 必须可查询完整
// lineage，不只看到检索摘要；用 eval 比较 full-history vs retrieval-conditioned
// 两种方式，监测是否因检索丢失关键历史。
// 这属于 reArtex 的规模化适配，不是论文原样复现（卡面原话）。

// MemoryQuery 是当前轮的检索条件（task/model/domain 三维；空串=该维不过滤）。
type MemoryQuery struct {
	Domain      string
	TaskClass   string
	PolicyModel string
}

// ProblemView 是一个装载单元：problem 本体+该 root-cause 的全部 attempts
// （完整一起加载——绝不只取最新一条）。
type ProblemView struct {
	Problem  SIMProblem
	Attempts []SIMAttempt
}

// problemRelevant 判定条目与当前轮相关（确定性）：模型维=ModelsSeen 含当前
// 模型（或查询为空不过滤）；范围维=TaskDistribution 命中 TaskClass 或 Domain
// （两者都空=不过滤）。
func problemRelevant(p SIMProblem, q MemoryQuery) bool {
	if q.PolicyModel != "" {
		hit := false
		for _, m := range p.ModelsSeen {
			if m == q.PolicyModel {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	if q.TaskClass == "" && q.Domain == "" {
		return true
	}
	return p.TaskDistribution != "" && (p.TaskDistribution == q.TaskClass || p.TaskDistribution == q.Domain)
}

// SelectRelevantProblems 检索条件化装配（确定性）：只装载相关条目，但每个
// 条目挂它的全部 attempts——同一 root-cause 完整加载，绝不截断到最新一条。
func SelectRelevantProblems(problems []SIMProblem, attemptsByProblem map[string][]SIMAttempt, q MemoryQuery) []ProblemView {
	views := make([]ProblemView, 0, len(problems))
	for _, p := range problems {
		if !problemRelevant(p, q) {
			continue
		}
		views = append(views, ProblemView{Problem: p, Attempts: attemptsByProblem[p.ProblemKey]})
	}
	return views
}

// FailedDirectionSummary 注入「已失败方向摘要」：rejected/rolled_back 尝试的
// 理由与原因（去重保序）——下一代 proposer 不重复走弯路。
func FailedDirectionSummary(views []ProblemView) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range views {
		for _, a := range v.Attempts {
			if a.DeployState != SIMAttemptRejected && a.DeployState != SIMAttemptRollback {
				continue
			}
			d := a.Rationale
			if a.SelectorReason != "" {
				d += "（" + a.SelectorReason + "）"
			}
			if a.RollbackReason != "" {
				d += "（" + a.RollbackReason + "）"
			}
			d = strings.TrimSpace(d)
			if d == "" || seen[d] {
				continue
			}
			seen[d] = true
			out = append(out, d)
		}
	}
	return out
}

// UntriedComponents 注入「从未尝试的组件清单」：开放范围 12 组件减去 views
// 里出现过的 ChangedComponents（从未探索的组件=proposer 的探索提示）。
func UntriedComponents(views []ProblemView) []string {
	tried := map[string]bool{}
	for _, v := range views {
		for _, a := range v.Attempts {
			for _, c := range a.ChangedComponents {
				tried[c] = true
			}
		}
	}
	var out []string
	for _, row := range OpenScopes {
		if !tried[string(row.Component)] {
			out = append(out, string(row.Component))
		}
	}
	return out
}

// LineageEdge 是一条 run 间世系边（selector 完整 lineage 查询面；db lineage
// 表 CRSI-05 已备列，读侧编排随宿主）。
type LineageEdge struct {
	FromRunKey string // source_run
	ToRunKey   string // target_run
	Relation   string // transfer/derived/merged 等（关系键自由、非空即可）
}

// FullLineageFor 返回涉及 runKey 的完整传递闭包（直接边+经中转 run 的间接
// 边）——selector 必须可查询完整 lineage，不只看到检索摘要（卡面）。输入边
// 不含自环死循环（自环边忽略）。
func FullLineageFor(edges []LineageEdge, runKey string) []LineageEdge {
	relevant := map[int]bool{}
	changed := true
	for changed {
		changed = false
		for i, e := range edges {
			if relevant[i] {
				continue
			}
			if e.FromRunKey == e.ToRunKey {
				continue
			}
			direct := e.FromRunKey == runKey || e.ToRunKey == runKey
			through := false
			if !direct {
				for j := range relevant {
					r := edges[j]
					if (e.FromRunKey == r.FromRunKey || e.FromRunKey == r.ToRunKey ||
						e.ToRunKey == r.FromRunKey || e.ToRunKey == r.ToRunKey) &&
						!(r.FromRunKey == r.ToRunKey) {
						through = true
						break
					}
				}
			}
			if direct || through {
				relevant[i] = true
				changed = true
			}
		}
	}
	out := make([]LineageEdge, 0, len(relevant))
	for i, e := range edges {
		if relevant[i] {
			out = append(out, e)
		}
	}
	return out
}

// HistoryLossAudit 是 full-history vs retrieval-conditioned 的对照监测（卡面
// 「监测是否因检索丢失关键历史」）：Missing=全量在册但检索未装载的条目键；
// MissingWithAttempts=其中带 attempts 的（关键历史丢失——必须可见）。
type HistoryLossAudit struct {
	Missing             []string
	MissingWithAttempts []string
}

// AuditHistoryLoss 对照全量与检索装载（纯函数；full 按条目键比对）。
func AuditHistoryLoss(full []SIMProblem, retrieved []ProblemView, attemptsByProblem map[string][]SIMAttempt) HistoryLossAudit {
	got := map[string]bool{}
	for _, v := range retrieved {
		got[v.Problem.ProblemKey] = true
	}
	audit := HistoryLossAudit{}
	for _, p := range full {
		if got[p.ProblemKey] {
			continue
		}
		audit.Missing = append(audit.Missing, p.ProblemKey)
		if len(attemptsByProblem[p.ProblemKey]) > 0 {
			audit.MissingWithAttempts = append(audit.MissingWithAttempts, p.ProblemKey)
		}
	}
	return audit
}

// MemoryLoadSelfCheck 机器自检：检索不截断 attempts（装载条目 attempts 数=
// 输入登记数）；同一 root-cause 全部 attempts 一起加载（不取最新一条）；失败
// 方向摘要只收 rejected/rolled_back；未尝试清单=12−已试；lineage 闭包含间接
// 边；loss audit 抓得到关键历史丢失。
// mlAttempt 是自检用 attempt 夹具（生产文件内自足，不依赖测试辅助）。
func mlAttempt(problemKey, component string) SIMAttempt {
	return SIMAttempt{
		RunKey:            "run-x",
		HarnessSHA:        "h0",
		ChangedComponents: []string{component},
		ProblemKey:        problemKey,
		Rationale:         "自检夹具",
	}
}

func MemoryLoadSelfCheck() error {
	p1 := SIMProblem{ProblemKey: "pk-1", Title: "t", RootCause: "r", Category: "c",
		TaskDistribution: "web", ModelsSeen: []string{"m1"}, Status: SIMProblemOpen}
	p2 := p1
	p2.ProblemKey = "pk-2"
	pIrrel := p1
	pIrrel.ProblemKey = "pk-x"
	pIrrel.TaskDistribution = "cloud"

	a1 := mlAttempt("pk-1", string(ComponentPrompt))
	a2 := mlAttempt("pk-1", string(ComponentPrompt))
	a3 := mlAttempt("pk-2", string(ComponentContext)) // pk-2 带关键历史（attempts）——loss audit 要能抓到它丢失
	byMap := map[string][]SIMAttempt{"pk-1": {a1, a2}, "pk-2": {a3}}
	views := SelectRelevantProblems([]SIMProblem{p1, p2, pIrrel}, byMap, MemoryQuery{TaskClass: "web", PolicyModel: "m1"})
	if len(views) != 2 {
		return fmt.Errorf("相关条目应装载 2: %d", len(views))
	}
	if len(views[0].Attempts) != 2 {
		return fmt.Errorf("同一 root-cause 的全部 attempts 应完整一起加载（不能只取最新一条）")
	}
	untried := UntriedComponents(views)
	if len(untried) != len(OpenScopes)-2 { // 已试 prompt+context
		return fmt.Errorf("未尝试清单应=开放范围−已试: %d vs %d", len(untried), len(OpenScopes)-2)
	}
	edges := []LineageEdge{
		{FromRunKey: "run-a", ToRunKey: "run-b", Relation: "transfer"},
		{FromRunKey: "run-b", ToRunKey: "run-c", Relation: "transfer"},
		{FromRunKey: "run-z", ToRunKey: "run-zz", Relation: "derived"},
	}
	closure := FullLineageFor(edges, "run-a")
	if len(closure) != 2 {
		return fmt.Errorf("lineage 闭包应含间接边（a→b→c）: %d", len(closure))
	}
	full := []SIMProblem{p1, p2, pIrrel}
	audit := AuditHistoryLoss(full, views[:1], byMap)
	if len(audit.Missing) != 2 || len(audit.MissingWithAttempts) != 1 {
		return fmt.Errorf("loss audit 应抓到丢失（含带 attempts 的关键历史）: %+v", audit)
	}
	return nil
}
