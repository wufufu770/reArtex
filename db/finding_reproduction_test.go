package db

// REPRO-SCHEMA-1：reproduction 有界校验与存量库兼容。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestValidateReproductionBoundsAndUnknownFields(t *testing.T) {
	if got, err := ValidateReproduction(nil); err != nil || got != nil {
		t.Fatalf("缺省应返回 nil: %q %v", got, err)
	}
	if got, err := ValidateReproduction(json.RawMessage(`{}`)); err != nil || len(got) == 0 {
		t.Fatalf("空对象应合法: %q %v", got, err)
	}
	valid := `{"entry_point":"https://target/login","prerequisites":["普通用户账号"],"steps":[{"request":"GET /api/order/42 HTTP/1.1\r\nHost: target\r\n\r\n","response":"HTTP/1.1 200 OK\r\n\r\n{}","expected":"返回他人订单","proves":"越权读取"}],"provenance":"worker"}`
	if _, err := ValidateReproduction(json.RawMessage(valid)); err != nil {
		t.Fatalf("合法配方应通过: %v", err)
	}
	cases := []struct {
		name string
		raw  string
	}{
		{"非法 JSON", `{bad`},
		{"未知字段", `{"steps":[],"bogus":1}`},
		{"错误类型", `{"steps":"not-array"}`},
		{"超长 request", `{"steps":[{"request":"` + strings.Repeat("a", MaxReproRequestBytes+1) + `"}]}`},
	}
	for _, tc := range cases {
		if _, err := ValidateReproduction(json.RawMessage(tc.raw)); !errors.Is(err, ErrReproductionInvalid) {
			t.Fatalf("%s 应返回 ErrReproductionInvalid: %v", tc.name, err)
		}
	}
	tooMany := Reproduction{Steps: make([]ReproStep, MaxReproSteps+1)}
	raw, _ := json.Marshal(tooMany)
	if _, err := ValidateReproduction(raw); !errors.Is(err, ErrReproductionInvalid) {
		t.Fatalf("超过步骤上限应拒绝: %v", err)
	}
}

func TestEnsureFindingReproductionSchemaIdempotent(t *testing.T) {
	d, _, _ := testSetup(t)
	if err := d.EnsureFindingReproductionSchema(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := d.EnsureFindingReproductionSchema(); err != nil {
			t.Fatal(err)
		}
	}
	var fid int64
	if err := d.QueryRow(`INSERT INTO findings (vulnclass, severity, summary, evidence) VALUES ('越权','high','s','e') RETURNING id`).Scan(&fid); err != nil {
		t.Fatal(err)
	}
	var repro []byte
	if err := d.QueryRow(`SELECT reproduction FROM findings WHERE id=$1`, fid).Scan(&repro); err != nil {
		t.Fatal(err)
	}
	if len(repro) != 0 {
		t.Fatalf("存量行 reproduction 应为空: %q", repro)
	}
	if err := d.SetFindingReproduction(fid, json.RawMessage(`{"steps":[]}`)); err != nil {
		t.Fatal(err)
	}
	f, err := d.GetFinding(fid)
	if err != nil || f == nil {
		t.Fatalf("详情读回失败: %+v %v", f, err)
	}
	var got Reproduction
	if err := json.Unmarshal(f.Reproduction, &got); err != nil || len(got.Steps) != 0 {
		t.Fatalf("详情应读回 reproduction: %q %v", f.Reproduction, err)
	}
}

// REPRO-VERIFY-1：三态只读标注，相同输入必须给出逐字相同的结论。
func TestCheckReproBindingConsistencyThreeStates(t *testing.T) {
	repro := json.RawMessage(`{"steps":[
		{"request":"GET /api/order/42?detail=1 HTTP/1.1\r\nHost: target\r\n\r\n"},
		{"request":"POST /api/login HTTP/1.1\r\nHost: target\r\n\r\n"},
		{"request":"curl -X GET https://target/api/order/42"}
	]}`)
	bindings := []FindingTrafficBinding{
		{ID: 11, Snapshot: TrafficEvidenceSnapshot{Method: "GET", URL: "https://target/api/order/99?detail=1", ReqHead: "GET /api/order/99?detail=1 HTTP/1.1\nHost: target\n"}},
		{ID: 12, Snapshot: TrafficEvidenceSnapshot{Method: "POST", URL: "https://target/api/login", ReqHead: "POST /api/login HTTP/1.1\nHost: target\n"}},
	}
	checks := CheckReproBindingConsistency(repro, bindings)
	if len(checks) != 5 {
		t.Fatalf("期望 2 个 HTTP 步骤 × 2 绑定 + 1 个非 HTTP 步骤 = 5 条，得到 %+v", checks)
	}
	want := []struct {
		step int
		bid  int64
		code string
	}{
		{0, 11, ReproBindingMatched},  // 路径变体段 42/99 归一化为 {var}，query 相同
		{0, 12, ReproBindingMismatch}, // method 与路径均不同
		{1, 11, ReproBindingMismatch},
		{1, 12, ReproBindingMatched},
		{2, 0, ReproBindingNA}, // 非 HTTP 步骤
	}
	for i, w := range want {
		c := checks[i]
		if c.StepIndex != w.step || c.BindingID != w.bid || c.Code != w.code || c.Reason == "" {
			t.Fatalf("第 %d 条标注不符: got %+v want %+v", i, c, w)
		}
	}
	again := CheckReproBindingConsistency(repro, bindings)
	a, _ := json.Marshal(checks)
	b, _ := json.Marshal(again)
	if string(a) != string(b) {
		t.Fatal("标注不确定")
	}
	// 无绑定：所有步骤均 na。
	none := CheckReproBindingConsistency(repro, nil)
	if len(none) != 3 {
		t.Fatalf("无绑定时应逐步骤给 na: %+v", none)
	}
	for _, c := range none {
		if c.Code != ReproBindingNA || c.BindingID != 0 {
			t.Fatalf("无绑定应给 na: %+v", c)
		}
	}
	// query 差异必须判 mismatch；ReqHead 缺失时由 Method/URL 兜底。
	q := CheckReproBindingConsistency(json.RawMessage(`{"steps":[{"request":"GET /a?x=1 HTTP/1.1"}]}`),
		[]FindingTrafficBinding{{ID: 7, Snapshot: TrafficEvidenceSnapshot{Method: "GET", URL: "https://target/a?x=2"}}})
	if len(q) != 1 || q[0].Code != ReproBindingMismatch || !strings.Contains(q[0].Reason, "query") {
		t.Fatalf("query 差异应 mismatch: %+v", q)
	}
	// 非法/缺省 reproduction 不产生任何标注。
	if got := CheckReproBindingConsistency(nil, bindings); len(got) != 0 {
		t.Fatalf("缺省 reproduction 应返回空数组: %+v", got)
	}
}

