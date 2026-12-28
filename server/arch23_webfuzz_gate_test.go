package server

// ARCH-2.3：WebFuzz 高价值门槛 + 单任务次数上限 + 异常响应挂 evidence（红→绿断言）。
// 硬要求：只对登录/鉴权/上传/支付/参数敏感/状态变更或人工勾选触发；
// 禁止全量 fuzz；范围预检/全量转义/凭据剥离不削弱。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestArch23WebfuzzHighValueGateAndQuota(t *testing.T) {
	f := newMitmFixture(t)
	_, _ = f.startProxy(t)
	hostPort := strings.TrimPrefix(f.target.URL, "http://")

	// 非高价值 GET 且未人工勾选 → 403，且零发包记录、零次数预留。
	rec := f.request(http.MethodPost, "/api/webfuzz/replay",
		fmt.Sprintf(`{"project_id":%d,"request":"GET /static/index.html HTTP/1.1\r\nHost: %s\r\n\r\n"}`,
			f.projectID, hostPort))
	if rec.Code != 403 {
		t.Fatalf("非高价值且未勾选应 403（禁止全量 fuzz）: %d %s", rec.Code, rec.Body)
	}
	if n := arch23ReplayCount(t, f.s.m.pg, f.projectID); n != 0 {
		t.Fatalf("403 不得落发包记录: n=%d", n)
	}

	// 高价值标签（登录）自动放行，并如实标记 trigger/tags/task_id。
	loginReq := "POST /api/login HTTP/1.1\r\nHost: " + hostPort + "\r\nContent-Type: application/x-www-form-urlencoded\r\n\r\nuser=alice&password=secret"
	rec = f.request(http.MethodPost, "/api/webfuzz/replay",
		fmt.Sprintf(`{"project_id":%d,"request":%s}`, f.projectID, mitmJSONString(loginReq)))
	if rec.Code != 200 {
		t.Fatalf("高价值登录接口应放行: %d %s", rec.Code, rec.Body)
	}
	var rep webfuzzReplay
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	row, err := f.s.m.pg.GetReplayFlow(rep.ID)
	if err != nil || row == nil {
		t.Fatalf("读重放行失败: %v %+v", err, row)
	}
	if row.TaskID != f.taskID || row.Trigger != "high_value" || !strings.Contains(row.HighValueTags, "login") {
		t.Fatalf("高价值归属/标签不符: %+v", row)
	}

	// 人工勾选：非高价值 GET 也可显式触发；凭据剥离生效。
	manualReq := "GET /public/info HTTP/1.1\r\nHost: " + hostPort + "\r\nAuthorization: Bearer supersecret1234567890abcdef\r\nCookie: session=topsecret\r\n\r\n"
	rec = f.request(http.MethodPost, "/api/webfuzz/replay",
		fmt.Sprintf(`{"project_id":%d,"manual":true,"request":%s}`, f.projectID, mitmJSONString(manualReq)))
	if rec.Code != 200 {
		t.Fatalf("人工勾选应放行: %d %s", rec.Code, rec.Body)
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &rep)
	row, err = f.s.m.pg.GetReplayFlow(rep.ID)
	if err != nil || row == nil {
		t.Fatal(err)
	}
	if row.Trigger != "manual" || strings.Contains(row.Request, "supersecret1234567890abcdef") || strings.Contains(row.Request, "topsecret") {
		t.Fatalf("人工勾选/凭据剥离异常: %+v", row)
	}

	// 单任务次数上限：预置剩余 1 次，第 1 次成功、第 2 次 429 且不发包。
	if _, err := f.s.m.pg.Exec(
		`INSERT INTO webfuzz_task_budget(task_id, used) VALUES ($1,$2) ON CONFLICT (task_id) DO UPDATE SET used=EXCLUDED.used`,
		f.taskID, webfuzzMaxPerTask-1); err != nil {
		t.Fatal(err)
	}
	rec = f.request(http.MethodPost, "/api/webfuzz/replay",
		fmt.Sprintf(`{"project_id":%d,"manual":true,"request":%s}`, f.projectID, mitmJSONString(manualReq)))
	if rec.Code != 200 {
		t.Fatalf("上限内最后一次应 200: %d %s", rec.Code, rec.Body)
	}
	before := arch23ReplayCount(t, f.s.m.pg, f.projectID)
	rec = f.request(http.MethodPost, "/api/webfuzz/replay",
		fmt.Sprintf(`{"project_id":%d,"manual":true,"request":%s}`, f.projectID, mitmJSONString(manualReq)))
	if rec.Code != 429 {
		t.Fatalf("超单任务次数上限应 429: %d %s", rec.Code, rec.Body)
	}
	if after := arch23ReplayCount(t, f.s.m.pg, f.projectID); after != before {
		t.Fatalf("429 不得落发包记录: before=%d after=%d", before, after)
	}

	// 范围预检保持：403 且不落行。
	rec = f.request(http.MethodPost, "/api/webfuzz/replay",
		fmt.Sprintf(`{"project_id":%d,"manual":true,"request":"GET / HTTP/1.1\r\nHost: evil.example\r\n\r\n"}`, f.projectID))
	if rec.Code != 403 {
		t.Fatalf("范围外应 403: %d %s", rec.Code, rec.Body)
	}
	// 全量转义保持：证据 HTML 不得把原文当标记渲染。
	page := string(webfuzzCaptureHTML(&db.ReplayFlow{
		ID: row.ID, ProjectID: row.ProjectID, Request: "GET /<script>alert(1)</script> HTTP/1.1",
		ResponseHead: "HTTP/1.1 500 <img src=x>",
	}))
	if strings.Contains(page, "<script>alert(1)</script>") || !strings.Contains(page, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Fatalf("WebFuzz 证据页必须全量转义: %q", page)
	}
}

