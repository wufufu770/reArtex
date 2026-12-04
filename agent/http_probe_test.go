package agent

// G-09 http_probe 批量存活检测测试（卡面验收 3）：
//  1. 50 目标一次调用返回 50 项逐项结果，1 项超时不影响其余项；超 50 自动分批；
//  2. 未带任务身份整批拒绝（A-01）；
//  3. 范围外主机逐项拒绝，不影响同批范围内目标。
//
// 环回靶场经 ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK=1 放开（各测试 t.Setenv 自管），
// 不替换传输层——测试跑的是生产同款 client（netguard 拨号守卫 + 任务范围钩子）。

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newProbeTestMux 是探测靶场路由：/ok 秒回 200；/never 慢于单目标超时（制造
// 「1 项目标超时」夹具）。
func newProbeTestMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/ok", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("pong"))
	})
	mux.HandleFunc("/never", func(_ http.ResponseWriter, _ *http.Request) {
		time.Sleep(2 * probeTargetTimeout)
	})
	return mux
}

// newProbeTestServer 起一个测试结束自动关闭的环回 HTTP 服务。
func newProbeTestServer(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// probeCtx 是带任务身份的工具调用上下文。
func probeCtx(taskID int64) context.Context {
	return WithRunInfo(context.Background(), RunInfo{TaskID: taskID})
}

// callProbeOn 用显式 ToolSet 调一次 http_probe，解析 JSON 返回。
func callProbeOn(t *testing.T, tsx *ToolSet, taskID int64, targets []map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"targets": targets})
	if err != nil {
		t.Fatal(err)
	}
	res, err := tsx.httpProbeTool().Call(probeCtx(taskID), raw, nil)
	if err != nil {
		t.Fatalf("http_probe Call: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(res.Flatten()), &out); err != nil {
		t.Fatalf("解析结果: %v\nraw: %s", err, res.Flatten())
	}
	return out
}

// probeToolsetWithLoopbackScope 建工具集并把 127.0.0.1 纳入任务范围（插一条
// ip=127.0.0.1 且根域落在任务范围内的资产——TrafficScopeHosts 的口径）。
func probeToolsetWithLoopbackScope(t *testing.T, fx *wcFixture) *ToolSet {
	t.Helper()
	var fxRoot string
	if err := fx.d.QueryRow(`SELECT root_domain FROM assets WHERE id=$1`, fx.anchorID).Scan(&fxRoot); err != nil {
		t.Fatal(err)
	}
	var loopID int64
	if err := fx.d.QueryRow(`INSERT INTO assets(type, ip, root_domain, task_ids, last_seen)
VALUES ('ip', '127.0.0.1', $1, ARRAY[$2]::bigint[], now()) RETURNING id`, fxRoot, fx.task.ID).Scan(&loopID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fx.d.Exec(`DELETE FROM assets WHERE id=$1`, loopID) })
	tsx := NewToolSet(fx.d.Exploration(fx.task.ExplorationID), "worker")
	tsx.SetTaskID(fx.task.ID)
	tsx.SetAssetStore(fx.d.Assets(), fx.d.Companies())
	return tsx
}

// TestHTTPProbeBatchIsolationAndChunking 验收 3 原样：50 目标一次调用返回 50 项
// （1 项超时 + 1 项无效 URL 均不影响其余项）；55 目标自动分 2 批。
func TestHTTPProbeBatchIsolationAndChunking(t *testing.T) {
	fx := newWCFixture(t)
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	srv := newProbeTestServer(t, newProbeTestMux())
	tsx := probeToolsetWithLoopbackScope(t, fx)

	targets := []map[string]any{}
	for i := 0; i < 48; i++ {
		targets = append(targets, map[string]any{"url": srv.URL + fmt.Sprintf("/ok?i=%d", i)})
	}
	targets = append(targets, map[string]any{"url": srv.URL + "/never"})
	targets = append(targets, map[string]any{"url": srv.URL + "/bad\x7f"})

	res := callProbeOn(t, tsx, fx.task.ID, targets)
	if int(res["total"].(float64)) != 50 {
		t.Fatalf("50 目标应返回 50 项: %v", res["total"])
	}
	if int(res["batches"].(float64)) != 1 {
		t.Fatalf("50 目标应单批: %v", res["batches"])
	}
	results := res["results"].([]any)
	alive, errored := 0, 0
	for _, r := range results {
		item := r.(map[string]any)
		if item["alive"] == true {
			alive++
			if item["status"].(float64) != 200 {
				t.Fatalf("存活项状态应 200: %v", item)
			}
			continue
		}
		errored++
		if s, _ := item["error"].(string); s == "" {
			t.Fatalf("失败项应带 error: %v", item)
		}
	}
	if alive != 48 || errored != 2 {
		t.Fatalf("48 存活 + 2 失败（1 超时 1 无效 URL），实际 alive=%d errored=%d", alive, errored)
	}

	// 超 50 自动分批：55 目标 → batches=2、逐项齐全。
	targets55 := []map[string]any{}
	for i := 0; i < 55; i++ {
		targets55 = append(targets55, map[string]any{"url": srv.URL + fmt.Sprintf("/ok?j=%d", i)})
	}
	res55 := callProbeOn(t, tsx, fx.task.ID, targets55)
	if int(res55["total"].(float64)) != 55 || int(res55["batches"].(float64)) != 2 {
		t.Fatalf("55 目标应分 2 批: total=%v batches=%v", res55["total"], res55["batches"])
	}
}

