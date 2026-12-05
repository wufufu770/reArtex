package server

// I-05（0.15.215）Amber 语义对齐测试：写失败可观测不阻塞（折中语义——开关开时
// 记审计链+调用方拿到 error；开关关零行为）、generalize 的 Veto 输入位装配、
// L3 doctrine 永不自动晋升的显式分支。

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// amberTestHygiene 撤掉本用例留给包级全局的两类污染（同包共享派生库 + agent
// 包全局，都跨用例存活）：
//  1. server.New 会把 agent.ToolAugment / agent.ToolResolve 装成包级全局（闭包
//     持有本用例的 pg）——cleanup 关库后它们变成「指向已关连接池的悬垂全局」，
//     后续用例（如 assembly_test 的 AugmentTools 断言）会踩到降级路径。用完置
//     nil，恢复「首个服务用例之前」的全局态。
//  2. settings 是共享库里的持久行——amber_enabled=true 不还原会污染
//     selfevolve 等对默认态敏感的用例。
func amberTestHygiene(t *testing.T, pg *db.DB) {
	t.Cleanup(func() {
		agent.ToolAugment = nil
		agent.ToolResolve = nil
		_ = pg.SetBool("amber_enabled", false)
		_ = pg.SetSetting("amber_base_url", "")
	})
}

// amberFake quarantine/items 假服务：隔离区按 items 参数返回。
func amberFake(t *testing.T, items []map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/memory/quarantine":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case "/api/memory/items":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []map[string]any{}})
		default:
			w.WriteHeader(404)
		}
	}))
}

