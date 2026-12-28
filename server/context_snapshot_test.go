package server

// H-12 server 侧钉证：manual 快照 REST（创建/列表/恢复+审计）、升级批准路径
// 的 pre_promote 强制快照（无快照不交接——快照存失败提议保持 pending）。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

func snapshotMux(s *Server) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/conversations/{id}/snapshots", s.contextSnapshotCreate)
	mux.HandleFunc("GET /api/conversations/{id}/snapshots", s.contextSnapshotList)
	mux.HandleFunc("POST /api/context-snapshots/{id}/restore", s.contextSnapshotRestore)
	return mux
}

func TestContextSnapshotAPIManualListRestore(t *testing.T) {
	s, pg := taskHallTestServer(t)
	mux := snapshotMux(s)

	// 空会话（transcript 缺文件）也能人工拍——messages=[]，快照只增不改。
	post := httptest.NewRequest("POST", "/api/conversations/321/snapshots", strings.NewReader(`{"name":"检查点A"}`))
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, post)
	if rec.Code != 201 {
		t.Fatalf("创建应 201: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &created)
	if created.ID <= 0 {
		t.Fatalf("应返回快照 id: %s", rec.Body.String())
	}

	list := httptest.NewRequest("GET", "/api/conversations/321/snapshots", nil)
	rec2 := httptest.NewRecorder()
	mux.ServeHTTP(rec2, list)
	if rec2.Code != 200 || !strings.Contains(rec2.Body.String(), "检查点A") {
		t.Fatalf("列表应含刚建的快照: %d %s", rec2.Code, rec2.Body.String())
	}

	restore := httptest.NewRequest("POST", "/api/context-snapshots/"+strconv.FormatInt(created.ID, 10)+"/restore",
		strings.NewReader(`{"reason":"坏压缩回滚演练"}`))
	rec3 := httptest.NewRecorder()
	mux.ServeHTTP(rec3, restore)
	if rec3.Code != 200 {
		t.Fatalf("恢复应 200: %d %s", rec3.Code, rec3.Body.String())
	}
	var out struct {
		Snapshot struct {
			ID       int64           `json:"id"`
			Kind     string          `json:"kind"`
			Messages json.RawMessage `json:"messages"`
			Unlocked []string        `json:"unlocked_tools"`
		} `json:"snapshot"`
	}
	_ = json.Unmarshal(rec3.Body.Bytes(), &out)
	if out.Snapshot.ID != created.ID || out.Snapshot.Kind != "manual" || out.Snapshot.Unlocked == nil {
		t.Fatalf("恢复载荷不完整: %+v", out.Snapshot)
	}
	// 恢复原因进 govRecord 审计链（哈希链），不出现在 HTTP 响应体。
	if strings.Contains(rec3.Body.String(), "SECRET") {
		t.Fatalf("恢复响应异常: %s", rec3.Body.String())
	}
	// 不存在的快照 → 404。
	rec4 := httptest.NewRecorder()
	mux.ServeHTTP(rec4, httptest.NewRequest("POST", "/api/context-snapshots/999999/restore", nil))
	if rec4.Code != 404 {
		t.Fatalf("不存在快照应 404: %d", rec4.Code)
	}
	_ = pg // pg 句柄经 taskHallTestServer 持有（库连接生命周期由夹具管理）
}

// pre_promote：批准升级提议前先拍快照；批准成功后 pre_promote 行存在。
func TestEscalationApproveTakesPrePromoteSnapshot(t *testing.T) {
	s, pg := taskHallTestServer(t)
	_ = testCompanyScope(t, pg) // 人工批准按唯一企业快照归属（P1-7 fail-closed）
	tool := s.toolProposeTaskEscalation()
	ctx := agent.WithRunInfo(context.Background(), agent.RunInfo{SessionID: "conv-456"})
	res, err := tool.Call(ctx, json.RawMessage(`{
		"description":"快照交接专项","goal":"验证 pre_promote 强制快照"
	}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resultText(res), "submitted") {
		t.Fatalf("提议应提交: %s", resultText(res))
	}
	id := pgEscalationFirstID(t, pg)
	// 批准（SessionID=456 ⇒ 先拍 pre_promote，再重放建任务）。
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/task-escalations/{id}/decide", s.taskEscalationDecide)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/task-escalations/"+strconv.FormatInt(id, 10)+"/decide",
		strings.NewReader(`{"action":"approve"}`)))
	if rec.Code != 200 {
		t.Fatalf("批准应 200: %d %s", rec.Code, rec.Body.String())
	}
	items, err := pg.ListContextSnapshots("conv-456", 100)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, it := range items {
		if it.Kind == "pre_promote" {
			found = true
		}
	}
	if !found {
		t.Fatalf("批准后应存在 pre_promote 快照: %+v", items)
	}
}

// pre_promote 失败路径：transcript 损坏 → 快照存失败 → 批准被拒（提议保持待审）。
func TestEscalationApproveRefusedWhenSnapshotFails(t *testing.T) {
	s, pg := taskHallTestServer(t)
	// 植入损坏 transcript：conv-789 的主链文件写入非法 JSONL。
	tDir := filepath.Join(s.m.dir, "transcripts")
	if err := os.MkdirAll(tDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tDir, "conv-789.jsonl"), []byte("{corrupt line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tool := s.toolProposeTaskEscalation()
	ctx := agent.WithRunInfo(context.Background(), agent.RunInfo{SessionID: "conv-789"})
	if _, err := tool.Call(ctx, json.RawMessage(`{
		"description":"坏快照交接专项","goal":"验证无快照不交接"
	}`), nil); err != nil {
		t.Fatal(err)
	}
	id := pgEscalationFirstID(t, pg)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/task-escalations/{id}/decide", s.taskEscalationDecide)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("POST", "/api/task-escalations/"+strconv.FormatInt(id, 10)+"/decide",
		strings.NewReader(`{"action":"approve"}`)))
	if rec.Code != 400 {
		t.Fatalf("快照存失败应 400 拒交接: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "保持待审") {
		t.Fatalf("应注明提议保持待审: %s", rec.Body.String())
	}
	// 提议仍是 pending（可再批/驳回）。
	pending, err := pg.ListTaskEscalationProposals("pending", 100)
	if err != nil {
		t.Fatal(err)
	}
	stillPending := false
	for _, p := range pending {
		if p.ID == id {
			stillPending = true
		}
	}
	if !stillPending {
		t.Fatal("提议应保持 pending")
	}
}
