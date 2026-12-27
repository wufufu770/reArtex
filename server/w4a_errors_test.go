package server

// 替换后审查报告 §3.4 P2-9/P2-10/P2-11/P2-12 与 V4 复核结论 W4a 定点回归：
//   - P2-10/P2-11：DB/文件系统底层错误不得回显表名、SQL、路径给客户端，
//     统一固定文案 + 服务端日志；400 参数校验与 audit_error 可观测字段保留；
//   - P2-9：日志历史恢复读库失败必须记错误日志，不破坏 s.mu 持锁与单调序号；
//   - P2-12：认领后崩溃窗口的 approved 孤儿由调度器有界周期补偿回待审并留审计，
//     正常 approved 行与已有副作用证据的行不受影响。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// w4aGenericErr 是底层数据源故障的统一对外文案（不含表名/SQL/路径）。
const w4aGenericErr = "数据源暂不可用"

// w4aRenameTable 把指定表临时改名以制造真实的 PG 42P01 错误（err.Error() 含表名与
// SQL 上下文），用例结束自动还原。
func w4aRenameTable(t *testing.T, pg *db.DB, table string) {
	t.Helper()
	bak := table + "_w4a_bak_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	if _, err := pg.Exec(`ALTER TABLE ` + table + ` RENAME TO ` + bak); err != nil {
		t.Fatalf("临时改名 %s: %v", table, err)
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`ALTER TABLE ` + bak + ` RENAME TO ` + table)
	})
}

