package server

// W4E-P2-8：reports/combine 流式 ZIP 预算残余（替换后审查报告 §3.4 P2-8）。
// 先钉红断言再改实现：zipMemberFrameOverhead + 诊断包 + manifest 精确计入发头前
// 预算；combineBudgetWriter 触顶兜底记审计/日志并中止输出，不续写坏归档。

import (
	"archive/zip"
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// w4eCombineExactZipSize 独立复算 archive/zip 的 Store + CreateHeader(Modified)
// 编码体积，用于校验生产预算公式（不直接复用生产函数，避免自证）。
func w4eCombineExactZipSize(members []combineZipMember) int64 {
	total := int64(zipEndRecordOverhead)
	for _, m := range members {
		total += int64(len(m.data)) + int64(zipMemberFrameOverhead+2*len(m.name))
	}
	return total
}

func w4eCombineManifestFor(members []combineZipMember) []byte {
	entries := make([]exportManifestEntry, 0, len(members))
	for _, m := range members {
		ids := m.sourceIDs
		if ids == nil {
			ids = []int64{}
		}
		entries = append(entries, exportManifestEntry{
			Name: m.name, SHA256: sha256Hex(m.data), Size: int64(len(m.data)),
			Format: m.format, SourceReportIDs: ids,
		})
	}
	return buildExportManifest(entries)
}

// TestW4ECombineZipExactBudgetPreHeader 诊断包 + manifest + 每成员帧头全部计入
// 发头前预算：超出 1 字节必须 413 且不吐 "PK"，恰好等于预算必须 200 且 ZIP 合法。
func TestW4ECombineZipExactBudgetPreHeader(t *testing.T) {
	s, _ := taskHallTestServer(t)
	now := time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC)
	diag, err := s.buildDiagnosticsBundle()
	if err != nil {
		t.Fatalf("诊断包生成: %v", err)
	}
	if len(diag) == 0 {
		t.Fatal("诊断包为空，无法钉住诊断包预算断言")
	}

	// 4 成员固定帧头/manifest 名开销 + EOCD；
	// report-1.md(3B)、report-2.md(nB)、artex-diagnostics.zip(len(diag))、manifest.json(M(n))。
	const fixedFrame = 577
	n := 1024
	var manifestLen int
	for i := 0; i < 4; i++ {
		all := []combineZipMember{
			{name: "report-1.md", data: []byte("aaa"), format: "md", sourceIDs: []int64{1}},
			{name: "report-2.md", data: bytes.Repeat([]byte("b"), n), format: "md", sourceIDs: []int64{2}},
			{name: "artex-diagnostics.zip", data: diag, format: "zip"},
		}
		manifestLen = len(w4eCombineManifestFor(all))
		want := maxCombineBytes - int64(len(diag)) - fixedFrame - int64(manifestLen)
		if want == int64(n) {
			break
		}
		n = int(want)
	}
	mkReports := func(second int) []*db.Report {
		return []*db.Report{
			{ID: 1, Title: "R1", Content: "aaa"},
			{ID: 2, Title: "R2", Content: string(bytes.Repeat([]byte("b"), second))},
		}
	}
	run := func(second int) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		s.reportsCombineZip(rec, httptest.NewRequest(http.MethodPost, "/api/reports/combine", nil),
			mkReports(second), reportsCombineReq{IncludeDiagnostic: true}, now)
		return rec
	}

	// 自检精确贴合公式（发头前预算 = 实际归档字节数）。
	exactMembers := []combineZipMember{
		{name: "report-1.md", data: []byte("aaa"), format: "md", sourceIDs: []int64{1}},
		{name: "report-2.md", data: bytes.Repeat([]byte("b"), n), format: "md", sourceIDs: []int64{2}},
		{name: "artex-diagnostics.zip", data: diag, format: "zip"},
	}
	exactMembers = append(exactMembers, combineZipMember{name: "manifest.json", data: w4eCombineManifestFor(exactMembers), format: "json"})
	if got := w4eCombineExactZipSize(exactMembers); got != maxCombineBytes {
		t.Fatalf("精确贴合预算构造不成立: got=%d want=%d (n=%d)", got, maxCombineBytes, n)
	}

	over := run(n + 1)
	if over.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("诊断/清单/帧头超预算 1 字节必须在发头前 413，实际 %d（body=%d 前缀=%q）",
			over.Code, over.Body.Len(), string(over.Body.Bytes()[:min(over.Body.Len(), 8)]))
	}
	if bytes.HasPrefix(over.Body.Bytes(), []byte("PK")) {
		t.Fatal("413 响应不得吐出半截 ZIP")
	}

	okRec := run(n)
	if okRec.Code != http.StatusOK {
		t.Fatalf("精确贴合预算应 200，实际 %d: %s", okRec.Code, okRec.Body.String()[:min(okRec.Body.Len(), 200)])
	}
	if okRec.Body.Len() != maxCombineBytes {
		t.Fatalf("精确贴合预算的归档大小应等于 maxCombineBytes，实际 %d", okRec.Body.Len())
	}
	zr, err := zip.NewReader(bytes.NewReader(okRec.Body.Bytes()), int64(okRec.Body.Len()))
	if err != nil || len(zr.File) != 4 {
		t.Fatalf("预算内归档应合法且含 4 成员，err=%v files=%d", err, len(zr.File))
	}
}

// TestW4ECombineBudgetWriterAbortsAndAudits 流式触顶兜底：审计/日志留痕并中止输出，
// 不得再调用 zw.Close 续写中央目录吐坏归档。
func TestW4ECombineBudgetWriterAbortsAndAudits(t *testing.T) {
	s, pg := taskHallTestServer(t)
	var before int
	_ = pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='reports_combine' AND action='deny'`).Scan(&before)

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	members := []combineZipMember{
		{name: "report-1.md", data: bytes.Repeat([]byte("x"), 256), format: "md", sourceIDs: []int64{1}},
		{name: "report-2.md", data: bytes.Repeat([]byte("y"), 256), format: "md", sourceIDs: []int64{2}},
	}
	rec := httptest.NewRecorder()
	// 故意传一个低于实际 ZIP 体积的预算，直击流式兜底（发头前预算由上层保证）。
	s.writeCombineZipStream(rec, members, 96, time.Date(2026, 12, 28, 1, 0, 0, 0, time.UTC))

	if !strings.Contains(buf.String(), "中止输出") || !strings.Contains(buf.String(), "预算触顶") {
		t.Fatalf("触顶兜底必须记日志: %q", buf.String())
	}
	if bytes.Contains(rec.Body.Bytes(), []byte("PK\x01\x02")) {
		t.Fatal("触顶中止后不得继续写中央目录（坏归档）")
	}
	var after int
	_ = pg.QueryRow(`SELECT count(*) FROM audit_events WHERE tool_name='reports_combine' AND action='deny'`).Scan(&after)
	if after <= before {
		t.Fatalf("触顶兜底必须落审计链: before=%d after=%d", before, after)
	}

	// combineBudgetWriter 触顶后任何后续 Write 都直接拒绝，不再放行字节。
	bw := &combineBudgetWriter{w: &bytes.Buffer{}, left: 4}
	if _, err := bw.Write([]byte("12345")); err == nil {
		t.Fatal("超预算写入必须报错")
	}
	if n, err := bw.Write([]byte("ok")); n != 0 || err == nil {
		t.Fatalf("触顶后的后续写入必须全拒: n=%d err=%v", n, err)
	}
}
