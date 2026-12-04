package server

// 附件端点全链路测试（0.15.184 F-09）：真实 3 页 PDF 上传→异步转换→列表页图
// →下载原附件/页图→损坏 PDF fail-visible→allowlist/配额/文件名→删除页图不删。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// buildTestPDF 手工拼 N 页合法 PDF（含正确 xref，零依赖）——attachment 包同款
// 夹具的 server 侧副本（测试专用，不进生产 API）。
func buildTestPDF(pages int) []byte {
	var body, kids strings.Builder
	offsets := make([]int, 0, 5+pages)
	body.WriteString("%PDF-1.4\n")
	put := func(s string) int {
		offsets = append(offsets, body.Len())
		body.WriteString(s)
		return len(offsets)
	}
	for i := 0; i < pages; i++ {
		if i > 0 {
			kids.WriteString(" ")
		}
		kids.WriteString(fmt.Sprintf("%d 0 R", 3+i))
	}
	put("1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n")
	put(fmt.Sprintf("2 0 obj << /Type /Pages /Kids [%s] /Count %d >> endobj\n", kids.String(), pages))
	for i := 0; i < pages; i++ {
		content := "BT /F1 12 Tf 20 50 Td (page) Tj ET"
		put(fmt.Sprintf("%d 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Contents %d 0 R /Resources << /Font << /F1 %d 0 R >> >> >> endobj\n",
			3+i, 3+pages+i, 3+2*pages))
		put(fmt.Sprintf("%d 0 obj << /Length %d >> stream\n%s\nendstream endobj\n", 3+pages+i, len(content), content))
	}
	put("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> endobj\n")
	xrefAt := body.Len()
	total := len(offsets)
	body.WriteString(fmt.Sprintf("xref\n0 %d\n0000000000 65535 f \n", total+1))
	for _, off := range offsets {
		body.WriteString(fmt.Sprintf("%010d 00000 n \n", off))
	}
	body.WriteString(fmt.Sprintf("trailer << /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", total+1, xrefAt))
	return []byte("%PDF-1.4\n" + body.String()[len("%PDF-1.4\n"):])
}

// attUpload multipart 上传（独立 helper：fixture 的 req 写死 JSON 头）。
func attUpload(t *testing.T, s *Server, id int64, name string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	fw.Write(content)
	mw.Close()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", fmt.Sprintf("/api/exploration/findings/%d/attachments", id), &buf)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	return w
}