// w4aDo 发带 JWT 的请求，返回状态码与响应体。
func w4aDo(t *testing.T, h http.Handler, tok, method, path string, body any) (int, string) {
	t.Helper()
	var req *http.Request
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req = httptest.NewRequest(method, path, bytes.NewReader(b))
	} else {
		req = httptest.NewRequest(method, path, nil)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// w4aAssertNoInternals 断言响应未泄漏底层表名、SQL 片段或文件系统路径。
func w4aAssertNoInternals(t *testing.T, body string, tokens ...string) {
	t.Helper()
	low := strings.ToLower(body)
	for _, tok := range append([]string{
		"relation ", "does not exist", "select ", "insert ", "update ",
		"sql:", "sqlstate", "pg:", "postgres", "database is closed", "/home/", "/tmp/",
	}, tokens...) {
		if strings.Contains(low, strings.ToLower(tok)) {
			t.Fatalf("响应泄漏底层错误细节 %q: %s", tok, body)
		}
	}
}

// w4aExpectFixed 断言固定状态码与固定文案，并检查零内部信息泄漏。
func w4aExpectFixed(t *testing.T, code, wantCode int, body, wantMsg string, leakTokens ...string) {
	t.Helper()
	if code != wantCode {
		t.Fatalf("状态码 = %d, want %d; body=%s", code, wantCode, body)
	}
	if !strings.Contains(body, wantMsg) {
		t.Fatalf("响应应含固定文案 %q: %s", wantMsg, body)
	}
	w4aAssertNoInternals(t, body, leakTokens...)
}

// TestW4AErrorResponsesHideDBInternals 覆盖 P2-10/P2-11 各 REST 面的 DB 故障回显。
func TestW4AErrorResponsesHideDBInternals(t *testing.T) {
	t.Run("gapList", func(t *testing.T) {
		_, pg, h, tok := p12Env(t)
		if err := pg.EnsureGapSchema(); err != nil {
			t.Fatal(err)
		}
		w4aRenameTable(t, pg, "coverage_gaps")
		code, body := w4aDo(t, h, tok, http.MethodGet, "/api/tasks/1/gaps", nil)
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "coverage_gaps")
	})
	t.Run("gapClose", func(t *testing.T) {
		_, pg, h, tok := p12Env(t)
		if err := pg.EnsureGapSchema(); err != nil {
			t.Fatal(err)
		}
		w4aRenameTable(t, pg, "coverage_gaps")
		code, body := w4aDo(t, h, tok, http.MethodPost, "/api/tasks/1/gaps/1/close",
			map[string]any{"reason": "w4a 人工闭合"})
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "coverage_gaps")
	})
	t.Run("taskEscalationsList", func(t *testing.T) {
		_, pg, h, tok := p12Env(t)
		if err := pg.EnsureSelfLoopSchema(); err != nil {
			t.Fatal(err)
		}
		w4aRenameTable(t, pg, "task_escalation_proposals")
		code, body := w4aDo(t, h, tok, http.MethodGet, "/api/task-escalations", nil)
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "task_escalation_proposals")
	})
	t.Run("taskEscalationDecide", func(t *testing.T) {
		_, pg, h, tok := p12Env(t)
		if err := pg.EnsureSelfLoopSchema(); err != nil {
			t.Fatal(err)
		}
		w4aRenameTable(t, pg, "task_escalation_proposals")
		code, body := w4aDo(t, h, tok, http.MethodPost, "/api/task-escalations/1/decide",
			map[string]any{"action": "approve"})
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "task_escalation_proposals")
	})
	t.Run("memoryEntryList", func(t *testing.T) {
		_, pg, h, tok := p12Env(t)
		if err := pg.EnsureMemorySchema(); err != nil {
			t.Fatal(err)
		}
		w4aRenameTable(t, pg, "memory_index")
		code, body := w4aDo(t, h, tok, http.MethodGet, "/api/memory/entries", nil)
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "memory_index")
	})
	t.Run("memoryEntryPromote", func(t *testing.T) {
		_, pg, h, tok := p12Env(t)
		sfx := time.Now().UnixNano()
		if err := pg.EnsureMemorySchema(); err != nil {
			t.Fatal(err)
		}
		if err := pg.EnsureExperienceWeightSchema(); err != nil {
			t.Fatal(err)
		}
		scope := db.MemoryScope{Type: db.MemoryScopeTaskHall, ID: sfx % 100000000}
		entry, err := pg.AppendMemoryEntryChecked(scope, db.MemoryEntryInput{
			TopicKey:    fmt.Sprintf("w4a-promote-%d", sfx),
			Title:       "W4A 结构完整的一条记忆",
			SummaryLine: "摘要非空且与其他证伪结论无词集重叠",
			WrittenBy:   "agent",
		})
		if err != nil {
			t.Fatal(err)
		}
		key := db.ExperiencePatternKeyForMemory(entry.ID)
		for i := 0; i < 2; i++ {
			if _, _, err := pg.RecordExperienceOutcome(key,
				"used_experience:"+key+" w4a 验证路径被引用", "结论：w4a 验证路径成立"); err != nil {
				t.Fatal(err)
			}
		}
		// 三门评估读 memory_entries/experience_weight，晋级落库才读 memory_topic：
		// 只改后者可精确触发 PromoteMemoryEntry 的 500 分支。
		w4aRenameTable(t, pg, "memory_topic")
		code, body := w4aDo(t, h, tok, http.MethodPost,
			fmt.Sprintf("/api/memory/entries/%d/promote", entry.ID),
			map[string]any{"actor": "w4a-operator", "reason": "w4a promote"})
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "memory_topic")
	})
	t.Run("memoryEntryRetire", func(t *testing.T) {
		_, pg, h, tok := p12Env(t)
		if err := pg.EnsureMemorySchema(); err != nil {
			t.Fatal(err)
		}
		w4aRenameTable(t, pg, "memory_index")
		code, body := w4aDo(t, h, tok, http.MethodPost, "/api/memory/entries/1/retire",
			map[string]any{"actor": "w4a-operator", "reason": "w4a retire"})
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "memory_index")
	})
	t.Run("kbSearchAndDecide", func(t *testing.T) {
		_, pg, h, tok := p12Env(t)
		strategyAPIResetSoDSlot(t)
		w4aRenameTable(t, pg, "kb_drafts")
		code, body := w4aDo(t, h, tok, http.MethodPost, "/api/kb/drafts/1/approve",
			map[string]any{"actor": "w4a-operator"})
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "kb_drafts")
		w4aRenameTable(t, pg, "strategies")
		code, body = w4aDo(t, h, tok, http.MethodGet, "/api/kb/search?q=w4a", nil)
		w4aExpectFixed(t, code, 500, body, w4aGenericErr, "strategies")
	})
}

