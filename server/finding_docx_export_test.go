package server

// F-04 导出合并测试：折叠规则/文件名/manifest SHA-256/两个新导出面/报告中心合并。

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func docxExportFixture(t *testing.T) (*Server, *db.DB, int64, int64, int64) {
	t.Helper()
	s, pg := taskHallTestServer(t)
	row, err := pg.CreateTask("docx 导出夹具", "fixture 目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(row.ID) })
	var parentID, dupID, plainID int64
	if err := pg.QueryRow(`
INSERT INTO findings(task_id, vulnclass, name, severity, summary, evidence, worker, status, report, evidence_status, root_cause_key)
VALUES ($1,'sqli','订单查询注入','critical','可直接拖库','GET /api/order?id=1','work#1','pending',
'# 注入报告

## 修复建议

- 参数化查询', 'unverified', 'rc-sqli-orders') RETURNING id`,
		row.ID).Scan(&parentID); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(`
INSERT INTO findings(task_id, vulnclass, name, severity, summary, evidence, worker, status, root_cause_key)
VALUES ($1,'sqli','同根因重复','high','重复发现','同 payload','work#2','duplicate','rc-sqli-orders') RETURNING id`,
		row.ID).Scan(&dupID); err != nil {
		t.Fatal(err)
	}
	if err := pg.QueryRow(`
INSERT INTO findings(task_id, vulnclass, name, severity, summary, evidence, worker, status)
VALUES ($1,'xss','反射 XSS','medium','可打 cookie','<script>','work#2','pending') RETURNING id`,
		row.ID).Scan(&plainID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM findings WHERE id IN ($1,$2,$3)`, parentID, dupID, plainID) })
	return s, pg, row.ID, parentID, plainID
}

func TestCollapseForDocx(t *testing.T) {
	// 折叠：同 key 只留首条（严重度序），duplicate 行折进徽章/计数。
	fs := []*db.DBFinding{
		{ID: 1, Severity: "critical", Status: "pending", RootCauseKey: "rc-a", TaskID: nil},
		{ID: 2, Severity: "high", Status: "pending", RootCauseKey: "rc-a"},
		{ID: 3, Severity: "medium", Status: db.FindingDuplicate, RootCauseKey: "rc-a"},
		{ID: 4, Severity: "low", Status: db.FindingDuplicate, RootCauseKey: ""},
		{ID: 5, Severity: "info", Status: "pending", RootCauseKey: ""},
	}
	kept, collapsed := collapseForDocx(fs)
	// 留下：#1（rc-a 首条）、#5（无 key 非重复）；#2 折徽章、#3/#4 duplicate 计数。
	if len(kept) != 2 {
		t.Fatalf("应留 2 章: %d", len(kept))
	}
	if collapsed != 3 {
		t.Fatalf("折叠数应 3: %d", collapsed)
	}
	if kept[0].f.ID != 1 || len(kept[0].sameKey) != 2 {
		t.Fatalf("同 key 应折进首条: %+v", kept[0])
	}
	if kept[1].f.ID != 5 || len(kept[1].sameKey) != 0 {
		t.Fatalf("无 key 非重复应单独成章: %+v", kept[1])
	}
}

func TestFindingDocxBasename(t *testing.T) {
	// 文件名：finding-<id>-<key 前 8 位安全字符>.docx；无安全字符退回 finding-<id>。
	got := findingDocxBasename(&db.DBFinding{ID: 42, RootCauseKey: "rc_key-1234567890"})
	if got != "finding-42-rc_key-1.docx" {
		t.Fatalf("basename 错: %s", got)
	}
	got = findingDocxBasename(&db.DBFinding{ID: 7, RootCauseKey: "///"})
	if got != "finding-7.docx" {
		t.Fatalf("无安全字符应退回: %s", got)
	}
}

func TestFindingsExportDocx(t *testing.T) {
	s, _, _, parentID, plainID := docxExportFixture(t)
	req := httptest.NewRequest(http.MethodGet,
		"/api/exploration/findings/export?scope=selected&ids="+strconv.FormatInt(parentID, 10)+","+strconv.FormatInt(plainID, 10)+"&format=docx", nil)
	rec := httptest.NewRecorder()
	s.findingsExport(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "wordprocessingml") {
		t.Fatalf("content-type: %s", ct)
	}
	parts := openDocx(t, rec.Body.Bytes())
	doc := parts["word/document.xml"]
	for _, want := range []string{
		">渗透测试合并报告<",  // 封面
		">严重度矩阵<",       // 矩阵节
		">发现明细<",         // 明细节
		">严重<",             // critical 中文标签
		">修复路线图<",        // 路线图节
		">附录<",              // 附录节
		`w:fill="C00000"`,    // critical 着色
		">目录<",              // 目录域
		"⚠ 证据状态：未验证", // unverified 标注
		"参数化查询",           // reporter 正文
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("合并 docx 缺少 %q", want)
		}
	}
	// duplicate 行折进徽章（本章只出现一次，来源徽章说明另一条任务来源）。
	if strings.Count(doc, "订单查询注入［严重］") > 1 {
		t.Fatal("同根因章应只出现一次")
	}
}

func TestFindingsExportDocxZip(t *testing.T) {
	s, _, _, parentID, plainID := docxExportFixture(t)
	req := httptest.NewRequest(http.MethodGet,
		"/api/exploration/findings/export?scope=selected&ids="+strconv.FormatInt(parentID, 10)+","+strconv.FormatInt(plainID, 10)+"&format=docx-zip", nil)
	rec := httptest.NewRecorder()
	s.findingsExport(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	// 解包：2 份单漏洞 docx + manifest.json（duplicate 不出单独文件）。
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	data := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(rc)
		_ = rc.Close()
		data[f.Name] = buf.Bytes()
	}
	var manifest struct {
		Algo    string `json:"algo"`
		Members []struct {
			Name            string  `json:"name"`
			SHA256          string  `json:"sha256"`
			Size            int64   `json:"size"`
			Format          string  `json:"format"`
			SourceReportIDs []int64 `json:"source_report_ids"`
		} `json:"members"`
	}
	if err := json.Unmarshal(data["manifest.json"], &manifest); err != nil {
		t.Fatalf("manifest 解析: %v", err)
	}
	if manifest.Algo != "sha256" || len(manifest.Members) != 2 {
		t.Fatalf("manifest 应 2 成员（manifest 不自列）——实际 %+v", manifest)
	}
	// 接收方口径：逐成员重算 SHA-256 比对。
	verified := 0
	for _, m := range manifest.Members {
		if m.Name == "manifest.json" {
			continue
		}
		body, ok := data[m.Name]
		if !ok {
			t.Fatalf("manifest 列了缺文件: %s", m.Name)
		}
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != m.SHA256 {
			t.Fatalf("SHA-256 不匹配: %s", m.Name)
		}
		if m.Size != int64(len(body)) {
			t.Fatalf("size 不匹配: %s", m.Name)
		}
		verified++
	}
	if verified != 2 {
		t.Fatalf("应逐文件验证 2 份 docx: %d", verified)
	}
	for _, name := range []string{"finding-" + strconv.FormatInt(parentID, 10) + "-rc-sqli.docx"} {
		if _, ok := data[name]; !ok {
			t.Fatalf("缺单漏洞 docx: %s（有 %v）", name, keysOf(data))
		}
		docParts := openDocx(t, data[name])
		if !strings.Contains(docParts["word/document.xml"], "订单查询注入") {
			t.Fatal("单漏洞 docx 内容缺失")
		}
	}
}

func keysOf(m map[string][]byte) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestReportsCombine(t *testing.T) {
	s, pg := taskHallTestServer(t)
	idA, err := pg.CreateReport("SQL 注入审计报告", "# SQL 注入审计报告\n\n平台生成的报告正文。", "reporter", nil, "", db.ReportSystemTag)
	if err != nil {
		t.Fatal(err)
	}
	idB, err := pg.CreateReport("XSS 巡检报告", "# XSS 巡检报告\n\n第二份平台报告。", "reporter", nil, "", db.ReportSystemTag+",extra")
	if err != nil {
		t.Fatal(err)
	}
	idC, err := pg.CreateReport("手工笔记", "自由 Markdown，不是平台生成的。", "operator", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id IN ($1,$2,$3)`, idA, idB, idC) })

	combine := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/reports/combine", strings.NewReader(body))
		rec := httptest.NewRecorder()
		s.reportsCombine(rec, req)
		return rec
	}

	// 拒绝：混入未带系统标签的报告 → 409，不静默。
	rec := combine(fmt.Sprintf(`{"ids":[%d,%d],"mode":"single","format":"md"}`, idA, idC))
	if rec.Code != http.StatusConflict {
		t.Fatalf("未打标签应 409: %d %s", rec.Code, rec.Body.String())
	}

	// 参数下限：单报告合并拒绝。
	if rec := combine(fmt.Sprintf(`{"ids":[%d],"mode":"single"}`, idA)); rec.Code != http.StatusBadRequest {
		t.Fatalf("单报告应 400: %d", rec.Code)
	}

	// single+docx：两章 + 摘要 + 附录。
	rec = combine(fmt.Sprintf(`{"ids":[%d,%d],"mode":"single","format":"docx"}`, idA, idB))
	if rec.Code != http.StatusOK {
		t.Fatalf("single docx status=%d body=%s", rec.Code, rec.Body.String())
	}
	parts := openDocx(t, rec.Body.Bytes())
	doc := parts["word/document.xml"]
	for _, want := range []string{
		">渗透测试合并报告<", ">执行摘要<", ">第 1 部分：SQL 注入审计报告<", ">第 2 部分：XSS 巡检报告<", ">附录<",
	} {
		if !strings.Contains(doc, want) {
			t.Fatalf("合并 docx 缺少 %q", want)
		}
	}
	// 内层标题降级：来源报告的 H1 不再以 Heading1 出现（避免章节冲突）。
	if strings.Contains(doc, `<w:pStyle w:val="Heading1"/><w:r><w:t xml:space="preserve">SQL 注入审计报告`) {
		t.Fatal("来源报告 H1 应已降级")
	}

	// zip：每份 .md + docx 成员 + manifest（SHA-256 逐文件可重算）+ 诊断包。
	rec = combine(fmt.Sprintf(`{"ids":[%d,%d],"mode":"zip","format":"docx","include_diagnostic":true}`, idA, idB))
	if rec.Code != http.StatusOK {
		t.Fatalf("zip status=%d body=%s", rec.Code, rec.Body.String())
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	zdata := map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(rc)
		_ = rc.Close()
		zdata[f.Name] = buf.Bytes()
	}
	for _, name := range []string{
		"report-" + strconv.FormatInt(idA, 10) + ".md",
		"report-" + strconv.FormatInt(idB, 10) + ".md",
		"report-" + strconv.FormatInt(idA, 10) + ".docx",
		"manifest.json", "artex-diagnostics.zip",
	} {
		if _, ok := zdata[name]; !ok {
			t.Fatalf("zip 缺 %s（有 %v）", name, keysOf(zdata))
		}
	}
	var manifest struct {
		Members []struct {
			Name   string `json:"name"`
			SHA256 string `json:"sha256"`
		} `json:"members"`
	}
	if err := json.Unmarshal(zdata["manifest.json"], &manifest); err != nil {
		t.Fatal(err)
	}
	for _, m := range manifest.Members {
		body, ok := zdata[m.Name]
		if !ok {
			t.Fatalf("manifest 列了缺文件: %s", m.Name)
		}
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != m.SHA256 {
			t.Fatalf("SHA-256 不匹配: %s", m.Name)
		}
	}
	// 诊断包是合法 zip 且不炸（脱敏包复用 F-06 单源）。
	if _, err := zip.NewReader(bytes.NewReader(zdata["artex-diagnostics.zip"]), int64(len(zdata["artex-diagnostics.zip"]))); err != nil {
		t.Fatalf("内嵌诊断包不是合法 zip: %v", err)
	}
}
