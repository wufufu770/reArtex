package server

// 红框标注端点（0.15.183 F-08）：对 finding 已绑定的流量快照出标注图。
//
// 来源纪律（E-03 的延伸）：标注对象只能是「已绑定到该 finding 的快照」，报文
// 原文从快照读（head 列 + evidence.Store.OpenBody）——请求体里不收任何报文
// 文本，杜绝「标注意图」与「证据原文」两张皮。写入面走 findingTrafficAccess
// （继承漏洞只读，同流量绑定口径）。渲染失败/渲染器不可用是明确错误（422/
// 503），不出空白图假装成功。
//
// 端点：
//   POST /api/exploration/findings/{id}/annotate                出图并入库
//   GET  /api/exploration/findings/{id}/annotations             列已入库标注图
//   GET  /api/exploration/findings/{id}/annotations/{image_id}  下载 PNG

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/annotate"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderpipeline"
	"github.com/Autumn-27/artex/renderstore"
)

// annotateBodyCap 标注用报文截断上限：渲染尺寸与 playwright 负担的护栏
// （超长报文截尾出图，图题注明截断——内容完整性以快照下载为准）。
const annotateBodyCap = 512 << 10

// annotateWireItem 是 API 线上的扁平标注形状：side 缺省继承请求级 side，
// from/to、text、json 三选一。转成 annotate.Annotation（嵌套 Selector）后才
// 进管线——包内纯逻辑保持单一形状，线上形状面向调用方（扁平更好写）。
type annotateWireItem struct {
	Side string `json:"side,omitempty"`
	From *int   `json:"from,omitempty"`
	To   *int   `json:"to,omitempty"`
	Text string `json:"text,omitempty"`
	JSON string `json:"json,omitempty"`
}

func (it annotateWireItem) toAnnotation(fallback annotate.Side) (annotate.Annotation, error) {
	side := fallback
	if strings.TrimSpace(it.Side) != "" {
		side = annotate.Side(strings.TrimSpace(it.Side))
	}
	if side != fallback {
		return annotate.Annotation{}, fmt.Errorf("标注 side %q 与请求 side %q 不一致（一面一图）",
			string(side), string(fallback))
	}
	return annotate.Annotation{Side: side, Selector: annotate.Selector{
		From: it.From, To: it.To, Text: it.Text, JSON: it.JSON,
	}}, nil
}

// annotateReq 出图请求。snapshot_id 必须已绑定到该 finding；annotations 每条
// 的 side 也必须与本请求 side 一致（一面一图）。
type annotateReq struct {
	SnapshotID  string             `json:"snapshot_id"`
	Side        string             `json:"side"`
	Summary     string             `json:"summary"`
	StepIndex   int                `json:"step_index"`
	Annotations []annotateWireItem `json:"annotations"`
}

// maxStepCaptionRunes 是确定性派生图注的总长度上限（含「步骤N：」前缀）。
const maxStepCaptionRunes = 120

// findingReproduction 读取 finding 的结构化复现配方（只读，不参与任何门控）。
func (s *Server) findingReproduction(ctx context.Context, id int64) json.RawMessage {
	if err := s.m.pg.EnsureFindingReproductionSchema(); err != nil {
		return nil
	}
	var repro []byte
	if err := s.m.pg.QueryRow(`SELECT reproduction FROM findings WHERE id=$1`, id).Scan(&repro); err != nil {
		return nil
	}
	return json.RawMessage(repro)
}

