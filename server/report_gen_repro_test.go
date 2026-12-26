package server

// RC-1 定向回归：报告生成的 finding_ids 严格子集校验、confirmed_only 过滤、
// 未传新参数时与旧版逐字节等价（含 locale/format 仅接收不落库）。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestReportGenFilterFindings(t *testing.T) {
	rows := []reportFindingRow{
		{id: 1, sev: "critical", status: "confirmed", summary: "已确认注入"},
		{id: 2, sev: "high", status: "pending", summary: "待处理越权"},
		{id: 3, sev: "low", status: "confirmed", summary: "已确认信息泄露"},
		{id: 4, sev: "medium", status: "false_positive", summary: "误报"},
	}

	// 未传新参数 → 原样返回（与旧版输出逐字节等价）。
	got, err := filterReportFindings(rows, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(rows) || got[0].id != 1 || got[3].id != 4 {
		t.Fatalf("未传参数应保留全集与顺序，实际 %+v", got)
	}

	// confirmed_only → 仅已确认，保持顺序。
	got, err = filterReportFindings(rows, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].id != 1 || got[1].id != 3 {
		t.Fatalf("confirmed_only 应只留 #1 #3，实际 %+v", got)
	}

	// 严格子集（乱序/重复入参）→ 按原顺序输出所选集合。
	got, err = filterReportFindings(rows, []int64{3, 1, 3}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].id != 1 || got[1].id != 3 {
		t.Fatalf("finding_ids 子集应留 #1 #3，实际 %+v", got)
	}

	// finding_ids + confirmed_only 组合：先校验整组归属再按状态过滤。
	got, err = filterReportFindings(rows, []int64{1, 2, 3}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].id != 1 || got[1].id != 3 {
		t.Fatalf("组合过滤应留 #1 #3，实际 %+v", got)
	}

	// 跨任务/不存在 ID 一律拒绝（即使同时开了 confirmed_only 也不静默忽略）。
	for _, ids := range [][]int64{{99}, {1, 99}, {0}, {-1}} {
		if _, err := filterReportFindings(rows, ids, true); err == nil {
			t.Fatalf("finding_ids=%v 应报不属于当前任务", ids)
		} else if !strings.Contains(err.Error(), "不属于当前任务") {
			t.Fatalf("错误信息应指明归属，实际 %v", err)
		}
	}
}

