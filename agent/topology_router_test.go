package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestTopologyRouterResolve 钉住 AUTO-20 拓扑路由统一接口：
//   - single 锁定：即便三门全满足仍落 single、Spawn=false；
//   - delegated 请求：受三门与上限约束（三门不满足仍落 single，满足才 delegated）；
//   - auto 与空串（旧任务兼容）：默认解析 single，三门满足才 delegated；
//   - 阶段配额收紧（首版 SpecialistFirstBatchMax=1）生效，且超契约上限的配置
//     会被自动钳回 db.AutoMaxSpecialists（不放大硬上限）；
//   - nil receiver 安全。
func TestTopologyRouterResolve(t *testing.T) {
	r := NewTopologyRouter()
	parallelSig := SpawnSignals{BranchCount: 3}
	idleSig := SpawnSignals{BranchCount: 1, ContextRatio: 0.4, ContextAfterCompact: 0.4}

	// ① single 锁定：三门全满足也不派生。
	topo, dec := r.Resolve(db.TaskExecutionTopologySingle, SpawnSignals{
		ContextRatio: 0.9, ContextAfterCompact: 0.9, BranchCount: 5, NeedsIsolatedVerify: true,
	})
	if topo != db.TaskExecutionTopologySingle || dec.Spawn || dec.MaxAgents != 0 {
		t.Fatalf("single 锁定不应派生: topo=%s dec=%+v", topo, dec)
	}

	// ② delegated 请求但三门不满足 → 仍落 single（不是无限派生）。
	topo, dec = r.Resolve(db.TaskExecutionTopologyDelegated, idleSig)
	if topo != db.TaskExecutionTopologySingle || dec.Spawn {
		t.Fatalf("delegated 三门不满足应落 single: topo=%s dec=%+v", topo, dec)
	}

	// ③ delegated 请求且三门满足 → delegated，配额 ≤2。
	topo, dec = r.Resolve(db.TaskExecutionTopologyDelegated, parallelSig)
	if topo != db.TaskExecutionTopologyDelegated || !dec.Spawn || dec.MaxAgents != 2 {
		t.Fatalf("delegated 并行门应派生 2 个: topo=%s dec=%+v", topo, dec)
	}

	// ④ auto / 空串（旧任务兼容）：零信号落 single，三门满足落 delegated。
	for _, req := range []string{db.TaskExecutionTopologyAuto, "", "  "} {
		topo, dec = r.Resolve(req, idleSig)
		if topo != db.TaskExecutionTopologySingle || dec.Spawn {
			t.Fatalf("req=%q 零信号应落 single: topo=%s dec=%+v", req, topo, dec)
		}
		topo, dec = r.Resolve(req, parallelSig)
		if topo != db.TaskExecutionTopologyDelegated || !dec.Spawn {
			t.Fatalf("req=%q 并行门应落 delegated: topo=%s dec=%+v", req, topo, dec)
		}
	}

	// ⑤ 首版收紧到 1（AUTO-18）生效；试图放大到 10 被钳回 AutoMaxSpecialists(2)。
	rFirst := &TopologyRouter{MaxSpecialists: SpecialistFirstBatchMax}
	if _, dec := rFirst.Resolve(db.TaskExecutionTopologyAuto, parallelSig); dec.MaxAgents != 1 {
		t.Fatalf("首版收紧配额应为 1, got %d", dec.MaxAgents)
	}
	rOver := &TopologyRouter{MaxSpecialists: 10}
	if _, dec := rOver.Resolve(db.TaskExecutionTopologyAuto, parallelSig); dec.MaxAgents > db.AutoMaxSpecialists {
		t.Fatalf("超上限配置应被钳回 %d, got %d", db.AutoMaxSpecialists, dec.MaxAgents)
	}

	// ⑥ nil receiver 安全。
	var nilRouter *TopologyRouter
	if topo, dec := nilRouter.Resolve(db.TaskExecutionTopologyAuto, idleSig); topo != db.TaskExecutionTopologySingle || dec.Spawn {
		t.Fatalf("nil router 应安全回落 single: topo=%s dec=%+v", topo, dec)
	}
}
