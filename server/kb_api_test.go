package server

// I-03 测试（server 层）：X-KB-Token 最小面（无凭证 401 / 服务令牌可提交草稿、
// 不可审批 / 审批硬门槛通用性声明 / 通过后 quarantined 入库）、注入块（快照去重
// 语义：基线在策略摘要块，KB 块补增量）、意图终态 miss 记账连败退役、hit 记账
// 按 yields 引用回溯。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// kbTestEnv 起带数据目录的测试服务并返回 KB 服务令牌（loadKBToken 生成 0600 文件）。
func kbTestEnv(t *testing.T) (*Server, *db.DB, string, http.Handler) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	s.loadKBToken()
	if len(s.kbToken) == 0 {
		t.Fatal("KB 服务令牌应已生成落盘")
	}
	return s, pg, string(s.kbToken), s.Handler()
}

// kbActiveStrategy 建一条手动置 active 的策略（注入与查重夹具）。
func kbActiveStrategy(t *testing.T, pg *db.DB, name string) int64 {
	t.Helper()
	id, err := pg.CreateStrategy(&db.Strategy{Name: name, Summary: "kb 注入测试打法：" + name})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE strategies SET state='active' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestKBTokenFaceAndDraftApproval(t *testing.T) {
	s, pg, token, h := kbTestEnv(t)

	kbReq := func(method, path string, body any, useToken, useJWT bool) (int, map[string]any) {
		var reader *strings.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			reader = strings.NewReader(string(b))
		} else {
			reader = strings.NewReader("{}")
		}
		r := httptest.NewRequest(method, path, reader)
		if useToken {
			r.Header.Set("X-KB-Token", token)
		}
		if useJWT {
			tok, err := signJWT(s.jwtKey)
			if err != nil {
				t.Fatal(err)
			}
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	draftPayload := func(withApplies bool) map[string]any {
		p := map[string]any{
			"category": "kb-approval-test",
			"template": "这是一个足够长的打法模板正文，超过二十个字符的长度要求，用于审批门槛测试。",
		}
		if withApplies {
			p["applies_to"] = []string{"svc:http", "tech:nginx"}
		}
		return map[string]any{"kind": "strategy", "payload": p}
	}

	// ① 无凭证（worker/task token 同样不是 JWT 也不持 KB 令牌）⇒ 401。
	if code, _ := kbReq("POST", "/api/kb/drafts", draftPayload(true), false, false); code != 401 {
		t.Fatalf("无凭证提交草稿应 401: %d", code)
	}
	// ② 短模板拒（≥20 字门槛）。
	short := map[string]any{"payload": map[string]any{"template": "太短"}}
	if code, _ := kbReq("POST", "/api/kb/drafts", short, true, false); code != 400 {
		t.Fatalf("短模板应 400: %d", code)
	}
	// ③ 服务令牌可提交草稿（无 JWT）。
	code, out := kbReq("POST", "/api/kb/drafts", draftPayload(true), true, false)
	if code != 200 {
		t.Fatalf("X-KB-Token 提交草稿应 200: %d %v", code, out)
	}
	draftID := int64(out["id"].(float64))
	// ④ 服务令牌不可审批 ⇒ 403（仅人工 JWT）。
	code, _ = kbReq("POST", "/api/kb/drafts/1/approve", map[string]any{"actor": "bot"}, true, false)
	if code != 403 {
		t.Fatalf("服务令牌审批应 403: %d", code)
	}
	// ⑤ 审批硬门槛：无通用性声明（applies_to）不予通过（草稿留 draft 态）。
	code, out2 := kbReq("POST", "/api/kb/drafts", draftPayload(false), true, false)
	if code != 200 {
		t.Fatalf("无声明草稿提交应 200: %d %v", code, out2)
	}
	noAppliesID := int64(out2["id"].(float64))
	code, _ = kbReq("POST", "/api/kb/drafts/"+strconv.FormatInt(noAppliesID, 10)+"/approve",
		map[string]any{"actor": "alice"}, false, true)
	if code != 400 {
		t.Fatalf("无通用性声明审批应 400: %d", code)
	}
	// ⑥ 人工 JWT 审批带声明（applies_to）的草稿 ⇒ quarantined 入库（非 active），
	// 草稿推进 approved。
	code, out3 := kbReq("POST", "/api/kb/drafts/"+strconv.FormatInt(draftID, 10)+"/approve",
		map[string]any{"actor": "alice"}, false, true)
	if code != 200 || out3["strategy_state"] != db.StrategyQuarantined {
		t.Fatalf("带声明审批应 200 且 quarantined: %d %v", code, out3)
	}
	sid := int64(out3["strategy_id"].(float64))
	st, err := pg.GetStrategy(sid)
	if err != nil || st == nil || st.State != db.StrategyQuarantined {
		t.Fatalf("审批通过应 quarantined 入库: %+v (%v)", st, err)
	}
	var reviewedBy string
	if err := pg.QueryRow(`SELECT reviewed_by FROM kb_drafts WHERE id=$1`, draftID).Scan(&reviewedBy); err != nil {
		t.Fatal(err)
	}
	if reviewedBy != "ARTEX" {
		t.Fatalf("审批 reviewed_by = %q，期望 JWT 派生值 ARTEX（不采信自报 actor=alice）", reviewedBy)
	}
	// ⑦ 已审结草稿不可重复审批。
	code, _ = kbReq("POST", "/api/kb/drafts/"+strconv.FormatInt(draftID, 10)+"/approve",
		map[string]any{"actor": "alice"}, false, true)
	if code != 409 {
		t.Fatalf("重复审批应 409: %d", code)
	}
	// ⑧ 驳回路径。
	_, outR := kbReq("POST", "/api/kb/drafts", draftPayload(true), true, false)
	rejID := int64(outR["id"].(float64))
	code, _ = kbReq("POST", "/api/kb/drafts/"+strconv.FormatInt(rejID, 10)+"/reject",
		map[string]any{"actor": "alice"}, false, true)
	if code != 200 {
		t.Fatalf("驳回应 200: %d", code)
	}
	if dr, _ := pg.GetKBDraft(rejID); dr == nil || dr.State != db.KBDraftRejected {
		t.Fatalf("驳回后应为 rejected: %+v", dr)
	}
	if err := pg.QueryRow(`SELECT reviewed_by FROM kb_drafts WHERE id=$1`, rejID).Scan(&reviewedBy); err != nil {
		t.Fatal(err)
	}
	if reviewedBy != "ARTEX" {
		t.Fatalf("驳回 reviewed_by = %q，期望 JWT 派生值 ARTEX（不采信自报 actor=alice）", reviewedBy)
	}
	// ⑨ 查重检索：服务令牌可用，能命中刚入库的 quarantined 策略。
	code, outS := kbReq("GET", "/api/kb/search?q=kb-approval-test", nil, true, false)
	if code != 200 || outS["count"].(float64) < 1 {
		t.Fatalf("查重检索应命中: %d %v", code, outS)
	}
}

func TestKBContextBlockDedupAgainstSnapshot(t *testing.T) {
	_, pg := taskHallTestServer(t)
	task, err := pg.CreateTask("kb 注入夹具", "验证", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	e := &Engine{m: &Manager{pg: pg}}
	// 先把快照收据打成「已生成且为空」（空库时取快照），模拟任务先启、打法后审的
	// 真实时序：基线（策略摘要块）为空 ⇒ KB 块应补上后到的增量打法。
	if _, err := pg.EnsureTaskStrategySnapshot(task.ID); err != nil {
		t.Fatal(err)
	}
	sid := kbActiveStrategy(t, pg, "kb-inject-delta")
	block := e.kbContextBlock(task.ID)
	if block == "" {
		t.Fatal("快照为空且有 active 打法时应注入非空块")
	}
	if !strings.Contains(block, "strategy_id="+strconv.FormatInt(sid, 10)) {
		t.Fatalf("块应带 strategy_id 引用: %s", block)
	}
	if n := strings.Count(block, "strategy_id="); n > 3 {
		t.Fatalf("注入不应超过 3 条: %d", n)
	}
	// 打法已进快照基线（先建打法再取快照）⇒ KB 块跳过同 id（一次注入只出现一次）。
	task2, err := pg.CreateTask("kb 注入去重夹具", "验证", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task2.ID) })
	_ = kbActiveStrategy(t, pg, "kb-inject-baseline")
	if _, err := pg.EnsureTaskStrategySnapshot(task2.ID); err != nil {
		t.Fatal(err)
	}
	if got := e.kbContextBlock(task2.ID); got != "" {
		t.Fatalf("快照已含的打法不应重复注入: %s", got)
	}
}

// kbOutcomeFixture 建任务 + 挂了策略引用的意图（exploration_nodes.strategy_id；
// strategyID<=0 = 不挂引用，该列可空且带外键，0 不是合法值）。
func kbOutcomeFixture(t *testing.T, pg *db.DB, strategyID int64) (*db.Task, *db.ExplorationStore, int64) {
	t.Helper()
	task, err := pg.CreateTask("kb 记账夹具", "验证", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	store := pg.Exploration(task.ExplorationID)
	intentID, err := store.AddIntent(map[string]any{"summary": "Probe login endpoint with borrowed playbook"}, 0, nil, "kb-test")
	if err != nil {
		t.Fatal(err)
	}
	if strategyID > 0 {
		if _, err := pg.Exec(`UPDATE exploration_nodes SET strategy_id=$1 WHERE id=$2`, strategyID, intentID); err != nil {
			t.Fatal(err)
		}
	}
	return task, store, intentID
}

func TestKBOutcomeMissRetiresAfterFive(t *testing.T) {
	_, pg := taskHallTestServer(t)
	sid := kbActiveStrategy(t, pg, "kb-retire-streak")
	e := &Engine{m: &Manager{pg: pg}}
	// 5 个挂引用且无产出的意图终态 ⇒ 第 5 次触发自动退役。
	for i := 0; i < 5; i++ {
		task, store, intentID := kbOutcomeFixture(t, pg, sid)
		e.recordKBOutcome(&Task{ID: strconv.FormatInt(task.ID, 10), Store: store}, &db.Node{ID: intentID}, "done")
	}
	st, err := pg.GetStrategy(sid)
	if err != nil || st == nil {
		t.Fatalf("读策略失败: %v", err)
	}
	if st.State != db.StrategyRetired || !strings.Contains(st.RetiredReason, "kb:") {
		t.Fatalf("五连败应自动退役（retired + kb: 前缀）: state=%s reason=%s (%v)", st.State, st.RetiredReason, err)
	}
	if st.MissCount != 5 {
		t.Fatalf("miss_count 应为 5: %d", st.MissCount)
	}
	// 已退役后再 miss：明细照记，退役不再重复动（changed=false，无第二次 activity）。
	task, store, intentID := kbOutcomeFixture(t, pg, sid)
	e.recordKBOutcome(&Task{ID: strconv.FormatInt(task.ID, 10), Store: store}, &db.Node{ID: intentID}, "blocked")
	if st, _ = pg.GetStrategy(sid); st.MissCount != 6 {
		t.Fatalf("退役后 miss 明细照记: %d", st.MissCount)
	}
	// pinned 策略受唯一证人保护：五连败也不自动退役。
	pid := kbActiveStrategy(t, pg, "kb-retire-pinned")
	if _, err := pg.Exec(`UPDATE strategies SET pinned=true WHERE id=$1`, pid); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		task, store, intentID := kbOutcomeFixture(t, pg, pid)
		e.recordKBOutcome(&Task{ID: strconv.FormatInt(task.ID, 10), Store: store}, &db.Node{ID: intentID}, "done")
	}
	if st, _ = pg.GetStrategy(pid); st.State != db.StrategyActive {
		t.Fatalf("pinned 策略连败不得自动退役: %s", st.State)
	}
}

func TestKBOutcomeWithFindingIsNotAMissAndHitLedgers(t *testing.T) {
	_, pg := taskHallTestServer(t)
	sid := kbActiveStrategy(t, pg, "kb-hit-ref")
	task, store, intentID := kbOutcomeFixture(t, pg, sid)
	e := &Engine{m: &Manager{pg: pg}}
	// 意图沿 yields 产出 finding ⇒ 终态不是 miss（兑现，hit 在确认时记账）。
	nodeID, err := store.AddNode("finding", map[string]any{"vulnclass": "RCE"}, 0, "confirmed", "kb-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Link(intentID, "yields", nodeID); err != nil {
		t.Fatal(err)
	}
	fid, err := pg.AddFinding(task.ID, nodeID, "RCE", "命中", "high", "kb hit 夹具", "evidence", "kb-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	e.recordKBOutcome(&Task{ID: strconv.FormatInt(task.ID, 10), Store: store}, &db.Node{ID: intentID}, "done")
	if st, _ := pg.GetStrategy(sid); st.MissCount != 0 {
		t.Fatalf("有产出的意图不得记 miss: %d", st.MissCount)
	}
	// hit 记账：确认路径按引用回溯（intent.strategy_id）⇒ hit_count+1 + 明细行。
	kbHitForFinding(pg, task.ID, fid)
	st, _ := pg.GetStrategy(sid)
	if st.HitCount != 1 || st.UsageCount != 1 || st.RunUtility != 1 {
		t.Fatalf("hit 记账不一致: hit=%d usage=%d utility=%f", st.HitCount, st.UsageCount, st.RunUtility)
	}
	var findingRef int64
	if err := pg.QueryRow(`SELECT finding_id FROM kb_ledger WHERE strategy_id=$1 AND outcome='hit'`, sid).Scan(&findingRef); err != nil || findingRef != fid {
		t.Fatalf("hit 明细应关联 finding %d: %d (%v)", fid, findingRef, err)
	}
	// 无引用的意图不在记账面内：不 miss、不 panic。
	task2, store2, plainIntent := kbOutcomeFixture(t, pg, 0)
	e.recordKBOutcome(&Task{ID: strconv.FormatInt(task2.ID, 10), Store: store2}, &db.Node{ID: plainIntent}, "exhausted")
	// 共库断言按本用例的策略过滤（包内共享派生库，全表计数会撞其他用例的行）。
	var hitRows, missRows int
	_ = pg.QueryRow(`SELECT count(*) FROM kb_ledger WHERE strategy_id=$1 AND outcome='hit'`, sid).Scan(&hitRows)
	_ = pg.QueryRow(`SELECT count(*) FROM kb_ledger WHERE strategy_id=$1 AND outcome='miss'`, sid).Scan(&missRows)
	if hitRows != 1 || missRows != 0 {
		t.Fatalf("无引用意图不得产生记账（hit=1 miss=0）: hit=%d miss=%d", hitRows, missRows)
	}
}
