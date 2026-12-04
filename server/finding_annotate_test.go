package server

// 标注端点测试（0.15.183 F-08）：来源纪律（未绑定快照 409）、结构性参数错
// 400 且不落图、全流程出图（playwright 可用时）→ 列表/下载/跨 finding 404 →
// DOCX 嵌 media 分区。playwright 缺环境时全流程分支降级为「503 + 跳过」，
// 其余分支与环境无关。

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderpipeline"
)

func TestFindingAnnotateAPI(t *testing.T) {
	s, f, req := trafficEvidenceServer(t)
	ctx := context.Background()
	body := []byte(`{"user":"a","password":"hunter2"}`)
	seedServerEvidenceFlow(t, s, "ann-snap", body)
	list, err := s.evidenceStore().Bind(ctx, f.FindingID, []db.TrafficRef{{TrafficID: "ann-snap", Role: "proof"}})
	if err != nil {
		t.Fatal(err)
	}
	snapID := list.Bindings[0].Snapshot.ID // 快照 ID = 内容哈希，不是 traffic_id
	// 报告置非空（docx 导出 404 契约要求有报告正文）
	if _, err := s.m.pg.Exec(`UPDATE findings SET report = '## 报告' WHERE id = $1`, f.FindingID); err != nil {
		t.Fatal(err)
	}
	base := fmt.Sprintf("/api/exploration/findings/%d", f.FindingID)

	// side 非法 → 400
	if w := req("POST", base+"/annotate", fmt.Sprintf(`{"snapshot_id":%q,"side":"body","annotations":[{"text":"password"}]}`, snapID)); w.Code != 400 {
		t.Fatalf("side 非法: %d %s", w.Code, w.Body)
	}
	// 快照未绑定 → 409（来源纪律：绑定表即白名单）
	if w := req("POST", base+"/annotate", `{"snapshot_id":"ghost","side":"response","annotations":[{"text":"password"}]}`); w.Code != 409 {
		t.Fatalf("未绑定快照: %d %s", w.Code, w.Body)
	}
	// 结构性参数错（选择器与 side 不一致）→ 400 且不落图
	if w := req("POST", base+"/annotate", fmt.Sprintf(`{"snapshot_id":%q,"side":"response","annotations":[{"side":"request","text":"password"}]}`, snapID)); w.Code != 400 {
		t.Fatalf("selector side 冲突: %d %s", w.Code, w.Body)
	}
	imgs, err := s.m.pg.ListRenderImagesForFinding(f.FindingID, db.RenderImageAnnotation)
	if err != nil || len(imgs) != 0 {
		t.Fatalf("参数错不应落图: %d err=%v", len(imgs), err)
	}

	// 全流程：真实渲染（playwright 缺环境 → 503 分支后跳过）
	avail := renderpipeline.PlaywrightAvailable(ctx) == nil
	w := req("POST", base+"/annotate",
		fmt.Sprintf(`{"snapshot_id":%q,"side":"response","summary":"弱口令位置","annotations":[{"side":"response","text":"password"},{"side":"response","from":2}]}`, snapID))
	if !avail {
		if w.Code != 503 {
			t.Fatalf("渲染器不可用应 503: %d %s", w.Code, w.Body)
		}
		t.Skip("playwright 不可用，跳过全流程分支")
	}
	if w.Code != 200 {
		t.Fatalf("出图: %d %s", w.Code, w.Body)
	}
	var out struct {
		ImageID   int64  `json:"image_id"`
		Hash      string `json:"hash"`
		TotalHits int    `json:"total_hits"`
		Width     int    `json:"width"`
		Height    int    `json:"height"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.ImageID <= 0 || out.TotalHits != 2 || out.Width <= 0 || out.Height <= 0 {
		t.Fatalf("outcome 不完整: %+v", out)
	}
	// 列表（含来源快照哈希 ID 与摘要）
	if w = req("GET", base+"/annotations", ""); w.Code != 200 || !bytes.Contains(w.Body.Bytes(), []byte(snapID)) || !bytes.Contains(w.Body.Bytes(), []byte("弱口令位置")) {
		t.Fatalf("列表: %d %s", w.Code, w.Body)
	}
	// 下载：字节 = store 里的 hash 对应内容
	if w = req("GET", fmt.Sprintf("%s/annotations/%d", base, out.ImageID), ""); w.Code != 200 {
		t.Fatalf("下载: %d %s", w.Code, w.Body)
	}
	stored, err := s.renderStore().ReadAll(out.Hash)
	if err != nil || !bytes.Equal(w.Body.Bytes(), stored) {
		t.Fatalf("下载字节不符: err=%v n=%d", err, w.Body.Len())
	}
	// 跨 finding 拿图 → 404（不泄露存在性）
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
	if w = req("GET", fmt.Sprintf("/api/exploration/findings/%d/annotations/%d", other.FindingID, out.ImageID), ""); w.Code != 404 {
		t.Fatalf("跨 finding 应 404: %d %s", w.Code, w.Body)
	}

	// DOCX 嵌图：report.docx 的 zip 里应有 word/media/image1.png 且字节一致
	w = httptest.NewRecorder()
	rw := req("GET", base+"/report.docx", "")
	if rw.Code != 200 {
		t.Fatalf("docx: %d %s", rw.Code, rw.Body)
	}
	ar, err := zip.NewReader(bytes.NewReader(rw.Body.Bytes()), int64(rw.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range ar.File {
		if e.Name == "word/media/image1.png" {
			found = true
			rc, _ := e.Open()
			var buf bytes.Buffer
			buf.ReadFrom(rc)
			rc.Close()
			if !bytes.Equal(buf.Bytes(), stored) {
				t.Error("docx 内嵌图字节与 store 不一致")
			}
		}
		if e.Name == "word/_rels/document.xml.rels" || e.Name == "[Content_Types].xml" || e.Name == "word/document.xml" {
			rc, _ := e.Open()
			var buf bytes.Buffer
			buf.ReadFrom(rc)
			rc.Close()
			b := buf.Bytes()
			switch e.Name {
			case "word/_rels/document.xml.rels":
				if !bytes.Contains(b, []byte("media/image1.png")) {
					t.Error("rels 缺图片关系")
				}
			case "[Content_Types].xml":
				if !bytes.Contains(b, []byte("image/png")) {
					t.Error("Content_Types 缺 png Default")
				}
			case "word/document.xml":
				if !bytes.Contains(b, []byte("rIdArtexImg1")) || !bytes.Contains(b, []byte("弱口令位置")) {
					t.Error("document 缺嵌帧引用/图题")
				}
			}
		}
	}
	if !found {
		t.Fatal("docx 缺 word/media/image1.png")
	}
	// 删除图：列表回落 + 下载 404
	if err := s.m.pg.DeleteRenderImage(out.ImageID); err != nil {
		t.Fatal(err)
	}
	if w = req("GET", fmt.Sprintf("%s/annotations/%d", base, out.ImageID), ""); w.Code != 404 {
		t.Fatalf("删除后下载应 404: %d", w.Code)
	}
	_ = w
}