// TestAmberWriteFailureObservable 折中写语义：开关开 + 服务不可用 ⇒ 调用方拿到
// error + audit_events 落 write_failed 行（哈希链）；开关关 ⇒ 纯 error、零审计
// （零行为变化）。敏感面拒绝同样可观测。
func TestAmberWriteFailureObservable(t *testing.T) {
	s, pg := taskHallTestServer(t)
	amberTestHygiene(t, pg)
	if err := pg.SetBool("amber_enabled", true); err != nil {
		t.Fatal(err)
	}
	// 指向一个必然拒绝的端口（连接失败路径）。
	if err := pg.SetSetting("amber_base_url", "http://127.0.0.1:1"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AMBER_WORKER_TOKEN", "wk-token")

	var before int
	_ = pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='amber_write'`).Scan(&before)

	if _, err := s.amberWrite("reartex:specialize:t-1", "经验正文", "task-1"); err == nil {
		t.Fatal("服务不可用应返回 error（可观测）")
	}
	var after int
	_ = pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='amber_write' AND action='write_failed'`).Scan(&after)
	if after != before+1 {
		t.Fatalf("写失败应落审计链: before=%d after=%d", before, after)
	}

	// 敏感面拒绝：同样 error + 审计可观测。
	if _, err := s.amberWrite("reartex:specialize:t-1", "密码是 password=SuperSecret123", "task-1"); err == nil {
		t.Fatal("敏感面拒绝应返回 error")
	}
	var afterSensitive int
	_ = pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='amber_write' AND action='write_failed'`).Scan(&afterSensitive)
	if afterSensitive != after+1 {
		t.Fatalf("敏感面拒绝应落审计链: %d -> %d", after, afterSensitive)
	}

	// 开关关：纯 error、审计零新增（零行为变化纪律）。
	if err := pg.SetBool("amber_enabled", false); err != nil {
		t.Fatal(err)
	}
	var mid int
	_ = pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='amber_write'`).Scan(&mid)
	if _, err := s.amberWrite("reartex:specialize:t-1", "正文", "task-1"); err == nil {
		t.Fatal("开关关也应返回 error（未启用）")
	}
	var final int
	_ = pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='amber_write'`).Scan(&final)
	if final != mid {
		t.Fatalf("开关关不得产生审计行: %d -> %d", mid, final)
	}
}

// TestAmberCuratorDoctrineAndVetoSlot L3 doctrine 永不自动晋升 + generalize 的
// Veto 输入位装配（位空=代理判定；位装上=recompute_verified 直通晋升）。
func TestAmberCuratorDoctrineAndVetoSlot(t *testing.T) {
	s, pg := taskHallTestServer(t)
	amberTestHygiene(t, pg)
	if err := pg.SetBool("amber_enabled", true); err != nil {
		t.Fatal(err)
	}
	items := []map[string]any{
		{"item_id": "it-doc", "scope": "doctrine:l3-ethics"},
		{"item_id": "it-redoc", "scope": "reartex:doctrine:core"},
		{"item_id": "it-spec", "scope": "reartex:specialize:task-9"},
		{"item_id": "it-gen", "scope": "reartex:generalize:web"},
	}
	fake := amberFake(t, items)
	defer fake.Close()
	if err := pg.SetSetting("amber_base_url", fake.URL); err != nil {
		t.Fatal(err)
	}
	// 水位拨回 2 小时前（绕过 1 小时间隔闸）。
	if err := pg.SetSchedState(schedKeyAmberCurator, strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}

	s.AmberCuratorObserve()
	raw, err := pg.GetSchedState(schedKeyAmberCurator + "_observation")
	if err != nil || raw == "" {
		t.Fatalf("观察结果应落库: %v", err)
	}
	var obs struct {
		ProposePromote []string `json:"propose_promote"`
		ProposeReview  []string `json:"propose_review"`
		VetoInput      string   `json:"veto_input"`
		Mode           string   `json:"mode"`
	}
	if err := json.Unmarshal([]byte(raw), &obs); err != nil {
		t.Fatal(err)
	}
	// ⓪ 缺省形态（I-06 已装配，0.15.216）：Veto 输入位=wired；库中无
	// promo:<scope> 评估记录 ⇒ verified=false，generalize 维持人工——
	// 位接线本身不构成放行，放行只来自真实的 veto_runs 记录。
	joined := strings.Join(obs.ProposePromote, ",")
	if !strings.Contains(joined, "it-spec") || strings.Contains(joined, "it-doc") ||
		strings.Contains(joined, "it-redoc") || strings.Contains(joined, "it-gen") {
		t.Fatalf("缺省判定不对: promote=%v review=%v", obs.ProposePromote, obs.ProposeReview)
	}
	if obs.VetoInput != "wired" || obs.Mode != "observe" {
		t.Fatalf("缺省观察元数据不对: veto=%s mode=%s", obs.VetoInput, obs.Mode)
	}

	// ① 位空退化（显式置 nil 模拟 I-06 未装配形态）：判定退化为 active≥2 代理，
	// veto_input=slot_pending_i06（位面语义的回归锚）。
	origVetoFn := amberVetoVerifiedFn
	t.Cleanup(func() { amberVetoVerifiedFn = origVetoFn })
	amberVetoVerifiedFn = nil
	if err := pg.SetSchedState(schedKeyAmberCurator, strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	s.AmberCuratorObserve()
	raw, _ = pg.GetSchedState(schedKeyAmberCurator + "_observation")
	if err := json.Unmarshal([]byte(raw), &obs); err != nil {
		t.Fatal(err)
	}
	if obs.VetoInput != "slot_pending_i06" {
		t.Fatalf("位空时 veto_input 应为 slot_pending_i06: %s", obs.VetoInput)
	}
	if strings.Contains(strings.Join(obs.ProposePromote, ","), "it-gen") {
		t.Fatalf("位空且 active=0 时 generalize 不得晋升: promote=%v", obs.ProposePromote)
	}
	for _, want := range []string{"it-doc", "it-redoc", "it-gen"} {
		if !strings.Contains(strings.Join(obs.ProposeReview, ","), want) {
			t.Fatalf("%s 应进人工审阅: review=%v", want, obs.ProposeReview)
		}
	}

	// ② Veto 位装上（fake=真实通过形态）：recompute_verified=true ⇒ generalize
	// 直通晋升；doctrine 仍不自动晋升（规则分支优先级高于 Veto 输入）。
	amberVetoVerifiedFn = func(pg *db.DB, scope string) bool {
		return strings.Contains(scope, "generalize")
	}
	if err := pg.SetSchedState(schedKeyAmberCurator, strconv.FormatInt(time.Now().Add(-2*time.Hour).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	s.AmberCuratorObserve()
	raw, _ = pg.GetSchedState(schedKeyAmberCurator + "_observation")
	if err := json.Unmarshal([]byte(raw), &obs); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(obs.ProposePromote, ","), "it-gen") {
		t.Fatalf("Veto verified 应让 generalize 直通晋升: promote=%v", obs.ProposePromote)
	}
	if strings.Contains(strings.Join(obs.ProposePromote, ","), "it-doc") ||
		strings.Contains(strings.Join(obs.ProposePromote, ","), "it-redoc") {
		t.Fatalf("doctrine 仍不得自动晋升: promote=%v", obs.ProposePromote)
	}
	if obs.VetoInput != "wired" {
		t.Fatalf("veto_input 应为 wired: %s", obs.VetoInput)
	}
}