func TestFindingAttachmentsAPI(t *testing.T) {
	s, f, req := trafficEvidenceServer(t)
	ctx := context.Background()
	base := fmt.Sprintf("/api/exploration/findings/%d/attachments", f.FindingID)

	// ── 真实 3 页 PDF：上传 → 异步转换 → 列表带页图 ──
	pdf := buildTestPDF(3)
	w := attUpload(t, s, f.FindingID, "evidence.pdf", pdf)
	if w.Code != 200 {
		t.Fatalf("upload: %d %s", w.Code, w.Body)
	}
	var att db.FindingAttachment
	if err := json.Unmarshal(w.Body.Bytes(), &att); err != nil {
		t.Fatal(err)
	}
	if att.Kind != "pdf" || att.Converted {
		t.Fatalf("上传即返，转换未开始: %+v", att)
	}
	s.attachConvertWait() // 等异步转换收尾
	if w = req("GET", base, ""); w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var list []findingAttachmentView
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !list[0].Converted || len(list[0].Pages) != 3 {
		t.Fatalf("列表: %+v", list)
	}
	for i, pg := range list[0].Pages {
		if pg.Page != i+1 || pg.SourceName != "evidence.pdf" {
			t.Fatalf("页序: %+v", pg)
		}
	}
	// 页图下载：真 PNG
	pageURL := fmt.Sprintf("%s/pages/%d", base, list[0].Pages[0].ID)
	if w = req("GET", pageURL, ""); w.Code != 200 || !bytes.HasPrefix(w.Body.Bytes(), []byte{0x89, 'P', 'N', 'G'}) {
		t.Fatalf("页图下载: %d %x", w.Code, w.Body.Bytes()[:8])
	}
	// 原附件下载：字节回环
	if w = req("GET", fmt.Sprintf("%s/%d", base, att.ID), ""); w.Code != 200 || !bytes.Equal(w.Body.Bytes(), pdf) {
		t.Fatalf("原附件下载不符: %d n=%d", w.Code, w.Body.Len())
	}

	// ── PNG 截图：直接入库（转换=转码通道直通）──
	png := testPNG(200, 100)
	if w = attUpload(t, s, f.FindingID, "shot.png", png); w.Code != 200 {
		t.Fatalf("png upload: %d %s", w.Code, w.Body)
	}
	s.attachConvertWait()
	if w = req("GET", base, ""); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || !list[0].Converted || len(list[0].Pages) != 1 {
		t.Fatalf("PNG 应直接入库: %+v", list)
	}

	// ── 损坏 PDF：附件保留、converted=false、错误可见 ──
	if w = attUpload(t, s, f.FindingID, "broken.pdf", []byte("%PDF-1.4\njunk")); w.Code != 200 {
		t.Fatalf("broken upload: %d %s", w.Code, w.Body)
	}
	s.attachConvertWait()
	if w = req("GET", base, ""); w.Code != 200 {
		t.Fatal(w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	// 列表新→旧：broken 在前
	if list[0].Converted || list[0].ConvertError == "" {
		t.Fatalf("损坏 PDF 应 fail-visible: %+v", list[0])
	}

	// ── allowlist / 文件名穿越 / 同名 ──
	if w = attUpload(t, s, f.FindingID, "evil.exe", []byte("MZ")); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf(".exe 应 415: %d %s", w.Code, w.Body)
	}
	// net/http 的 multipart 已先做 filepath.Base 清洗（../../etc/passwd→passwd，
	// 无扩展名落 415）；穿透到 SanitizeName 的相对段用 Base 保形用例测 400。
	if w = attUpload(t, s, f.FindingID, "..passwd.png", []byte("x")); w.Code != 400 {
		t.Fatalf("相对段名应 400: %d %s", w.Code, w.Body)
	}
	if w = attUpload(t, s, f.FindingID, "evidence.pdf", pdf); w.Code != http.StatusConflict {
		t.Fatalf("同名应 409: %d %s", w.Code, w.Body)
	}

	// ── 删除附件：页图不动（证据链不断——卡面验收）──
	var attID int64
	for _, v := range list {
		if v.Name == "evidence.pdf" {
			attID = v.ID
		}
	}
	if w = req("DELETE", fmt.Sprintf("%s/%d", base, attID), ""); w.Code != 200 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	rows, err := s.m.pg.ListAttachmentPagesForAttachment(f.FindingID, "evidence.pdf")
	if err != nil || len(rows) != 3 {
		t.Fatalf("删附件后页图应保留: %d err=%v", len(rows), err)
	}
	if w = req("GET", fmt.Sprintf("%s/%d", base, attID), ""); w.Code != 404 {
		t.Fatalf("删后原附件应 404: %d", w.Code)
	}
	// 但页图仍可下载（证据链不断）
	if w = req("GET", pageURL, ""); w.Code != 200 {
		t.Fatalf("删附件后页图应仍可读: %d", w.Code)
	}

	// ── 跨 finding 取页图 → 404 ──
	finding, err := s.m.pg.GetFinding(f.FindingID)
	if err != nil {
		t.Fatal(err)
	}
	task, err := s.m.pg.GetTask(*finding.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	other, err := s.evidenceStore().Record(ctx, db.RecordFindingInput{
		TaskID: task.ID, ExplorationID: task.ExplorationID, Summary: "other", Severity: "low"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if w = req("GET", fmt.Sprintf("/api/exploration/findings/%d/attachments/pages/%d", other.FindingID, list[1].Pages[0].ID), ""); w.Code != 404 {
		t.Fatalf("跨 finding 页图应 404: %d", w.Code)
	}
}