// deriveStepCaption 从 reproduction 的第 stepIndex（1 基）步确定性派生图注：
// 取 proves（空则 expected）首行，去换行、限 ≤120 rune，格式「步骤N：<文案>」。
// 无 reproduction、步骤号越界或文案为空时返回 ""；纯函数、零 LLM。
func deriveStepCaption(repro json.RawMessage, stepIndex int) string {
	if stepIndex <= 0 || len(repro) == 0 {
		return ""
	}
	var doc struct {
		Steps []struct {
			Expected string `json:"expected"`
			Proves   string `json:"proves"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(repro, &doc); err != nil || stepIndex > len(doc.Steps) {
		return ""
	}
	step := doc.Steps[stepIndex-1]
	text := strings.TrimSpace(step.Proves)
	if text == "" {
		text = strings.TrimSpace(step.Expected)
	}
	// 取首行并清除换行/回车，保证图注单行。
	text = strings.SplitN(strings.ReplaceAll(text, "\r", "\n"), "\n", 2)[0]
	text = strings.TrimSpace(strings.ReplaceAll(text, "\n", ""))
	if text == "" {
		return ""
	}
	prefix := fmt.Sprintf("步骤%d：", stepIndex)
	budget := maxStepCaptionRunes - len([]rune(prefix))
	runes := []rune(text)
	if len(runes) > budget {
		text = strings.TrimSpace(string(runes[:budget]))
	}
	if text == "" {
		return ""
	}
	return prefix + text
}

func (s *Server) registerFindingAnnotate(mux *http.ServeMux) {
	base := "/api/exploration/findings/{id}"
	mux.HandleFunc("POST "+base+"/annotate", s.annotateFinding)
	mux.HandleFunc("GET "+base+"/annotations", s.listFindingAnnotations)
	mux.HandleFunc("GET "+base+"/annotations/{image_id}", s.getFindingAnnotationImage)
}

// renderStore 渲染图存取（数据目录下 render-images/，与 evidence/ 同级）。
func (s *Server) renderStore() *renderstore.Store {
	return renderstore.New(filepath.Join(s.m.dir, "render-images"))
}

// annotateMessage 读某一面完整报文（head + "\n\n" + body，body 截到
// annotateBodyCap）。与 finding_traffic_export.go 的拼装口径一致。
func annotateMessage(snap db.TrafficEvidenceSnapshot, side string, body []byte) string {
	head := snap.RespHead
	if side == "request" {
		head = snap.ReqHead
	}
	return strings.TrimRight(head, "\r\n") + "\n\n" + string(body)
}

func (s *Server) annotateFinding(w http.ResponseWriter, r *http.Request) {
	id, ok := s.findingTrafficAccess(w, r, true)
	if !ok {
		return
	}
	var body annotateReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&body); err != nil {
		writeErr(w, 400, "invalid body")
		return
	}
	side := annotate.Side(strings.TrimSpace(body.Side))
	if !side.Valid() {
		writeErr(w, 400, "side 必须是 request|response")
		return
	}
	if strings.TrimSpace(body.SnapshotID) == "" {
		writeErr(w, 400, "snapshot_id 必填")
		return
	}
	anns := make([]annotate.Annotation, 0, len(body.Annotations))
	for i, item := range body.Annotations {
		a, err := item.toAnnotation(side)
		if err != nil {
			writeErr(w, 400, fmt.Sprintf("第 %d 条标注: %v", i+1, err))
			return
		}
		anns = append(anns, a)
	}
	// 只允许标注已绑定快照：绑定表即白名单（含继承/来源校验已在上游做）。
	tr, err := s.m.pg.GetFindingTraffic(r.Context(), id)
	if err != nil {
		evidenceError(w, err)
		return
	}
	var snap *db.TrafficEvidenceSnapshot
	boundStep := 0
	for _, bd := range tr.Bindings {
		if bd.Snapshot.ID == body.SnapshotID {
			snap = &bd.Snapshot
			boundStep = bd.StepIndex
			break
		}
	}
	if snap == nil {
		writeErr(w, 409, "快照未绑定到该发现——标注只能基于已绑定流量")
		return
	}
	// REPRO-CAPTION-1：空 caption 时从复现步骤确定性派生，人工填写的值不被覆盖。
	summary := strings.TrimSpace(body.Summary)
	if summary == "" {
		stepIndex := body.StepIndex
		if stepIndex <= 0 {
			stepIndex = boundStep
		}
		summary = deriveStepCaption(s.findingReproduction(r.Context(), id), stepIndex)
	}
	sideStr := string(side)
	f, _, err := s.evidenceStore().OpenBody(*snap, sideStr)
	if err != nil {
		evidenceError(w, err)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(f, annotateBodyCap))
	f.Close()
	if err != nil {
		evidenceError(w, err)
		return
	}
	outcome, err := (&renderpipeline.Pipeline{
		R:     &renderpipeline.PlaywrightRenderer{},
		Store: s.renderStore(),
		DB:    s.m.pg,
	}).AnnotateAndStore(r.Context(), id, side,
		annotateMessage(*snap, sideStr, raw), anns,
		summary, body.SnapshotID)
	if err != nil {
		if errors.Is(err, renderpipeline.ErrRendererBusy) {
			writeErr(w, http.StatusServiceUnavailable, "渲染并发已满，请稍后重试")
			return
		}
		if errors.Is(err, renderpipeline.ErrRendererUnavailable) {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
		if errors.Is(err, renderpipeline.ErrRenderFailed) {
			writeErr(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		writeErr(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, outcome)
}

// listFindingAnnotations 列该 finding 的标注图索引（不含字节）。
func (s *Server) listFindingAnnotations(w http.ResponseWriter, r *http.Request) {
	id, ok := s.findingTrafficAccess(w, r, false)
	if !ok {
		return
	}
	imgs, err := s.m.pg.ListRenderImagesForFinding(id, db.RenderImageAnnotation)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if imgs == nil {
		imgs = []db.RenderImage{}
	}
	writeJSON(w, 200, imgs)
}

// getFindingAnnotationImage 下载单张标注图 PNG（finding 归属必须吻合——
// 跨 finding 拿图按 404 处理，不泄露存在性）。
func (s *Server) getFindingAnnotationImage(w http.ResponseWriter, r *http.Request) {
	id, ok := s.findingTrafficAccess(w, r, false)
	if !ok {
		return
	}
	imgID, err := strconv.ParseInt(r.PathValue("image_id"), 10, 64)
	if err != nil || imgID <= 0 {
		writeErr(w, 400, "invalid image id")
		return
	}
	img, err := s.m.pg.GetRenderImage(imgID)
	if err != nil {
		writeErr(w, 404, "标注图不存在")
		return
	}
	if img.FindingID != id || img.Kind != db.RenderImageAnnotation {
		writeErr(w, 404, "标注图不存在")
		return
	}
	png, err := s.renderStore().ReadAll(img.Hash)
	if err != nil {
		writeErr(w, 500, "标注图字节缺失: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(png)))
	_, _ = w.Write(png)
}
