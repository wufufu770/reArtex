package server

// finding 附件端点（0.15.184 F-09）：multipart 上传 → 落盘/落库 → 异步转图
// （上传接口不等转换，转换带 120s 超时，失败记 convert_error 不删附件）。
// 路由沿用本仓 finding 前缀 /api/exploration/findings/{id}/attachments
// （卡面写的 /api/findings/{id} 与本仓 0.15.43 起的 finding 路由口径不符，
// 差异留档）；下载按数值 id（清洗过的名字仍可能有空格等 URL 不友好字符，
// id 更稳；按名 Resolve 在 attachment.Store 保留供工具链用）。
//
//   POST /api/exploration/findings/{id}/attachments            multipart 上传（field=file）
//   GET  /api/exploration/findings/{id}/attachments            列表（含转换状态+页图）
//   GET  /api/exploration/findings/{id}/attachments/{att_id}   取原附件字节
//   DELETE /api/exploration/findings/{id}/attachments/{att_id} 删附件（页图不删，证据链不断）
//   GET  /api/exploration/findings/{id}/attachments/pages/{image_id}  取页图 PNG

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/attachment"
	"github.com/Autumn-27/artex/db"
)

func (s *Server) registerFindingAttachments(mux *http.ServeMux) {
	base := "/api/exploration/findings/{id}/attachments"
	mux.HandleFunc("POST "+base, s.uploadFindingAttachment)
	mux.HandleFunc("GET "+base, s.listFindingAttachments)
	mux.HandleFunc("GET "+base+"/{att_id}", s.getFindingAttachment)
	mux.HandleFunc("DELETE "+base+"/{att_id}", s.deleteFindingAttachment)
	mux.HandleFunc("GET "+base+"/pages/{image_id}", s.getFindingAttachmentPage)
}

// attachmentStore 附件存取（数据目录下 attachments/，与 evidence/ 同级）。
func (s *Server) attachmentStore() *attachment.Store {
	return attachment.New(s.m.pg, filepath.Join(s.m.dir, "attachments"))
}

// convertPipeline 附件转图流水线（复用 F-08 renderstore 与 render_images）。
func (s *Server) convertPipeline() *attachment.Pipeline {
	return &attachment.Pipeline{
		Store:  s.attachmentStore(),
		Images: s.renderStore(),
	}
}

// uploadFindingAttachment multipart 上传：类型 allowlist / 文件名清洗 / 配额
// 在 attachment.Store.Save 强制（错误类型映射 415/413/409/400）；入库成功即
// 200，转换异步（不等）。单请求体硬上限 50MB+1MB（multipart 开销）：
// ParseMultipartForm 的 maxMemory 只限内存驻留、超出部分落临时盘，故先用
// http.MaxBytesReader 截断整个 body，超限返回 413。
func (s *Server) uploadFindingAttachment(w http.ResponseWriter, r *http.Request) {
	id, ok := s.findingTrafficAccess(w, r, true)
	if !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, attachment.MaxFileSizeDefault+1<<20)
	if err := r.ParseMultipartForm(attachment.MaxFileSizeDefault + 1<<20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "上传请求体超过 50MB 上限")
			return
		}
		writeErr(w, 400, "multipart 解析失败（或超 50MB）: "+err.Error())
		return
	}
	// W4b / §3.1 发现 3b：先占进程级转换名额（有界缓冲 4），饱和即 503
	// 明确拒绝，不落库半截附件；名额在异步转换 goroutine 结束后归还。
	releaseConvert, err := attachment.AcquireConvertSlot()
	if err != nil {
		writeErr(w, http.StatusServiceUnavailable, attachment.ErrConverterBusy.Error())
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		releaseConvert()
		writeErr(w, 400, "缺少 file 字段")
		return
	}
	defer file.Close()
	att, err := s.attachmentStore().Save(r.Context(), id, header.Filename, file)
	if err != nil {
		releaseConvert()
		switch {
		case errors.Is(err, attachment.ErrTypeNotAllowed):
			writeErr(w, http.StatusUnsupportedMediaType, err.Error())
		case errors.Is(err, attachment.ErrTooLarge), errors.Is(err, attachment.ErrQuotaExceeded):
			writeErr(w, http.StatusRequestEntityTooLarge, err.Error())
		case errors.Is(err, attachment.ErrBadName):
			writeErr(w, 400, err.Error())
		case errors.Is(err, attachment.ErrDuplicateName):
			writeErr(w, http.StatusConflict, err.Error())
		default:
			writeErr(w, 500, err.Error())
		}
		return
	}
	// REPRO-CAPTION-1：图注可由上传者显式给出；留空时从对应复现步骤确定性派生（零 LLM）。
	caption := strings.TrimSpace(r.FormValue("caption"))
	stepIndex, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("step_index")))
	if stepIndex < 0 || stepIndex > db.MaxReproSteps {
		stepIndex = 0
	}
	// 异步转图：上传接口立即返回；转换失败只改状态行（fail-visible），不影响
	// 本次 200（原附件已落库——「转换失败时原附件仍保留、错误可见」）。
	// 用独立 context 不挂请求生命周期（请求早已返回）；120s 上限由 Pipeline
	// 兜底，Server 关闭时不追杀在途转换（短任务，跑完即止）。
	s.attWG.Add(1)
	go func() {
		defer serverRecover("finding_attachments")()
		defer s.attWG.Done()
		defer releaseConvert()
		pages, _ := s.convertPipeline().ConvertAttachment(context.Background(), att)
		s.applyAttachmentCaption(att, pages, caption, stepIndex)
	}()
	writeJSON(w, 200, att)
}