func TestReportGenRC1Repro(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	td := t.TempDir()
	s := New(testServerCtx(t), m, td, td, td)
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	gen := func(body string) (int, map[string]any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodPost, "/api/reports/generate", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+tok)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, r)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	bodyOf := func(id int64) string {
		t.Helper()
		r, err := m.pg.GetReport(id)
		if err != nil || r == nil {
			t.Fatalf("读取生成报告失败: %v", err)
		}
		return r.Content
	}

	taskA, err := m.CreateTask("rc1-report-a", "RC-1 主任务", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(taskA.ID, DeleteTaskOptions{}) }()
	taskB, err := m.CreateTask("rc1-report-b", "RC-1 旁任务", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(taskB.ID, DeleteTaskOptions{}) }()

	insertFinding := func(taskID int64, status, summary string) int64 {
		t.Helper()
		var id int64
		err := m.pg.QueryRow(
			`INSERT INTO findings (task_id, vulnclass, severity, status, summary, evidence, worker)
			 VALUES ($1, 'sqli', 'high', $2, $3, '证据', 'test') RETURNING id`,
			taskID, status, summary).Scan(&id)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	// 必须用动态任务 ID：共享派生库里任务序号不固定，硬编码 1/2 会撞 FK。
	taskAID, err := strconv.ParseInt(taskA.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	taskBID, err := strconv.ParseInt(taskB.ID, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	aConfirmed1 := insertFinding(taskAID, "confirmed", "RC1-CONF-ONE")
	aPending := insertFinding(taskAID, "pending", "RC1-PENDING-TWO")
	aConfirmed2 := insertFinding(taskAID, "confirmed", "RC1-CONF-THREE")
	bConfirmed := insertFinding(taskBID, "confirmed", "RC1-OTHER-TASK")

	// 旧版请求：不传新参数 → 3 条发现全量进正文。
	code, out := gen(fmt.Sprintf(`{"task_id":%s}`, taskA.ID))
	if code != 200 || out["findings"] != float64(3) {
		t.Fatalf("旧版请求应含 3 条发现，实际 %d: %v", code, out)
	}
	legacyBody := bodyOf(int64(out["report_id"].(float64)))
	for _, want := range []string{"RC1-CONF-ONE", "RC1-PENDING-TWO", "RC1-CONF-THREE"} {
		if !strings.Contains(legacyBody, want) {
			t.Fatalf("旧版正文缺少 %s", want)
		}
	}

	// 仅接收 locale/format（不落库/不改变正文）：除生成时间行外逐字节等价。
	code, out2 := gen(fmt.Sprintf(`{"task_id":%s,"locale":"en-US","format":"docx"}`, taskA.ID))
	if code != 200 || out2["findings"] != float64(3) {
		t.Fatalf("locale/format 请求应等价成功，实际 %d: %v", code, out2)
	}
	withLocale := bodyOf(int64(out2["report_id"].(float64)))
	stripTime := func(s string) string {
		i := strings.Index(s, "## 一、执行概览")
		if i < 0 {
			return s
		}
		return s[i:]
	}
	if stripTime(legacyBody) != stripTime(withLocale) {
		t.Fatalf("未传新参数/仅传 locale+format 时正文应逐字节等价")
	}

	// confirmed_only=true：只收已确认 2 条。
	code, out3 := gen(fmt.Sprintf(`{"task_id":%s,"confirmed_only":true}`, taskA.ID))
	if code != 200 || out3["findings"] != float64(2) {
		t.Fatalf("confirmed_only 应只收 2 条，实际 %d: %v", code, out3)
	}
	confirmedBody := bodyOf(int64(out3["report_id"].(float64)))
	if !strings.Contains(confirmedBody, "RC1-CONF-ONE") || !strings.Contains(confirmedBody, "RC1-CONF-THREE") || strings.Contains(confirmedBody, "RC1-PENDING-TWO") {
		t.Fatalf("confirmed_only 正文不符：%s", confirmedBody)
	}

	// finding_ids 严格子集（不含全选/空）：只收指定 1 条已确认。
	code, out4 := gen(fmt.Sprintf(`{"task_id":%s,"finding_ids":[%d],"confirmed_only":true}`, taskA.ID, aConfirmed1))
	if code != 200 || out4["findings"] != float64(1) {
		t.Fatalf("finding_ids 子集应只收 1 条，实际 %d: %v", code, out4)
	}
	subsetBody := bodyOf(int64(out4["report_id"].(float64)))
	if !strings.Contains(subsetBody, "RC1-CONF-ONE") || strings.Contains(subsetBody, "RC1-CONF-THREE") {
		t.Fatalf("finding_ids 正文不符：%s", subsetBody)
	}

	// 全选省略 finding_ids → 与旧版一致；显式全量传入亦等价（除生成时间）。
	code, out5 := gen(fmt.Sprintf(`{"task_id":%s,"finding_ids":[%d,%d,%d]}`, taskA.ID, aPending, aConfirmed1, aConfirmed2))
	if code != 200 || out5["findings"] != float64(3) || stripTime(bodyOf(int64(out5["report_id"].(float64)))) != stripTime(legacyBody) {
		t.Fatalf("全量 finding_ids 应与旧版正文等价，实际 %d: %v", code, out5)
	}

	// 跨任务 finding_id 一律 400，且不生成报告。
	var reportCount int
	if err := m.pg.QueryRow(`SELECT count(*) FROM reports WHERE task_id=$1`, taskAID).Scan(&reportCount); err != nil {
		t.Fatal(err)
	}
	code, _ = gen(fmt.Sprintf(`{"task_id":%s,"finding_ids":[%d]}`, taskA.ID, bConfirmed))
	if code != 400 {
		t.Fatalf("跨任务 finding_id 应 400，实际 %d", code)
	}
	var reportCountAfter int
	if err := m.pg.QueryRow(`SELECT count(*) FROM reports WHERE task_id=$1`, taskAID).Scan(&reportCountAfter); err != nil {
		t.Fatal(err)
	}
	if reportCountAfter != reportCount {
		t.Fatalf("400 拒绝不应落报告：%d → %d", reportCount, reportCountAfter)
	}
}
