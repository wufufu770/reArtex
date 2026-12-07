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
		t.Fatal("难度值混进深度白名单——难度≠深度")
	}
}
