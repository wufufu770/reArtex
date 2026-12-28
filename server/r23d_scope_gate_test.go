package server

// S3-23D / P2：三层范围闸第 1 层把整批 inputs 的 domains/ips 拼成一份列表
// 只调一次 EvaluateAssetGate，导致命中 allow 的候选把未命中 allow（或命中 block）
// 的候选一起夹带放行。本文件用真实 HTTP handler 钉住「整批 400、零落库」。
import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// r23dSubmitScopeBatch 走 POST /api/tasks/{id}/assets 的 scope 分支提交一批范围。
func r23dSubmitScopeBatch(t *testing.T, s *Server, taskID int64, inputs []db.ScopeInput) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"scope": inputs})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/tasks/1/assets", bytes.NewReader(body))
	req.SetPathValue("id", i64s(taskID))
	rec := httptest.NewRecorder()
	s.attachTaskAssets(rec, req)
	return rec
}

// TestR23DScopeGateLayer1AllowCannotSmuggleUnlistedCandidate 钉住任务级
// allow 规则存在时，一条命中 allow 的候选不得夹带一条不在 allow 内的候选。
func TestR23DScopeGateLayer1AllowCannotSmuggleUnlistedCandidate(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "r23d allow smuggle")
	tag := fmt.Sprint(time.Now().UnixNano())
	allowed := fmt.Sprintf("allowed-r23d-%s.org", tag)
	unlisted := fmt.Sprintf("unlisted-r23d-%s.net", tag)

	if _, err := as.CreateTaskInterceptRule(taskID, "allow", "exact_domain", allowed, "仅允许", true); err != nil {
		t.Fatalf("create allow rule: %v", err)
	}
	_, allowRules, err := as.TaskInterceptRulesSplit(taskID)
	if err != nil || len(allowRules) == 0 {
		t.Fatalf("task intercept rules: %v (len=%d)", err, len(allowRules))
	}
	// 逐条判定前置条件：allowed 过、unlisted 不过；聚合判定会把整批放行（缺陷本身）。
	if d := db.EvaluateAssetGate(nil, allowRules, []string{allowed}, nil, nil); !d.Allowed {
		t.Fatalf("前置条件不成立：allow 候选应放行: %+v", d)
	}
	decision := db.EvaluateAssetGate(nil, allowRules, []string{unlisted}, nil, nil)
	if decision.Allowed || !strings.Contains(decision.Reason, "不在任务允许") {
		t.Fatalf("前置条件不成立：未列白名单候选应被拒: %+v", decision)
	}
	if d := db.EvaluateAssetGate(nil, allowRules, []string{allowed, unlisted}, nil, nil); !d.Allowed {
		t.Fatalf("前置条件不成立：合并候选应复现聚合放行缺陷: %+v", d)
	}

	for _, tc := range []struct {
		name   string
		inputs []db.ScopeInput
	}{
		{"allow 在前 + 越权在后", []db.ScopeInput{
			{Kind: "domain", Value: allowed},
			{Kind: "domain", Value: unlisted},
		}},
		{"越权在前 + allow 在后", []db.ScopeInput{
			{Kind: "domain", Value: unlisted},
			{Kind: "domain", Value: allowed},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := r23dSubmitScopeBatch(t, s, taskID, tc.inputs)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("混装批次必须整批 400，实际 %d：%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), decision.Reason) {
				t.Fatalf("拒绝理由与工具面不一致：\n工具面: %s\nHTTP  : %s", decision.Reason, rec.Body.String())
			}
			if rows := guardScopeRows(t, m, taskID); len(rows) != 0 {
				t.Fatalf("被拒批次落库了 %d 行范围", len(rows))
			}
		})
	}

	// 负向对照：只有 allow 候选时仍可正常登记，且不吃 agent 扩权预算。
	rec := r23dSubmitScopeBatch(t, s, taskID, []db.ScopeInput{{Kind: "domain", Value: allowed}})
	if rec.Code != http.StatusOK {
		t.Fatalf("单独 allow 候选应放行，实际 %d：%s", rec.Code, rec.Body.String())
	}
	if rows := guardScopeRows(t, m, taskID); len(rows) != 1 {
		t.Fatalf("allow 候选应落 1 行范围，实际 %d", len(rows))
	}
}

// TestR23DScopeGateLayer1BlockCandidateWithAllowCandidate 钉住显式 block
// 候选与 allow 候选同批提交时必须整批 400、零落库，且拒绝理由逐字一致。
func TestR23DScopeGateLayer1BlockCandidateWithAllowCandidate(t *testing.T) {
	m := guardTestManager(t)
	as := m.pg.Assets()
	s := &Server{m: m}
	taskID := guardTestTask(t, m, "r23d block with allow")
	tag := fmt.Sprint(time.Now().UnixNano())
	allowed := fmt.Sprintf("allowed-r23d-%s.org", tag)
	blocked := fmt.Sprintf("blocked-r23d-%s.example.com", tag)

	if _, err := m.pg.CreateAssetInterceptRule("exact_domain", blocked, "禁测混装域", true); err != nil {
		t.Fatalf("create block rule: %v", err)
	}
	if _, err := as.CreateTaskInterceptRule(taskID, "allow", "exact_domain", allowed, "仅允许", true); err != nil {
		t.Fatalf("create allow rule: %v", err)
	}
	blockRules, err := as.ListAssetInterceptRules()
	if err != nil {
		t.Fatalf("list block rules: %v", err)
	}
	_, allowRules, err := as.TaskInterceptRulesSplit(taskID)
	if err != nil {
		t.Fatalf("split task rules: %v", err)
	}
	decision := db.EvaluateAssetGate(blockRules, allowRules, []string{blocked}, nil, nil)
	if decision.Allowed || !strings.Contains(decision.Reason, "禁测混装域") {
		t.Fatalf("前置条件不成立：block 候选应命中拦截规则: %+v", decision)
	}

	for _, tc := range []struct {
		name   string
		inputs []db.ScopeInput
	}{
		{"allow + block", []db.ScopeInput{
			{Kind: "domain", Value: allowed},
			{Kind: "domain", Value: blocked},
		}},
		{"block + allow", []db.ScopeInput{
			{Kind: "domain", Value: blocked},
			{Kind: "domain", Value: allowed},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := r23dSubmitScopeBatch(t, s, taskID, tc.inputs)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("混装批次必须整批 400，实际 %d：%s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), decision.Reason) {
				t.Fatalf("拒绝理由与工具面不一致：\n工具面: %s\nHTTP  : %s", decision.Reason, rec.Body.String())
			}
			if rows := guardScopeRows(t, m, taskID); len(rows) != 0 {
				t.Fatalf("被拒批次落库了 %d 行范围", len(rows))
			}
		})
	}
}