// TestW4AEscalationApproveFailureFixedText 钉住 400 参数/前置失败面：保持既有
// 「保持待审」语义，但不再把 spawnTaskCore / 快照 / payload 底层错误回显给客户端。
func TestW4AEscalationApproveFailureFixedText(t *testing.T) {
	_, pg, h, tok := p12Env(t)
	if err := pg.EnsureSelfLoopSchema(); err != nil {
		t.Fatal(err)
	}
	// payload 指定不存在的任务类别 ⇒ spawnTaskCore 校验失败，补偿回 pending。
	id, err := pg.CreateTaskEscalationProposal(0, "auto", "", "w4a bad payload", "w4a", "w4a", "w4a-fixed-text",
		[]byte(`{"description":"w4a 坏类别提议","category":"w4a-不存在的类别"}`))
	if err != nil {
		t.Fatal(err)
	}
	code, body := w4aDo(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/task-escalations/%d/decide", id), map[string]any{"action": "approve"})
	if code != 400 {
		t.Fatalf("状态码 = %d, want 400; body=%s", code, body)
	}
	if !strings.Contains(body, "保持待审") {
		t.Fatalf("应保留「保持待审」语义: %s", body)
	}
	w4aAssertNoInternals(t, body, "w4a-不存在的类别", "spawnTaskCore")
}

// TestW4AAssetImportErrorsHideInternals 覆盖文件导入的 500/400/notes/audit_error 面：
// 临时目录、工作区路径与审计错误均不回显底层细节。
func TestW4AAssetImportErrorsHideInternals(t *testing.T) {
	s, _, h, tok := p12Env(t)
	badTmp := filepath.Join(t.TempDir(), "no-such-tmp-dir")
	t.Setenv("TMPDIR", badTmp)

	uploadDir := filepath.Join(s.m.dir, "uploads")
	if err := os.MkdirAll(uploadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	csvPath := filepath.Join(uploadDir, "w4a.csv")
	if err := os.WriteFile(csvPath, []byte("example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body := w4aDo(t, h, tok, http.MethodPost, "/api/assets/import-file",
		map[string]any{"task_id": "1", "path": csvPath})
	w4aExpectFixed(t, code, 500, body, w4aGenericErr, badTmp)

	// 不存在的上传文件：400 参数面也不回显 Lstat 底层路径细节。
	missing := filepath.Join(uploadDir, "missing.csv")
	code, body = w4aDo(t, h, tok, http.MethodPost, "/api/assets/import-file",
		map[string]any{"task_id": "1", "path": missing})
	w4aExpectFixed(t, code, 400, body, "文件不存在", missing)

	// 导入成功但审计链写失败：audit_error 固定文案 + 日志，不回显 PG 错误。
	goodTmp := t.TempDir()
	t.Setenv("TMPDIR", goodTmp)
	w4aRenameTable(t, s.m.pg, "audit_events")
	code, body = w4aDo(t, h, tok, http.MethodPost, "/api/assets/import-file",
		map[string]any{"task_id": "1", "path": csvPath})
	if code != 200 {
		t.Fatalf("导入应 200: %d %s", code, body)
	}
	var resp struct {
		OK         bool   `json:"ok"`
		AuditError string `json:"audit_error"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("解析导入响应: %v (%s)", err, body)
	}
	if !resp.OK || resp.AuditError == "" {
		t.Fatalf("审计失败应可见于 audit_error: %s", body)
	}
	w4aAssertNoInternals(t, body, "audit_events")
	if resp.AuditError != "审计链写入失败" {
		t.Fatalf("audit_error 应固定文案，实际 %q", resp.AuditError)
	}
}

// TestW4ALogSinkHistoryFailureLogged 覆盖 P2-9：历史恢复读库失败必须记
// `[logsink] 历史恢复读库失败` 错误日志，且不得在持 s.mu 时递归调用 logSink 死锁，
// 单调序号口径不变。
func TestW4ALogSinkHistoryFailureLogged(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	// 制造确定性读库失败：关闭连接池（仅影响本用例自建 pool）。
	if err := m.pg.DB.Close(); err != nil {
		t.Fatal(err)
	}

	sink := newTestLogSink()
	sink.add(LogLine{Level: "info", Tag: "boot", Text: "live-0"})
	base := sink.seq

	orig := log.Writer()
	log.SetOutput(sink)
	t.Cleanup(func() { log.SetOutput(orig) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		sink.SetDB(ctx, m.pg)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("SetDB 历史恢复失败路径不得死锁（log.Printf 不能在持 s.mu 时回调 logSink）")
	}

	lines, cursor := sink.recent(0, 100)
	found := false
	for _, l := range lines {
		if l.Tag == "logsink" && strings.Contains(l.Text, "历史恢复读库失败") {
			found = true
			if l.Level != "error" {
				t.Fatalf("历史恢复读库失败应为 error 级日志: %+v", l)
			}
		}
	}
	if !found {
		t.Fatalf("历史恢复读库失败未记错误日志: %+v", lines)
	}
	if cursor != sink.seq || cursor <= base || len(lines) < 2 {
		t.Fatalf("序号口径被破坏: cursor=%d sink.seq=%d base=%d lines=%d", cursor, sink.seq, base, len(lines))
	}
	for i := 1; i < len(lines); i++ {
		if lines[i].Seq <= lines[i-1].Seq {
			t.Fatalf("ring 序号非严格递增: %+v", lines)
		}
	}
	// 失败后异步写通道仍可开放，后续日志继续入环。
	sink.add(LogLine{Level: "info", Tag: "after", Text: "after-failure"})
	if after, cur := sink.recent(cursor, 100); cur != cursor+1 || len(after) != 1 || after[0].Text != "after-failure" {
		t.Fatalf("读库失败不应阻断后续日志: %+v cur=%d", after, cur)
	}
}

// w4aAuditCount 统计指定 action + payload 字段的审计事件数。
func w4aAuditCount(t *testing.T, pg *db.DB, action, field, value string) int {
	t.Helper()
	var n int
	q := `SELECT COUNT(*) FROM audit_events WHERE action=$1 AND payload::jsonb->>$2=$3`
	if err := pg.QueryRow(q, action, field, value).Scan(&n); err != nil {
		t.Fatalf("统计审计 %s: %v", action, err)
	}
	return n
}

// TestW4AOrphanApprovalCompensation 覆盖 P2-12：超过宽限窗口且无副作用的
// approved 孤儿退回待审并留审计；正常 approved（含已落 task_id、在宽限窗内、
// 已有副作用证据）不受影响。
func TestW4AOrphanApprovalCompensation(t *testing.T) {
	s, pg, _, _ := p12Env(t)
	sc := newScheduler(s)
	if err := pg.EnsureSelfLoopSchema(); err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSchedState(schedKeyApprovedOrphanSweep, "0"); err != nil {
		t.Fatal(err)
	}
	marker := fmt.Sprintf("w4a-%d", time.Now().UnixNano())
	backdate := func(table, col string, id int64, mins int) {
		t.Helper()
		q := fmt.Sprintf(`UPDATE %s SET %s = now() - interval '%d minutes' WHERE id=$1`, table, col, mins)
		if _, err := pg.Exec(q, id); err != nil {
			t.Fatalf("拨 %s.%s 到 %d 分钟前: %v", table, col, mins, err)
		}
	}
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM task_escalation_proposals WHERE proposed_by=$1`, marker)
		_, _ = pg.Exec(`DELETE FROM kb_drafts WHERE payload->>'w4a_marker'=$1`, marker)
	})

	// 1) 超窗 approved 孤儿（task_id IS NULL，无副作用）→ 应退回 pending。
	orphanID, err := pg.CreateTaskEscalationProposal(0, "auto", "", "w4a 孤儿提议", "w4a goal", "w4a", marker,
		[]byte(`{"description":"w4a 孤儿任务","goal":"w4a goal"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE task_escalation_proposals SET status='approved', decided_at=now() WHERE id=$1`, orphanID); err != nil {
		t.Fatal(err)
	}
	backdate("task_escalation_proposals", "decided_at", orphanID, 20)

	// 2) 宽限窗内的新 approved → 不受影响。
	freshID, err := pg.CreateTaskEscalationProposal(0, "auto", "", "w4a 在途提议", "w4a goal", "w4a", marker,
		[]byte(`{"description":"w4a 在途任务","goal":"w4a goal"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE task_escalation_proposals SET status='approved', decided_at=now() WHERE id=$1`, freshID); err != nil {
		t.Fatal(err)
	}

	// 3) 正常 approved（已落 task_id，超窗）→ 不受影响。
	doneID, err := pg.CreateTaskEscalationProposal(0, "auto", "", "w4a 已落任务提议", "w4a goal", "w4a", marker,
		[]byte(`{"description":"w4a 已落任务","goal":"w4a goal"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE task_escalation_proposals SET status='approved', decided_at=now(), task_id='777777' WHERE id=$1`, doneID); err != nil {
		t.Fatal(err)
	}
	backdate("task_escalation_proposals", "decided_at", doneID, 20)

	// 4) 超窗 approved 但已检出同描述任务（崩溃在落 task_id 前）→ 不重复建任务，不补偿。
	evidenceTitle := marker + "-evidence-task"
	evidenceTask, err := s.m.CreateTask(evidenceTitle, "w4a evidence goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE tasks SET description=$1 WHERE id=$2`, evidenceTitle, evidenceTask.ID); err != nil {
		t.Fatal(err)
	}
	evidenceID, err := pg.CreateTaskEscalationProposal(0, "auto", "", evidenceTitle, "w4a goal", "w4a", marker,
		[]byte(`{"description":"`+evidenceTitle+`","goal":"w4a goal"}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE task_escalation_proposals SET status='approved', decided_at=now() WHERE id=$1`, evidenceID); err != nil {
		t.Fatal(err)
	}
	backdate("task_escalation_proposals", "decided_at", evidenceID, 20)
	t.Cleanup(func() { _ = pg.DeleteTask(mustParseInt64(t, evidenceTask.ID)) })

	// 5) kb_drafts 超窗 approved 孤儿（无策略）→ 应退回 draft。
	kbPayload := map[string]any{
		"w4a_marker": marker, "name": marker + "-orphan-strategy",
		"template":   "这是一个足够长的打法模板正文，超过二十个字符的长度要求，用于审批孤儿补偿测试。",
		"applies_to": []string{"svc:http"},
	}
	kbOrphanID, err := pg.CreateKBDraft("strategy", kbPayload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE kb_drafts SET state='approved', reviewed_by='ARTEX', reviewed_at=now() WHERE id=$1`, kbOrphanID); err != nil {
		t.Fatal(err)
	}
	backdate("kb_drafts", "reviewed_at", kbOrphanID, 20)

	// 6) kb_drafts 宽限窗内 approved → 不受影响。
	kbFreshID, err := pg.CreateKBDraft("strategy", map[string]any{
		"w4a_marker": marker, "name": marker + "-fresh-strategy",
		"template":   "这是一个足够长的打法模板正文，超过二十个字符的长度要求，用于审批孤儿补偿测试。",
		"applies_to": []string{"svc:http"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE kb_drafts SET state='approved', reviewed_by='ARTEX', reviewed_at=now() WHERE id=$1`, kbFreshID); err != nil {
		t.Fatal(err)
	}

	// 7) kb_drafts 超窗 approved 但已存在同名策略（副作用已完成）→ 不补偿。
	kbDonePayload := map[string]any{
		"w4a_marker": marker, "name": marker + "-done-strategy",
		"template":   "这是一个足够长的打法模板正文，超过二十个字符的长度要求，用于审批孤儿补偿测试。",
		"applies_to": []string{"svc:http"},
	}
	kbDoneID, err := pg.CreateKBDraft("strategy", kbDonePayload)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pg.CreateStrategy(&db.Strategy{
		Name: kbDonePayload["name"].(string), Summary: "w4a",
		Activation: json.RawMessage(`{}`), Steps: json.RawMessage(`[]`),
		AppliesTo: json.RawMessage(`["svc:http"]`), State: db.StrategyQuarantined,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := pg.Exec(`UPDATE kb_drafts SET state='approved', reviewed_by='ARTEX', reviewed_at=now() WHERE id=$1`, kbDoneID); err != nil {
		t.Fatal(err)
	}
	backdate("kb_drafts", "reviewed_at", kbDoneID, 20)

	sc.sweepApprovedOrphans()

	checkEsc := func(id int64, wantStatus string, wantTaskID string) {
		t.Helper()
		p, err := pg.GetTaskEscalationProposal(id)
		if err != nil || p == nil {
			t.Fatalf("读提议 #%d: %v %+v", id, err, p)
		}
		gotTaskID := ""
		if p.TaskID.Valid {
			gotTaskID = p.TaskID.String
		}
		if p.Status != wantStatus || gotTaskID != wantTaskID {
			t.Fatalf("提议 #%d = (%s, task_id=%q), want (%s, task_id=%q)",
				id, p.Status, gotTaskID, wantStatus, wantTaskID)
		}
	}
	checkEsc(orphanID, "pending", "")
	checkEsc(freshID, "approved", "")
	checkEsc(doneID, "approved", "777777")
	checkEsc(evidenceID, "approved", "")

	var kbState string
	var reviewedBy string
	for _, tc := range []struct {
		id             int64
		wantState      string
		wantReviewedBy string
	}{
		{kbOrphanID, "draft", ""},
		{kbFreshID, "approved", "ARTEX"},
		{kbDoneID, "approved", "ARTEX"},
	} {
		if err := pg.QueryRow(`SELECT state, reviewed_by FROM kb_drafts WHERE id=$1`, tc.id).Scan(&kbState, &reviewedBy); err != nil {
			t.Fatalf("读草稿 #%d: %v", tc.id, err)
		}
		if kbState != tc.wantState || reviewedBy != tc.wantReviewedBy {
			t.Fatalf("草稿 #%d = (%s, %q), want (%s, %q)", tc.id, kbState, reviewedBy, tc.wantState, tc.wantReviewedBy)
		}
	}

	if n := w4aAuditCount(t, pg, "task_escalation.orphan_reverted", "proposal_id", strconv.FormatInt(orphanID, 10)); n != 1 {
		t.Fatalf("孤儿提议补偿审计应恰好 1 条，实际 %d", n)
	}
	if n := w4aAuditCount(t, pg, "kb_draft.orphan_reverted", "draft_id", strconv.FormatInt(kbOrphanID, 10)); n != 1 {
		t.Fatalf("孤儿草稿补偿审计应恰好 1 条，实际 %d", n)
	}
	if n := w4aAuditCount(t, pg, "task_escalation.orphan_reverted", "proposal_id", strconv.FormatInt(evidenceID, 10)); n != 0 {
		t.Fatalf("已有副作用证据的提议不得补偿留痕，实际 %d", n)
	}

	// 幂等：第二轮不再重复补偿、不重复留审计。
	_ = pg.SetSchedState(schedKeyApprovedOrphanSweep, "0")
	sc.sweepApprovedOrphans()
	if n := w4aAuditCount(t, pg, "task_escalation.orphan_reverted", "proposal_id", strconv.FormatInt(orphanID, 10)); n != 1 {
		t.Fatalf("第二轮重复补偿，审计数 = %d", n)
	}
	if n := w4aAuditCount(t, pg, "kb_draft.orphan_reverted", "draft_id", strconv.FormatInt(kbOrphanID, 10)); n != 1 {
		t.Fatalf("第二轮重复补偿草稿，审计数 = %d", n)
	}
}

func mustParseInt64(t *testing.T, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("解析 int64 %q: %v", s, err)
	}
	return n
}
