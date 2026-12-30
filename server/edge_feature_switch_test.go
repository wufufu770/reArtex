package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// 卡1 + 卡2/P1-20：edge_run（agent 工具面）与 pianfeng（服务端自动切入）双开关
// AND 语义；任一 false 即拒 toolEdgeRun / toolEdgeActivate，且失败发生在门槛/额度之前。
func TestCard2EdgeAutoEntryFeatureSwitchesAND(t *testing.T) {
	resetFeatureSwitchesForTest(t)
	s, pg := taskHallTestServer(t)
	edgeP0SetGuardedTier(t, pg)
	task := drainTestTask(t, s, "卡1/2 功能开关自动切入")
	tidNum := taskIDNum(t, task.ID)
	tidStr := strconv.FormatInt(tidNum, 10)
	edgeP0SeedNoProgress(t, pg, task)
	budget := int64(10000)
	if err := pg.SetTokenBudget(db.TokenBudget{
		Scope: db.BudgetScopeTask, TaskID: tidStr, Period: db.BudgetPeriodPerTask,
		TokenLimit: &budget, WarnRatio: 0.8,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTokenBudget(db.BudgetScopeTask, tidStr, db.BudgetPeriodPerTask) })
	_, _ = pg.Exec(`DELETE FROM scheduler_state WHERE key=$1`, "edge_auto_entry:"+tidStr)

	runCtx := agent.WithAgentKey(agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: tidNum}), "edge")
	activateCtx := agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: tidNum})
	callBoth := func() (string, string, bool, bool) {
		t.Helper()
		b, _ := json.Marshal(map[string]any{"goal": "卡2 开关拒绝", "description": "卡2 开关拒绝"})
		rr, err := s.toolEdgeRun().Call(runCtx, b, nil)
		if err != nil {
			t.Fatal(err)
		}
		ba, _ := json.Marshal(map[string]any{"task_id": tidNum})
		ra, err := s.toolEdgeActivate().Call(activateCtx, ba, nil)
		if err != nil {
			t.Fatal(err)
		}
		return rr.Flatten(), ra.Flatten(), !rr.IsError, !ra.IsError
	}

	setExpansionFeatureSwitchForTest(t, "edge_run", "false")
	setExpansionFeatureSwitchForTest(t, "pianfeng", "true")
	outRun, outActivate, okRun, okActivate := callBoth()
	if okRun || okActivate || !strings.Contains(outRun, "feature_disabled") || !strings.Contains(outActivate, "feature_disabled") {
		t.Fatalf("edge_run=false 必须拒绝两个 agent 工具: run=%v/%s activate=%v/%s", okRun, outRun, okActivate, outActivate)
	}

	setExpansionFeatureSwitchForTest(t, "edge_run", "true")
	setExpansionFeatureSwitchForTest(t, "pianfeng", "false")
	outRun, outActivate, okRun, okActivate = callBoth()
	if okRun || okActivate || !strings.Contains(outRun, "feature_disabled") || !strings.Contains(outActivate, "feature_disabled") {
		t.Fatalf("pianfeng=false 必须拒绝两个 agent 工具: run=%v/%s activate=%v/%s", okRun, outRun, okActivate, outActivate)
	}

	// 双开关均为 true 时回归既有门槛放行路径（证明确实接到了真实读取面）。
	setExpansionFeatureSwitchForTest(t, "pianfeng", "true")
	_, outActivate, _, okActivate = callBoth()
	if !okActivate {
		t.Fatalf("双开关为 true 且强门槛满足时 toolEdgeActivate 应放行: %s", outActivate)
	}
}

// 卡2/P1-20：人工 operator POST /api/edge/run 不经 checkEdgeAutoEntry，双开关 false 不受影响。
func TestCard2OperatorEdgeRunUnaffectedByFeatureSwitch(t *testing.T) {
	resetFeatureSwitchesForTest(t)
	s, pg := taskHallTestServer(t)
	cid := arch33HTTPScopeCompany(t, pg)
	setExpansionFeatureSwitchForTest(t, "edge_run", "false")
	setExpansionFeatureSwitchForTest(t, "pianfeng", "false")
	mux := http.NewServeMux()
	s.registerEdgeRunRoutes(mux)
	h := cors(s.requireAuth(mux))
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(map[string]any{"goal": "卡2 人工手动切入", "description": "operator 面不受 agent 开关影响", "company_ids": []int64{cid}})
	r := httptest.NewRequest(http.MethodPost, "/api/edge/run", bytes.NewReader(b))
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("operator POST /api/edge/run 不应被功能开关拒绝: %d %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if id, _ := out["task_id"].(float64); id > 0 {
		t.Cleanup(func() { _, _ = s.m.DeleteTask(strconv.FormatInt(int64(id), 10), DeleteTaskOptions{}) })
	}
}