// REPRO-TOOL-1：reproduction 与 finding 同事务落库，门/去重拒绝零落库，
// 且不改变任何分级、状态或证据态。
func TestRecordFindingTxReproductionAtomic(t *testing.T) {
	d, _, _ := testSetup(t)
	defer d.Close()
	task, err := d.CreateTask("repro atomic "+t.Name(), "local", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.DeleteFindingsByTask(task.ID); d.DeleteTask(task.ID) })
	ctx := context.Background()
	base := RecordFindingInput{
		TaskID: task.ID, ExplorationID: task.ExplorationID, Worker: "test",
		VulnClass: "TEST", Name: "Repro fixture", Severity: "high",
		Summary: "repro summary", Evidence: "GET /api/order/42 200 owner=user_a",
		RootCauseKey: "rc_repro_atomic_fixture",
	}
	repro := json.RawMessage(`{"entry_point":"https://target/login","steps":[{"request":"GET /api/order/42 HTTP/1.1\r\nHost: target\r\n\r\n","response":"HTTP/1.1 200 OK\r\n\r\n{}","expected":"他人订单","proves":"越权"}]}`)
	var plain, withRepro *RecordedFinding
	if err := d.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		var e error
		plain, e = d.RecordFindingTx(ctx, tx, base, nil)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	in := base
	in.RootCauseKey = "rc_repro_atomic_fixture_2"
	in.Reproduction = repro
	if err := d.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		var e error
		withRepro, e = d.RecordFindingTx(ctx, tx, in, nil)
		return e
	}); err != nil {
		t.Fatal(err)
	}
	if withRepro.ImpactLevel != plain.ImpactLevel || withRepro.EvidenceLevel != plain.EvidenceLevel ||
		withRepro.EvidenceLevelRequested != plain.EvidenceLevelRequested ||
		withRepro.EvidenceInsufficient != plain.EvidenceInsufficient {
		t.Fatalf("reproduction 改变了分级: plain=%+v withRepro=%+v", plain, withRepro)
	}
	f, err := d.GetFinding(withRepro.FindingID)
	if err != nil || f == nil {
		t.Fatalf("详情回读失败: %+v %v", f, err)
	}
	if f.Status != "pending" || f.EvidenceStatus != "na" {
		t.Fatalf("reproduction 不应改变验证态/证据态: %+v", f)
	}
	var got Reproduction
	if err := json.Unmarshal(f.Reproduction, &got); err != nil || len(got.Steps) != 1 || got.Steps[0].Request != "GET /api/order/42 HTTP/1.1\r\nHost: target\r\n\r\n" {
		t.Fatalf("reproduction 未按规范化落库: %q %v", f.Reproduction, err)
	}
	// 去重拒绝 + 合法 reproduction：整单回滚，不新增 finding，也不覆盖旧 reproduction。
	var dup *FindingDedupConflictError
	err = d.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		_, e := d.RecordFindingTx(ctx, tx, in, nil)
		return e
	})
	if !errors.As(err, &dup) {
		t.Fatalf("期望去重拒绝: %v", err)
	}
	// 不合规 reproduction：DEDUP-1 之后校验，整单拒绝，零落库。
	bad := in
	bad.RootCauseKey = "rc_repro_atomic_invalid"
	bad.Reproduction = json.RawMessage(`{"steps":[],"bogus":1}`)
	err = d.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		_, e := d.RecordFindingTx(ctx, tx, bad, nil)
		return e
	})
	if !errors.Is(err, ErrReproductionInvalid) {
		t.Fatalf("非法 reproduction 应拒绝: %v", err)
	}
	var count int
	if err := d.QueryRow(`SELECT count(*) FROM findings WHERE task_id=$1`, task.ID).Scan(&count); err != nil || count != 2 {
		t.Fatalf("拒绝路径不得留半截记录: count=%d err=%v", count, err)
	}
}
