package db

import "testing"

// TestAutoContractExecutionDepthWhitelist 钉住深度四值白名单的精确集合
// （AUTO-01 契约：多一个少一个都算契约漂移）。exhaustive 是 TI-07 废弃
// 草稿值必须拒绝；空串拒绝（列 NOT NULL 无「未设置」态，AUTO-05 落列）。
func TestAutoContractExecutionDepthWhitelist(t *testing.T) {
	for _, v := range []string{
		TaskExecutionDepthQuick, TaskExecutionDepthStandard,
		TaskExecutionDepthDeep, TaskExecutionDepthComprehensive,
	} {
		if !ValidTaskExecutionDepth(v) {
			t.Fatalf("白名单值 %q 被拒", v)
		}
	}
	for _, bad := range []string{"", "exhaustive", "QUICK", "standard ", "full", "medium"} {
		if ValidTaskExecutionDepth(bad) {
			t.Fatalf("非法深度 %q 被接受", bad)
		}
	}
}

// TestAutoContractTopologyWhitelist 钉住拓扑三值白名单的精确集合。
func TestAutoContractTopologyWhitelist(t *testing.T) {
	for _, v := range []string{TaskExecutionTopologyAuto, TaskExecutionTopologySingle, TaskExecutionTopologyDelegated} {
		if !ValidTaskExecutionTopology(v) {
			t.Fatalf("白名单值 %q 被拒", v)
		}
	}
	for _, bad := range []string{"", "AUTO", "single ", "worker", "multi"} {
		if ValidTaskExecutionTopology(bad) {
			t.Fatalf("非法拓扑 %q 被接受", bad)
		}
	}
}

// TestAutoContractFieldsOrthogonal 钉住三字段正交性：auto 是拓扑值但不是
// 资源模式值（execution_mode 是资源档位，不是第二种任务难度）；深度值
// 不混进难度白名单（深度≠难度，难度也不决定派生与覆盖）。
func TestAutoContractFieldsOrthogonal(t *testing.T) {
	if ValidTaskExecutionMode(TaskExecutionTopologyAuto) {
		t.Fatal("拓扑值 auto 混进资源模式白名单——execution_mode 是资源档位，枚举不得串门")
	}
	if ValidTaskDifficulty(TaskExecutionDepthDeep) {
		t.Fatal("深度值混进难度白名单——深度≠难度")
	}
	if ValidTaskExecutionDepth(TaskDifficultyExpert) {
		t.Fatal("难度值混进难度白名单——难度≠深度")
	}
}

// TestAutoContractDefaults 钉住 AUTO-16 默认值契约：
//   - 新任务默认请求拓扑=auto（真实库列默认值核对，DDL 漂移即红）；
//   - AUTO 默认解析=single、默认 agent 数=1（派生不是默认态）；
//   - specialist ≤2、总 agent ≤3（1 主+2 临时）常量自洽且在白名单内。
func TestAutoContractDefaults(t *testing.T) {
	if AutoDefaultRequestedTopology != TaskExecutionTopologyAuto {
		t.Fatalf("新任务默认请求拓扑应为 auto, got %q", AutoDefaultRequestedTopology)
	}
	if AutoDefaultResolvedTopology != TaskExecutionTopologySingle {
		t.Fatalf("AUTO 默认解析应为 single（派生不是默认态）, got %q", AutoDefaultResolvedTopology)
	}
	if AutoDefaultAgentCount != 1 {
		t.Fatalf("默认 agent 数应为 1, got %d", AutoDefaultAgentCount)
	}
	if AutoMaxSpecialists != 2 || AutoMaxTotalAgents != 3 {
		t.Fatalf("specialist/总 agent 上限应为 2/3, got %d/%d", AutoMaxSpecialists, AutoMaxTotalAgents)
	}
	if AutoMaxSpecialists+AutoDefaultAgentCount != AutoMaxTotalAgents {
		t.Fatalf("上限不自洽: 1 主 + %d specialist ≠ %d", AutoMaxSpecialists, AutoMaxTotalAgents)
	}
	if !ValidTaskExecutionTopology(AutoDefaultResolvedTopology) {
		t.Fatalf("默认解析拓扑 %q 不在白名单", AutoDefaultResolvedTopology)
	}
	// 真实库列默认值核对（AUTO-05 落列 DEFAULT 'auto'；列默认漂移=新任务
	// 不再默认交判定，直接红）。
	d := openTestDB(t)
	t.Cleanup(func() { _ = d.Close() })
	var colDefault string
	if err := d.QueryRow(
		`SELECT column_default FROM information_schema.columns
		 WHERE table_name='tasks' AND column_name='execution_topology'`).Scan(&colDefault); err != nil {
		t.Fatalf("查列默认值失败: %v", err)
	}
	if colDefault != "'auto'::text" && colDefault != "'auto'" {
		t.Fatalf("execution_topology 列默认应为 'auto', got %q", colDefault)
	}
}
