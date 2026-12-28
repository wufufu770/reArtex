package server

// P1-6：WebFuzz 证据跨任务错挂（红→绿断言）。
//
// 钉死四条边界：
//  1. A 任务的重放只认 A 任务（且意图归属一致）的 exchange，绝不绑 B 任务 exchange；
//  2. findingHint 指向他任务（或同任务但 host/URL 无关）的 finding 一律拒绝挂证；
//  3. 同任务且与本次 host/URL 相关的 finding（含显式 hint）正常挂证；
//  4. 无任何相关 finding 时只落 anomaly（replay_flows 异常记录），不盲绑
//     「该任务最新 finding」、不写 finding_traffic_bindings。
//
// 同时保留 ARCH-2.3 的高价值门槛、≤20 次原子配额、范围预检与全量转义。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func p16SeedExchange(t *testing.T, run *mitmRun, id string, taskID, intentID, ts int64, hostPort, path string, status int) {
	t.Helper()
	url := "http://" + hostPort + path
	_, err := run.tr.DB().Exec(`INSERT INTO exchanges
		(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path,egress_task_id,egress_decision,intent_id)
		VALUES(?,?,?,'POST',?,?,?,'text/html',?,?,'',?,?,?)`,
		id, ts, "127.0.0.1", path, url, status, 1, len("ANOMALY-500-P16"),
		taskID, "allow", intentID)
	if err != nil {
		t.Fatalf("seed exchange %s: %v", id, err)
	}
	_, err = run.tr.DB().Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body)
		VALUES(?,'POST '+?+' HTTP/1.1','HTTP/1.1 500 Internal Server Error',?,?)`,
		id, path, []byte("x"), []byte("ANOMALY-500-P16"))
	if err != nil {
		t.Fatalf("seed exchange_bodies %s: %v", id, err)
	}
}

func p16RecordFinding(t *testing.T, s *Server, taskID, expID int64, name, summary string) int64 {
	t.Helper()
	rec, err := s.evidenceStore().Record(t.Context(), db.RecordFindingInput{
		TaskID:        taskID,
		ExplorationID: expID,
		Worker:        "p16-test",
		VulnClass:     "P16_TEST",
		Name:          name,
		Severity:      db.SeverityLow,
		Summary:       summary,
	}, nil)
	if err != nil {
		t.Fatalf("record finding %q: %v", name, err)
	}
	t.Cleanup(func() {
		_, _ = s.m.pg.Exec(`DELETE FROM findings WHERE id=$1`, rec.FindingID)
	})
	return rec.FindingID
}

func p16Replay(t *testing.T, f *mitmFixture, hostPort, path string, findingHint int64) webfuzzReplay {
	t.Helper()
	raw := "POST " + path + " HTTP/1.1\r\nHost: " + hostPort +
		"\r\nContent-Type: application/json\r\n\r\n{\"amount\":1}"
	body := fmt.Sprintf(`{"project_id":%d,"manual":true,"request":%s`, f.projectID, mitmJSONString(raw))
	if findingHint > 0 {
		body += fmt.Sprintf(`,"finding_id":%d`, findingHint)
	}
	body += "}"
	rec := f.request(http.MethodPost, "/api/webfuzz/replay", body)
	if rec.Code != 200 {
		t.Fatalf("WebFuzz 重放应 200: %d %s", rec.Code, rec.Body)
	}
	var rep webfuzzReplay
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.StatusCode != 500 {
		t.Fatalf("期望 500 异常响应: %+v", rep)
	}
	return rep
}

func p16BindingCount(t *testing.T, pg *db.DB, findingID int64) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM finding_traffic_bindings WHERE finding_id=$1`, findingID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestP16WebfuzzEvidenceCrossTaskIsolation(t *testing.T) {
	f := newMitmFixture(t)
	_, _ = f.startProxy(t)
	run, ok := f.s.m.mitmGet(f.projectID)
	if !ok {
		t.Fatal("项目代理未运行")
	}
	pg := f.s.m.pg

	errTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, "<script>ANOMALY-500-P16</script>")
	}))
	t.Cleanup(errTarget.Close)
	hostPort := strings.TrimPrefix(errTarget.URL, "http://")

	// 任务 B：与 A 同项目但无委派关系，仅用于构造他任务 exchange/finding。
	taskB, err := f.s.m.CreateTask("P16 他任务", "cross-task", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskBID, err := strconv.ParseInt(taskB.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(taskBID) })
	var expA int64
	if err := pg.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, f.taskID).Scan(&expA); err != nil {
		t.Fatal(err)
	}
	// 任务 A 的活动意图（2.2 归属链路）：重放令牌须带它，exchange 也须带它。
	var intentA int64
	if err := pg.QueryRow(`INSERT INTO exploration_nodes(exploration_id,kind,state,payload)
		VALUES ($1,'intent','running','{"summary":"p16-a"}'::jsonb) RETURNING id`, expA).Scan(&intentA); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM exploration_nodes WHERE id=$1`, intentA) })

	// 诱饵 exchange（时间更新，旧实现 ORDER BY ts DESC 会优先撞上它们）：
	// ① B 任务的 exchange；② A 任务但意图号不属于 A 的 exchange。
	const decoyB = "p16-b-exchange"
	const decoyIntent = "p16-foreign-intent-exchange"
	now := time.Now().Unix()
	p16SeedExchange(t, run, decoyB, taskBID, 0, now+60, hostPort, "/api/pay", 500)
	p16SeedExchange(t, run, decoyIntent, f.taskID, 999999, now+30, hostPort, "/api/pay", 500)
	t.Cleanup(func() {
		_, _ = run.tr.DB().Exec(`DELETE FROM exchange_bodies WHERE id IN (?,?)`, decoyB, decoyIntent)
		_, _ = run.tr.DB().Exec(`DELETE FROM exchanges WHERE id IN (?,?)`, decoyB, decoyIntent)
	})

	findingB := p16RecordFinding(t, f.s, taskBID, taskB.ExpID, "B 任务支付异常", "他任务 "+hostPort+" /api/pay")
	findingAOther := p16RecordFinding(t, f.s, f.taskID, expA, "A 任务无关发现", "unrelated.example /static/index.html")

	// ① findingHint 指他任务 finding：必须拒绝（不挂证、不新建 finding）。
	beforeFindings := p16FindingCount(t, pg, f.taskID)
	rep := p16Replay(t, f, hostPort, "/api/pay", findingB)
	if rep.EvidenceBindingID != 0 {
		t.Errorf("[hint 他任务] findingHint 指他任务 finding 被错误挂证: binding=%d", rep.EvidenceBindingID)
	}
	if n := p16BindingCount(t, pg, findingB); n != 0 {
		t.Errorf("[hint 他任务] 他任务 finding 出现跨任务绑定: n=%d", n)
	}
	if after := p16FindingCount(t, pg, f.taskID); after != beforeFindings {
		t.Errorf("[hint 他任务] 非法 findingHint 不应在 A 任务下新建 finding: before=%d after=%d", beforeFindings, after)
	}

	// ② findingHint 指同任务但 host/URL 无关的 finding：同样拒绝。
	rep = p16Replay(t, f, hostPort, "/api/pay", findingAOther)
	if rep.EvidenceBindingID != 0 || p16BindingCount(t, pg, findingAOther) != 0 {
		t.Errorf("[hint 无关 host] 同任务但无关 host 的 findingHint 被错误挂证: %+v", rep)
	}

	// ③ 无 hint 且无相关 finding：只落 anomaly（replay_flows 异常行），不盲绑最新 finding。
	beforeBindings := p16AllBindingsForTask(t, pg, f.taskID)
	rep = p16Replay(t, f, hostPort, "/api/pay", 0)
	if rep.EvidenceBindingID != 0 {
		t.Errorf("[无匹配] 无相关 finding 时不得挂证（只落 anomaly）: binding=%d", rep.EvidenceBindingID)
	}
	if after := p16AllBindingsForTask(t, pg, f.taskID); after != beforeBindings {
		t.Errorf("[无匹配] 无相关 finding 时不得新增 A 任务绑定: before=%d after=%d", beforeBindings, after)
	}
	if n := p16BindingCount(t, pg, findingAOther); n != 0 {
		t.Errorf("[无匹配] 不得盲绑该任务最新 finding: n=%d", n)
	}
	row, err := pg.GetReplayFlow(rep.ID)
	if err != nil || row == nil || row.StatusCode != 500 || row.EvidenceBindingID != 0 {
		t.Fatalf("无匹配应只落 anomaly 重放行: %+v err=%v", row, err)
	}

	// ④ 同任务且与本次 host/URL 相关的 finding：正常挂证，且绑定 A 任务/意图的 exchange。
	findingARelated := p16RecordFinding(t, f.s, f.taskID, expA, "A 任务支付异常", "命中 "+hostPort+" /api/pay")
	rep = p16Replay(t, f, hostPort, "/api/pay", 0)
	p16AssertBoundToOwnExchange(t, f, run, rep, findingARelated, taskBID, decoyB, decoyIntent, hostPort, intentA)

	// ⑤ 显式 hint 指向同任务相关 finding：正常挂证，归属仍为 A。
	rep = p16Replay(t, f, hostPort, "/api/pay", findingARelated)
	p16AssertBoundToOwnExchange(t, f, run, rep, findingARelated, taskBID, decoyB, decoyIntent, hostPort, intentA)

	// B 任务 exchange / finding 全程不得出现在任何绑定里。
	var leaked int
	if err := pg.QueryRow(`SELECT count(*) FROM finding_traffic_bindings b
		JOIN traffic_evidence_snapshots s ON s.id=b.snapshot_id
		WHERE s.source_traffic_id IN ($1,$2)`, decoyB, decoyIntent).Scan(&leaked); err != nil {
		t.Fatal(err)
	}
	if leaked != 0 {
		t.Fatalf("诱饵 exchange 被证据绑定引用: n=%d", leaked)
	}
	if n := p16BindingCount(t, pg, findingB); n != 0 {
		t.Fatalf("B 任务 finding 被跨任务绑定: n=%d", n)
	}
}

func p16AssertBoundToOwnExchange(t *testing.T, f *mitmFixture, run *mitmRun, rep webfuzzReplay,
	wantFinding, foreignTask int64, decoyB, decoyIntent, hostPort string, wantIntent int64) {
	t.Helper()
	if rep.EvidenceBindingID <= 0 {
		t.Fatalf("同任务相关 finding 应正常挂证: %+v", rep)
	}
	var findingID int64
	var sourceTrafficID, snapURL string
	if err := f.s.m.pg.QueryRow(`SELECT b.finding_id, s.source_traffic_id, s.url
		FROM finding_traffic_bindings b JOIN traffic_evidence_snapshots s ON s.id=b.snapshot_id
		WHERE b.id=$1`, rep.EvidenceBindingID).Scan(&findingID, &sourceTrafficID, &snapURL); err != nil {
		t.Fatal(err)
	}
	if findingID != wantFinding {
		t.Fatalf("绑定的 finding 不匹配: got=%d want=%d", findingID, wantFinding)
	}
	if sourceTrafficID == decoyB || sourceTrafficID == decoyIntent {
		t.Fatalf("证据挂到了诱饵 exchange: %s", sourceTrafficID)
	}
	if !strings.Contains(snapURL, hostPort) {
		t.Fatalf("证据快照 URL 与本次 host 不符: %q", snapURL)
	}
	var ownerTask, ownerIntent int64
	if err := run.tr.DB().QueryRow(`SELECT egress_task_id, intent_id FROM exchanges WHERE id=?`, sourceTrafficID).
		Scan(&ownerTask, &ownerIntent); err != nil {
		t.Fatal(err)
	}
	if ownerTask != f.taskID || ownerTask == foreignTask || ownerIntent != wantIntent {
		t.Fatalf("证据 exchange 归属错误: task=%d intent=%d want task=%d intent=%d",
			ownerTask, ownerIntent, f.taskID, wantIntent)
	}
}

func p16FindingCount(t *testing.T, pg *db.DB, taskID int64) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM findings WHERE task_id=$1`, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func p16AllBindingsForTask(t *testing.T, pg *db.DB, taskID int64) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM finding_traffic_bindings WHERE finding_id IN
		(SELECT id FROM findings WHERE task_id=$1)`, taskID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
