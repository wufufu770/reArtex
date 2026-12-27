package server

// W4b（替换后审查报告 §3.1 发现 3a/3b + V3 复核）：附件上传转换并发闸
// 超限 503、超限不落半截附件、释放名额后合法上传/转换不回归。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/attachment"
)

func TestW4bAttachmentUploadConvertGate(t *testing.T) {
	s, f, req := trafficEvidenceServer(t)
	base := fmt.Sprintf("/api/exploration/findings/%d/attachments", f.FindingID)

	releases := make([]func(), 0, 4)
	for i := 0; i < 4; i++ {
		rel, err := attachment.AcquireConvertSlot()
		if err != nil {
			t.Fatalf("占满转换闸第 %d 槽失败: %v", i+1, err)
		}
		releases = append(releases, rel)
	}
	w := attUpload(t, s, f.FindingID, "busy.png", testPNG(16, 16))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("转换并发闸饱和应 503，实际: %d %s", w.Code, w.Body)
	}
	if !strings.Contains(w.Body.String(), "并发") {
		t.Fatalf("503 应给明确并发饱和文案: %s", w.Body)
	}
	atts, err := s.m.pg.ListFindingAttachments(f.FindingID)
	if err != nil || len(atts) != 0 {
		t.Fatalf("超限拒绝不应落库半截附件: %+v err=%v", atts, err)
	}

	// 归还一个名额：合法上传与异步转图必须不回归。
	releases[0]()
	w = attUpload(t, s, f.FindingID, "ok.png", testPNG(16, 16))
	if w.Code != 200 {
		t.Fatalf("闸释放后合法上传应 200: %d %s", w.Code, w.Body)
	}
	s.attachConvertWait()
	if w = req("GET", base, ""); w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body)
	}
	var list []findingAttachmentView
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || !list[0].Converted || len(list[0].Pages) != 1 {
		t.Fatalf("合法转换不回归: %+v", list)
	}
	for _, r := range releases[1:] {
		r()
	}
}