// applyAttachmentCaption 给新生成的附件页图写图注：显式 caption 优先，否则
// 从 reproduction 对应步骤派生。只改仍为默认自动文案或空文案的页图，人工编辑过
// 的 summary 绝不覆盖。
func (s *Server) applyAttachmentCaption(att *db.FindingAttachment, pages []attachment.ConvertedPage, caption string, stepIndex int) {
	if att == nil || len(pages) == 0 {
		return
	}
	derived := caption
	if derived == "" {
		derived = deriveStepCaption(s.findingReproduction(context.Background(), att.FindingID), stepIndex)
	}
	if derived == "" {
		return
	}
	for _, page := range pages {
		img, err := s.m.pg.GetRenderImage(page.ImageID)
		if err != nil || img.FindingID != att.FindingID {
			continue
		}
		current := strings.TrimSpace(img.Summary)
		autoDefault := fmt.Sprintf("附件 %s 第 %d 页", att.Name, page.Page)
		if current != "" && current != autoDefault {
			continue // 人工编辑过的值不被覆盖
		}
		if _, err := s.m.pg.Exec(`UPDATE render_images SET summary=$1 WHERE id=$2 AND finding_id=$3`, derived, page.ImageID, att.FindingID); err != nil {
			// 图注同步是旁路，失败不中断上传/转换主流程，但必须留痕。
			log.Printf("[finding-attachments] 图注同步失败 finding_id=%d attachment=%s page=%d image_id=%d: %v",
				att.FindingID, att.Name, page.Page, page.ImageID, err)
		}
	}
}

// findingAttachmentView 列表视图：附件行 + 页图清单（页码/图 id/hash）。
type findingAttachmentView struct {
	db.FindingAttachment
	Pages []db.RenderImage `json:"pages"`
}

func (s *Server) listFindingAttachments(w http.ResponseWriter, r *http.Request) {
	id, ok := s.findingTrafficAccess(w, r, false)
	if !ok {
		return
	}
	atts, err := s.m.pg.ListFindingAttachments(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out := make([]findingAttachmentView, 0, len(atts))
	for i := range atts {
		v := findingAttachmentView{FindingAttachment: atts[i]}
		if pages, err := s.m.pg.ListAttachmentPagesForAttachment(id, atts[i].Name); err == nil {
			v.Pages = pages
		}
		out = append(out, v)
	}
	writeJSON(w, 200, out)
}

// getFindingAttachment 取原附件字节（Content-Disposition 带清洗后的名字）。
func (s *Server) getFindingAttachment(w http.ResponseWriter, r *http.Request) {
	id, ok := s.findingTrafficAccess(w, r, false)
	if !ok {
		return
	}
	attID, err := strconv.ParseInt(r.PathValue("att_id"), 10, 64)
	if err != nil || attID <= 0 {
		writeErr(w, 400, "invalid attachment id")
		return
	}
	att, err := s.m.pg.GetFindingAttachment(id, attID)
	if err != nil {
		writeErr(w, 404, "附件不存在")
		return
	}
	path, _, err := s.attachmentStore().Resolve(r.Context(), id, att.Name)
	if err != nil {
		writeErr(w, 404, "附件字节缺失")
		return
	}
	http.ServeFile(w, r, path)
}

// deleteFindingAttachment 删附件行+字节；页图不动（证据链不断——卡面验收）。
func (s *Server) deleteFindingAttachment(w http.ResponseWriter, r *http.Request) {
	id, ok := s.findingTrafficAccess(w, r, true)
	if !ok {
		return
	}
	attID, err := strconv.ParseInt(r.PathValue("att_id"), 10, 64)
	if err != nil || attID <= 0 {
		writeErr(w, 400, "invalid attachment id")
		return
	}
	if err := s.attachmentStore().Delete(r.Context(), id, attID); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// getFindingAttachmentPage 取页图 PNG（kind=attachment_page，归属必须吻合）。
func (s *Server) getFindingAttachmentPage(w http.ResponseWriter, r *http.Request) {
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
	if err != nil || img.FindingID != id || img.Kind != db.RenderImageAttachmentPage {
		writeErr(w, 404, "页图不存在")
		return
	}
	png, err := s.renderStore().ReadAll(img.Hash)
	if err != nil {
		writeErr(w, 500, "页图字节缺失: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Content-Length", strconv.Itoa(len(png)))
	_, _ = w.Write(png)
}

// attachConvertWait 测试口：等待在途异步转换收尾（生产路径不用）。
func (s *Server) attachConvertWait() { s.attWG.Wait() }
