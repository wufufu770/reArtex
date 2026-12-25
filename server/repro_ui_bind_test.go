package server

// REPRO-UI-1 / REPRO-BIND-1 / REPRO-CAPTION-1 定向回归：
//   - step_index 存量兼容 / 越界拒绝 / 跨 finding 拒绝 / 乐观锁
//   - 图注确定性派生（≤120 rune、零 LLM、人工编辑不覆盖）
//   - repro_binding_checks 只读不改状态

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/attachment"
	"github.com/Autumn-27/artex/db"
)

func TestDeriveStepCaptionDeterministic(t *testing.T) {
	repro := json.RawMessage(`{"steps":[
		{"proves":"越权读取他人订单\n第二行证据\r\n第三行","expected":"预期返回 200\n另一行"},
		{"expected":"预期说明首行\n细节","proves":""},
		{"expected":"","proves":"  \n  "},
		{"proves":"` + strings.Repeat("证", 200) + `"}
	]}`)
	first := deriveStepCaption(repro, 1)
	if first != "步骤1：越权读取他人订单" {
		t.Fatalf("应取 proves 首行并去换行，得到 %q", first)
	}
	if second := deriveStepCaption(repro, 2); second != "步骤2：预期说明首行" {
		t.Fatalf("proves 为空应回退 expected，得到 %q", second)
	}
	if blank := deriveStepCaption(repro, 3); blank != "" {
		t.Fatalf("空文案应返回空串，得到 %q", blank)
	}
	long := deriveStepCaption(repro, 4)
	runes := []rune(long)
	if !strings.HasPrefix(long, "步骤4：") || len(runes) > maxStepCaptionRunes || strings.ContainsAny(long, "\r\n") {
		t.Fatalf("超长图注应 ≤%d rune 且单行，得到 %q (%d rune)", maxStepCaptionRunes, long, len(runes))
	}
	if again := deriveStepCaption(repro, 4); again != long {
		t.Fatal("派生图注不确定")
	}
	for _, idx := range []int{0, -1, 5, 999} {
		if got := deriveStepCaption(repro, idx); got != "" {
			t.Fatalf("步骤号 %d 应返回空串，得到 %q", idx, got)
		}
	}
	if got := deriveStepCaption(nil, 1); got != "" {
		t.Fatalf("缺省 reproduction 应返回空串，得到 %q", got)
	}
	if got := deriveStepCaption(json.RawMessage(`{bad`), 1); got != "" {
		t.Fatalf("非法 reproduction 应返回空串，得到 %q", got)
	}
}