func arch23ReplayCount(t *testing.T, pg *db.DB, projectID int64) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM replay_flows WHERE project_id=$1`, projectID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestArch23WebfuzzAnomalyBindsEvidence(t *testing.T) {
	f := newMitmFixture(t)
	_, _ = f.startProxy(t)

	// 同 host（127.0.0.1 已在任务范围内）上的 500 异常响应目标。
	errTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "<script>ANOMALY-500</script>")
	}))
	t.Cleanup(errTarget.Close)
	hostPort := strings.TrimPrefix(errTarget.URL, "http://")

	// P1-6：异常证据只能绑到本任务且与本次 host/URL 相关的 finding；先播种相关 finding。
	var relatedFinding int64
	if err := f.s.m.pg.QueryRow(`INSERT INTO findings(task_id,name) VALUES($1,$2) RETURNING id`,
		f.taskID, "webfuzz anomaly host "+hostPort).Scan(&relatedFinding); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.s.m.pg.Exec(`DELETE FROM findings WHERE id=$1`, relatedFinding) })

	// 人工勾选触发异常响应重放。
	raw := "POST /api/pay HTTP/1.1\r\nHost: " + hostPort + "\r\nContent-Type: application/json\r\n\r\n{\"amount\":1}"
	rec := f.request(http.MethodPost, "/api/webfuzz/replay",
		fmt.Sprintf(`{"project_id":%d,"manual":true,"request":%s}`, f.projectID, mitmJSONString(raw)))
	if rec.Code != 200 {
		t.Fatalf("异常响应重放应落行: %d %s", rec.Code, rec.Body)
	}
	var rep webfuzzReplay
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.StatusCode != 500 || rep.EvidenceBindingID <= 0 {
		t.Fatalf("异常响应应挂 evidence 并返回 binding id: %+v", rep)
	}
	row, err := f.s.m.pg.GetReplayFlow(rep.ID)
	if err != nil || row == nil || row.EvidenceBindingID != rep.EvidenceBindingID {
		t.Fatalf("evidence_binding_id 未回写: %+v err=%v", row, err)
	}
	// evidence 侧可查：binding 指向的快照存在，且响应正文落进 evidence 目录。
	var findingID int64
	var snapshotID string
	if err := f.s.m.pg.QueryRow(`SELECT finding_id, snapshot_id FROM finding_traffic_bindings WHERE id=$1`,
		rep.EvidenceBindingID).Scan(&findingID, &snapshotID); err != nil {
		t.Fatalf("evidence 绑定不存在: %v", err)
	}
	store := f.s.evidenceStore()
	binding, err := store.Binding(context.Background(), findingID, rep.EvidenceBindingID)
	if err != nil {
		t.Fatalf("evidence.Store.Binding 不可查: %v", err)
	}
	body, _, err := store.OpenBody(binding.Snapshot, "response")
	if err != nil {
		t.Fatalf("evidence 响应正文不可读: %v", err)
	}
	defer body.Close()
	rawBody, err := io.ReadAll(body)
	if err != nil || !strings.Contains(string(rawBody), "ANOMALY-500") {
		t.Fatalf("evidence 响应正文不含异常响应: err=%v body=%q", err, string(rawBody))
	}
	// 快照的响应哈希对应 evidence/blobs 下的内容寻址文件。
	blob := filepath.Join(f.s.m.dir, "evidence", "blobs", binding.Snapshot.RespHash[:2], binding.Snapshot.RespHash+".bin")
	if _, err := filepath.Abs(blob); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(blob); err != nil || !strings.Contains(string(data), "ANOMALY-500") {
		t.Fatalf("evidence 目录缺少异常响应 blob: %q err=%v", blob, err)
	}
}
