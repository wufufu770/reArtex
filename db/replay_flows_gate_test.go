package db

// ARCH-2.3：WebFuzz 高价值门槛与单任务次数上限的存取层断言（红→绿）。

import (
	"errors"
	"testing"
)

func TestWebfuzzQuotaAndMetadata(t *testing.T) {
	d := notifyTestDB(t)
	const taskID int64 = 92302
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM replay_flows WHERE task_id=$1`, taskID)
		_, _ = d.Exec(`DELETE FROM webfuzz_task_budget WHERE task_id=$1`, taskID)
	})

	// 原子次数预留：上限 3，第 4 次必须拒绝且不增加计数。
	for want := 1; want <= 3; want++ {
		used, err := d.ReserveWebfuzzQuota(taskID, 3)
		if err != nil || used != want {
			t.Fatalf("第 %d 次预留失败: used=%d err=%v", want, used, err)
		}
	}
	if _, err := d.ReserveWebfuzzQuota(taskID, 3); !errors.Is(err, ErrWebfuzzQuotaExceeded) {
		t.Fatalf("超上限应 ErrWebfuzzQuotaExceeded，got %v", err)
	}
	n, err := d.CountWebfuzzTaskReplays(taskID)
	if err != nil || n != 3 {
		t.Fatalf("预留次数应可查询: n=%d err=%v", n, err)
	}

	// 元数据存储：task_id / high_value_tags / trigger / evidence_binding_id。
	id, err := d.SaveReplayFlowWithMeta(88, taskID, "flow-23",
		"POST /api/login HTTP/1.1\r\nHost: t.local\r\n\r\nuser=a", 500, "HTTP/1.1 500\n", 3,
		"login,auth", "high_value", 0)
	if err != nil {
		t.Fatalf("SaveReplayFlowWithMeta: %v", err)
	}
	if err := d.SetReplayFlowEvidence(id, 4321); err != nil {
		t.Fatalf("SetReplayFlowEvidence: %v", err)
	}
	got, err := d.GetReplayFlow(id)
	if err != nil || got == nil {
		t.Fatalf("GetReplayFlow: %v %+v", err, got)
	}
	if got.TaskID != taskID || got.HighValueTags != "login,auth" || got.Trigger != "high_value" ||
		got.EvidenceBindingID != 4321 {
		t.Fatalf("WebFuzz 元数据读回不符: %+v", got)
	}
	// 兼容旧签名（无元数据）。
	id2, err := d.SaveReplayFlow(88, "", "GET / HTTP/1.1\r\nHost: t.local\r\n\r\n", 200, "HTTP/1.1 200\n", 2)
	if err != nil {
		t.Fatalf("SaveReplayFlow: %v", err)
	}
	got2, _ := d.GetReplayFlow(id2)
	if got2.TaskID != 0 || got2.HighValueTags != "" || got2.Trigger != "" || got2.EvidenceBindingID != 0 {
		t.Fatalf("旧签名应写零值元数据: %+v", got2)
	}
}