func TestReproStepIndexMappingAndIntegrity(t *testing.T) {
	s, f, req := trafficEvidenceServer(t)
	seed := func(id, method, target string) {
		t.Helper()
		if _, err := s.m.traffic.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path) VALUES(?,1,'evidence.local',?,?,'http://evidence.local'||?,200,'text/plain',0,2,'')`, id, method, target, target); err != nil {
			t.Fatal(err)
		}
		if _, err := s.m.traffic.DB().Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body) VALUES(?,?,?,?,?)`, id, method+" "+target+" HTTP/1.1\nHost: evidence.local\n", "HTTP/1.1 200 OK\n", []byte{}, []byte("ok")); err != nil {
			t.Fatal(err)
		}
	}
	seed("step-a", "GET", "/api/order/42")
	seed("step-b", "POST", "/api/login")
	base := fmt.Sprintf("/api/exploration/findings/%d/traffic", f.FindingID)
	repro := `{"steps":[
		{"request":"GET /api/order/42 HTTP/1.1\r\nHost: evidence.local\r\n\r\n","proves":"越权读取订单\n细节"},
		{"request":"POST /api/login HTTP/1.1\r\nHost: evidence.local\r\n\r\n","expected":"登录响应"}
	]}`
	if err := s.m.pg.SetFindingReproduction(f.FindingID, json.RawMessage(repro)); err != nil {
		t.Fatal(err)
	}
	w := req("POST", base, `{"traffic_refs":[{"traffic_id":"step-a","role":"proof","step_index":1},{"traffic_id":"step-b","role":"supporting","step_index":2}]}`)
	if w.Code != 200 {
		t.Fatalf("bind with step_index: %d %s", w.Code, w.Body)
	}
	var list db.FindingTraffic
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Bindings) != 2 {
		t.Fatalf("bindings: %+v %v", list, err)
	}
	if list.Bindings[0].StepIndex != 1 || list.Bindings[1].StepIndex != 2 {
		t.Fatalf("step_index 未按显式编号落库: %+v", list.Bindings)
	}
	// 复现步骤数=2：step_index=3 越界必拒。
	w = req("PATCH", fmt.Sprintf("%s/%d", base, list.Bindings[0].ID), fmt.Sprintf(`{"version":%d,"step_index":3}`, list.Version))
	if w.Code != 422 {
		t.Fatalf("越界 step_index 应 422: %d %s", w.Code, w.Body)
	}
	// 绑定 step_index 映射到同一步骤重复：必拒。
	w = req("PATCH", fmt.Sprintf("%s/%d", base, list.Bindings[1].ID), fmt.Sprintf(`{"version":%d,"step_index":1}`, list.Version))
	if w.Code != 422 {
		t.Fatalf("重复步骤映射应 422: %d %s", w.Code, w.Body)
	}
	// 0 = 存量兼容（清除映射），且乐观锁 version 生效。
	before, err := s.m.pg.GetFinding(f.FindingID)
	if err != nil || before == nil {
		t.Fatalf("before: %+v %v", before, err)
	}
	w = req("GET", base, "")
	if w.Code != 200 {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	var resp struct {
		db.FindingTraffic
		ReproBindingChecks []db.ReproBindingCheck `json:"repro_binding_checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.ReproBindingChecks) == 0 {
		t.Fatal("get 应返回只读 repro_binding_checks")
	}
	for _, c := range resp.ReproBindingChecks {
		switch c.Code {
		case db.ReproBindingMatched, db.ReproBindingMismatch, db.ReproBindingNA:
		default:
			t.Fatalf("未知标注码: %+v", c)
		}
	}
	after, err := s.m.pg.GetFinding(f.FindingID)
	if err != nil || after == nil {
		t.Fatalf("after: %+v %v", after, err)
	}
	if after.Status != before.Status || after.EvidenceStatus != before.EvidenceStatus ||
		after.EvidenceVersion != before.EvidenceVersion || after.EvidenceLevel != before.EvidenceLevel {
		t.Fatalf("只读标注改变了 finding 状态/证据态: before=%+v after=%+v", before, after)
	}
	w = req("PATCH", fmt.Sprintf("%s/%d", base, list.Bindings[1].ID), fmt.Sprintf(`{"version":%d,"step_index":0,"note":"legacy"}`, resp.Version))
	if w.Code != 200 {
		t.Fatalf("step_index=0 兼容失败: %d %s", w.Code, w.Body)
	}
	var updated db.FindingTraffic
	if err := json.Unmarshal(w.Body.Bytes(), &updated); err != nil {
		t.Fatal(err)
	}
	for _, b := range updated.Bindings {
		if b.ID == list.Bindings[1].ID && (b.StepIndex != 0 || b.Note != "legacy") {
			t.Fatalf("step_index=0 与 note 更新失败: %+v", b)
		}
	}
	// 旧 version 必被乐观锁拒绝。
	w = req("PATCH", fmt.Sprintf("%s/%d", base, list.Bindings[0].ID), fmt.Sprintf(`{"version":%d,"step_index":0}`, list.Version))
	if w.Code != 409 {
		t.Fatalf("旧 version 应 409: %d %s", w.Code, w.Body)
	}
	// 跨 finding：第二个漏洞的绑定 ID 不能通过第一个漏洞的端点修改。
	var ownerTask, expID int64
	if err := s.m.pg.QueryRow(`SELECT f.task_id, t.exploration_id FROM findings f JOIN tasks t ON t.id=f.task_id WHERE f.id=$1`, f.FindingID).Scan(&ownerTask, &expID); err != nil {
		t.Fatal(err)
	}
	f2, err := s.evidenceStore().Record(context.Background(), db.RecordFindingInput{
		TaskID: ownerTask, ExplorationID: expID, Worker: "test",
		VulnClass: "TEST", Name: "Other finding", Severity: "low", Summary: "other", Evidence: "e",
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.traffic.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path) VALUES('step-c',1,'evidence.local','GET','/api/order/7','http://evidence.local/api/order/7',200,'text/plain',0,2,'')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.m.traffic.DB().Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body) VALUES('step-c','GET /api/order/7 HTTP/1.1','HTTP/1.1 200 OK',?,?)`, []byte{}, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	w = req("POST", fmt.Sprintf("/api/exploration/findings/%d/traffic", f2.FindingID), `{"traffic_refs":[{"traffic_id":"step-c","role":"proof"}]}`)
	if w.Code != 200 {
		t.Fatalf("bind f2: %d %s", w.Code, w.Body)
	}
	var list2 db.FindingTraffic
	if err := json.Unmarshal(w.Body.Bytes(), &list2); err != nil || len(list2.Bindings) != 1 {
		t.Fatalf("f2 bindings: %+v %v", list2, err)
	}
	w = req("PATCH", fmt.Sprintf("%s/%d", base, list2.Bindings[0].ID), fmt.Sprintf(`{"version":%d,"step_index":1}`, updated.Version))
	if w.Code != 404 {
		t.Fatalf("跨 finding 绑定 ID 应 404: %d %s", w.Code, w.Body)
	}
	// reproduction.steps[].binding_ids 引用跨 finding 的绑定 ID：必拒。
	crossRepro := fmt.Sprintf(`{"steps":[{"request":"GET /api/order/42 HTTP/1.1","binding_ids":["%d"]}]}`, list2.Bindings[0].ID)
	// binding_ids 是引用完整性校验的只读输入，不经 ValidateReproduction 写入。
	if _, err := s.m.pg.Exec(`UPDATE findings SET reproduction=$1::jsonb WHERE id=$2`, crossRepro, f.FindingID); err != nil {
		t.Fatal(err)
	}
	w = req("PATCH", fmt.Sprintf("%s/%d", base, list.Bindings[0].ID), fmt.Sprintf(`{"version":%d,"step_index":1}`, updated.Version))
	if w.Code != 422 {
		t.Fatalf("reproduction 跨 finding 引用应 422: %d %s", w.Code, w.Body)
	}
}

func TestAttachmentCaptionDerivationAndHumanEdit(t *testing.T) {
	s, f, _ := trafficEvidenceServer(t)
	repro := `{"steps":[{"proves":"步骤证明首行\n细节","expected":"预期文案"}]}`
	if err := s.m.pg.SetFindingReproduction(f.FindingID, json.RawMessage(repro)); err != nil {
		t.Fatal(err)
	}
	images := s.renderStore()
	hash, err := images.Save(png1x1(t))
	if err != nil {
		t.Fatal(err)
	}
	att := &db.FindingAttachment{FindingID: f.FindingID, Name: "proof.pdf"}
	// 默认自动文案（未人工编辑）→ 由步骤文案派生替换。
	defaultSummary := "附件 proof.pdf 第 1 页"
	id1, err := s.m.pg.InsertRenderImage(db.InsertRenderImageInput{
		FindingID: f.FindingID, Kind: db.RenderImageAttachmentPage,
		Summary: defaultSummary, Hash: hash, Width: 1, Height: 1, Size: 1, Page: 1, SourceName: att.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	// 人工编辑过的图注 → 不被覆盖。
	id2, err := s.m.pg.InsertRenderImage(db.InsertRenderImageInput{
		FindingID: f.FindingID, Kind: db.RenderImageAttachmentPage,
		Summary: "人工标注的图注", Hash: hash, Width: 1, Height: 1, Size: 1, Page: 2, SourceName: att.Name,
	})
	if err != nil {
		t.Fatal(err)
	}
	pages := []attachment.ConvertedPage{{Page: 1, ImageID: id1}, {Page: 2, ImageID: id2}}
	s.applyAttachmentCaption(att, pages, "", 1)
	img1, err := s.m.pg.GetRenderImage(id1)
	if err != nil || img1.Summary != "步骤1：步骤证明首行" {
		t.Fatalf("空 caption 应确定性派生，得到 %+v %v", img1, err)
	}
	img2, err := s.m.pg.GetRenderImage(id2)
	if err != nil || img2.Summary != "人工标注的图注" {
		t.Fatalf("人工编辑的图注不得覆盖，得到 %+v %v", img2, err)
	}
	// 显式 caption 写入新上传的默认文案页；同样不覆盖人工编辑值。
	id3, err := s.m.pg.InsertRenderImage(db.InsertRenderImageInput{
		FindingID: f.FindingID, Kind: db.RenderImageAttachmentPage,
		Summary: defaultSummary, Hash: hash, Width: 1, Height: 1, Size: 1, Page: 1, SourceName: "fresh.pdf",
	})
	if err != nil {
		t.Fatal(err)
	}
	s.applyAttachmentCaption(att, []attachment.ConvertedPage{{Page: 1, ImageID: id3}}, "人工上传标题\n第二行", 1)
	img1, _ = s.m.pg.GetRenderImage(id3)
	if img1.Summary != "人工上传标题\n第二行" {
		t.Fatalf("显式 caption 应生效，得到 %q", img1.Summary)
	}
	img2, _ = s.m.pg.GetRenderImage(id2)
	if img2.Summary != "人工标注的图注" {
		t.Fatalf("人工编辑的图注仍不得覆盖，得到 %q", img2.Summary)
	}
}

func png1x1(t *testing.T) []byte {
	t.Helper()
	// 最小合法 PNG（1x1）；仅用于 render_images 索引夹具。
	return []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
		0x89, 0x00, 0x00, 0x00, 0x0a, 0x49, 0x44, 0x41,
		0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
		0x05, 0x00, 0x01, 0x0d, 0x0a, 0x2d, 0xb4, 0x00,
		0x00, 0x00, 0x00, 0x49, 0x45, 0x4e, 0x44, 0xae,
		0x42, 0x60, 0x82,
	}
}
