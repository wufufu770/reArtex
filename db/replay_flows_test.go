package db

// L-04（0.15.242）replay_flows 存取层测试：写入/读取/历史顺序/证据回写/幂等建表。
// 范围预检与受控出口发包在 server/webfuzz_api.go（那里有带真代理的两门测试）。

import (
	"testing"
)

func TestReplayFlowsStore(t *testing.T) {
	d := notifyTestDB(t)

	// Ensure 幂等：连调两次不炸（第二次是启动期迁移块的常规路径）。
	if err := d.EnsureReplayFlowsSchema(); err != nil {
		t.Fatalf("二次 EnsureReplayFlowsSchema 失败: %v", err)
	}

	id1, err := d.SaveReplayFlow(4242, "flow-a", "GET /a HTTP/1.1\r\nHost: t.local\r\n\r\n", 200, "HTTP/1.1 200 OK\n", 120)
	if err != nil {
		t.Fatalf("SaveReplayFlow 失败: %v", err)
	}
	id2, err := d.SaveReplayFlow(4242, "", "POST /b HTTP/1.1\r\nHost: t.local\r\n\r\nx=1", 500, "HTTP/1.1 500 Internal Server Error\n", 32)
	if err != nil {
		t.Fatalf("SaveReplayFlow(手写包) 失败: %v", err)
	}
	// request 必填：空原文拒绝落行（发包原文就是证据本身）。
	if _, err := d.SaveReplayFlow(4242, "", "", 200, "", 0); err == nil {
		t.Fatalf("空 request 应拒绝落行")
	}

	got, err := d.GetReplayFlow(id1)
	if err != nil || got == nil {
		t.Fatalf("GetReplayFlow(%d) 失败: %v %+v", id1, err, got)
	}
	if got.ProjectID != 4242 || got.FlowID != "flow-a" || got.StatusCode != 200 || got.RespLen != 120 {
		t.Fatalf("读回字段不符: %+v", got)
	}
	if got.CapturePNG != "" {
		t.Fatalf("初始 capture_png 应为空: %q", got.CapturePNG)
	}

	// 历史顺序：新→旧。
	items, err := d.ListReplayFlows(4242, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].ID != id2 || items[1].ID != id1 {
		t.Fatalf("历史顺序应为新→旧: %d 行", len(items))
	}

	// 证据回写后可读回。
	if err := d.SetReplayFlowCapture(id1, "abc123"); err != nil {
		t.Fatalf("SetReplayFlowCapture 失败: %v", err)
	}
	got, _ = d.GetReplayFlow(id1)
	if got == nil || got.CapturePNG != "abc123" {
		t.Fatalf("capture_png 回写失败: %+v", got)
	}

	// 项目隔离：别的项目看不到这批行。
	other, err := d.ListReplayFlows(999999, 10)
	if err != nil || len(other) != 0 {
		t.Fatalf("项目隔离失败: %d 行 err=%v", len(other), err)
	}

	// 不存在的行返回 nil, nil（与 GetPersonalProject 同口径）。
	missing, err := d.GetReplayFlow(987654321)
	if err != nil || missing != nil {
		t.Fatalf("不存在的行应返回 nil,nil: %+v %v", missing, err)
	}
}