// TestHTTPProbeTimeoutIsolationPerItem 精确断言「1 项超时不影响其余项」+ asset_id
// 原样回传对账。
func TestHTTPProbeTimeoutIsolationPerItem(t *testing.T) {
	fx := newWCFixture(t)
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	srv := newProbeTestServer(t, newProbeTestMux())
	tsx := probeToolsetWithLoopbackScope(t, fx)

	targets := []map[string]any{
		{"url": srv.URL + "/ok?a=1", "asset_id": 11},
		{"url": srv.URL + "/never"},
		{"url": srv.URL + "/ok?a=2", "asset_id": 13},
	}
	res := callProbeOn(t, tsx, fx.task.ID, targets)
	results := res["results"].([]any)
	if len(results) != 3 {
		t.Fatalf("应逐项返回 3 项: %d", len(results))
	}
	mid := results[1].(map[string]any)
	if mid["alive"] == true {
		t.Fatalf("超时项不应存活: %v", mid)
	}
	if s, _ := mid["error"].(string); s == "" {
		t.Fatalf("超时项应带 error: %v", mid)
	}
	for _, idx := range []int{0, 2} {
		item := results[idx].(map[string]any)
		if item["alive"] != true {
			t.Fatalf("正常项应存活: %v", item)
		}
		if _, ok := item["latency_ms"].(float64); !ok {
			t.Fatalf("存活项应带 latency_ms: %v", item)
		}
	}
	if got := results[0].(map[string]any)["asset_id"].(float64); got != 11 {
		t.Fatalf("asset_id 应回传: %v", got)
	}
}

// TestHTTPProbeRejectsNoTaskIdentity 是 A-01 面：未带任务身份的调用整批拒绝
// （不是逐项放行）。
func TestHTTPProbeRejectsNoTaskIdentity(t *testing.T) {
	fx := newWCFixture(t)
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	srv := newProbeTestServer(t, newProbeTestMux())
	tsx := NewToolSet(fx.d.Exploration(fx.task.ExplorationID), "worker")
	tsx.SetTaskID(fx.task.ID)
	raw, _ := json.Marshal(map[string]any{"targets": []map[string]any{{"url": srv.URL + "/ok"}}})
	res, err := tsx.httpProbeTool().Call(context.Background(), raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Flatten(), "任务身份") {
		t.Fatalf("无身份应被拒: %s", res.Flatten())
	}
}

// TestHTTPProbeScopeBoundary 是范围边界：范围外主机逐项拒绝（不影响同批范围内
// 目标）——RFC1918 允私网拨号但不在任务范围 ⇒ 拒。
func TestHTTPProbeScopeBoundary(t *testing.T) {
	fx := newWCFixture(t)
	t.Setenv("ARTEX_AGENT_EGRESS_ALLOW_LOOPBACK", "1")
	srv := newProbeTestServer(t, newProbeTestMux())
	tsx := probeToolsetWithLoopbackScope(t, fx)

	res := callProbeOn(t, tsx, fx.task.ID, []map[string]any{
		{"url": srv.URL + "/ok"},
		{"url": "http://10.66.66.66/ok"},
	})
	results := res["results"].([]any)
	first := results[0].(map[string]any)
	second := results[1].(map[string]any)
	if first["alive"] != true {
		t.Fatalf("范围内目标应存活: %v", first)
	}
	if second["alive"] == true || !strings.Contains(second["error"].(string), "不在本任务范围内") {
		t.Fatalf("范围外目标应逐项拒绝: %v", second)
	}
}
