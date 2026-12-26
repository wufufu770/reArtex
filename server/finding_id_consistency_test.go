package server

// FINDING-ID-CONSISTENCY-1：任务内列表的 id 是 exploration_nodes.id，
// 详情接口按行 id 优先、节点 id 回退解析；前端不再产生节点 id 详情 URL。

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestFindingDetailAcceptsNodeIDAndPrefersRowID(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	h := s.Handler()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	do := func(method, path string) (int, []byte) {
		t.Helper()
		r := httptest.NewRequest(method, path, bytes.NewReader(nil))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code, rec.Body.Bytes()
	}

	created, err := m.CreateTaskWithOptions("fid-consistency", "查 id 空间", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	taskID, err := strconv.ParseInt(created.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	tsk := m.ResolveTask(created.ID)
	if tsk == nil {
		t.Fatal("任务未装配")
	}
	nodeID, err := tsk.Store.AddNode(db.KindFinding,
		map[string]any{"title": "注入", "summary": "可验证注入", "severity": "critical"}, 0, "confirmed", "human", nil)
	if err != nil {
		t.Fatal(err)
	}
	findingID, err := m.pg.AddFinding(taskID, nodeID, "sqli", "注入", db.SeverityCritical, "可验证注入", "证据内容", "worker", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.pg.DeleteFinding(findingID) })
	if findingID == nodeID {
		t.Skipf("两个 BIGSERIAL 空间本次恰好同值（%d），跳过二义性用例", findingID)
	}

	// 任务内列表 id=nodeID、finding_id=findingID。
	code, body := do(http.MethodGet, "/api/exploration/findings?task="+created.ID)
	if code != 200 {
		t.Fatalf("任务内列表应 200，实际 %d: %s", code, body)
	}
	var taskItems []map[string]any
	if err := json.Unmarshal(body, &taskItems); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range taskItems {
		if it["finding_id"] == strconv.FormatInt(findingID, 10) {
			found = true
			if it["id"] != strconv.FormatInt(nodeID, 10) {
				t.Fatalf("任务内列表 id 应为 nodeID=%d，实际 %v", nodeID, it["id"])
			}
		}
	}
	if !found {
		t.Fatalf("任务内列表未找到 finding_id=%d: %s", findingID, body)
	}

	// 行 id 与节点 id 都能打开同一条详情，且返回规范化的行 id。
	for _, wantID := range []int64{findingID, nodeID} {
		code, body = do(http.MethodGet, "/api/exploration/findings/"+strconv.FormatInt(wantID, 10))
		if code != 200 {
			t.Fatalf("详情 %d 应 200，实际 %d: %s", wantID, code, body)
		}
		var dto map[string]any
		if err := json.Unmarshal(body, &dto); err != nil {
			t.Fatal(err)
		}
		if dto["id"] != strconv.FormatInt(findingID, 10) || dto["finding_id"] != strconv.FormatInt(findingID, 10) {
			t.Fatalf("详情 %d 返回了非规范 id: id=%v finding_id=%v", wantID, dto["id"], dto["finding_id"])
		}
	}

	// 孤立 finding 节点（无 findings 行）仍 404；非法 id 仍 400。
	orphan, err := tsk.Store.AddNode(db.KindFinding,
		map[string]any{"title": "孤立", "summary": "无独立行"}, 0, "confirmed", "human", nil)
	if err != nil {
		t.Fatal(err)
	}
	code, body = do(http.MethodGet, "/api/exploration/findings/"+strconv.FormatInt(orphan, 10))
	if code != 404 || !strings.Contains(string(body), "finding not found") {
		t.Fatalf("孤立节点应 404 finding not found，实际 %d: %s", code, body)
	}
	code, _ = do(http.MethodGet, "/api/exploration/findings/0")
	if code != 400 {
		t.Fatalf("id=0 应 400，实际 %d", code)
	}
}
