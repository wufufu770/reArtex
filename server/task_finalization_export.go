package server

// ARCH-3.3 任务终态渲染闭环（0.18.527 → 3.3）：
//
// 任务落终态（emitTaskTokenTotal 汇合点，四个终态落点 + 超时全覆盖）后，做一次
// 有界的 0 Token 确定性报告 / 证据包 / 无头渲染导出：
//   - 0 Token 优先：report / finding_docx / evidence / evidencebundle 全为纯 Go
//     确定性计算，不调用任何模型，不消耗主预算；
//   - 1.6 收尾缓冲约束：任务预算启用且 finalization 缓冲耗尽时跳过 PNG 渲染，
//     仍保留 0 Token 报告与证据包，并写明降级原因；
//   - renderpipeline 并发闸：PNG 渲染统一走 PlaywrightRenderer.RenderHTML
//     （renderSlots=3 + 16MiB PNG 帽 + playwrightguard 有界超时），并发满 /
//     无渲染器 / 渲染失败一律确定性降级并留痕，不影响终态落库；
//   - 按任务 + 终态原因去重：同一任务只生成一次，失败无重试入口，需人工重出面；
//   - ExportVetoResponses / amber 经验 / knowledge 提取既有行为完全不动。

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidencebundle"
	"github.com/Autumn-27/artex/renderpipeline"
	"github.com/Autumn-27/artex/report"
)

const (
	finalizationArtifactDir = "artifacts/task-finalization"
	// finalizationRenderTimeout 是终态 PNG 渲染的硬上界（不拖住终态收尾 goroutine）。
	finalizationRenderTimeout = 20 * time.Second
	// finalizationMaxArtifactBytes 限制单份导出产物大小，避免无界内存/磁盘放大。
	finalizationMaxArtifactBytes = 32 << 20
)

// finalizationExportOutcome 是一次终态导出的可观测结果（落 finalization.json）。
type finalizationExportOutcome struct {
	TaskID      string   `json:"task_id"`
	Reason      string   `json:"reason"`
	Generation  int      `json:"generation"`
	GeneratedAt string   `json:"generated_at"`
	PNG         bool     `json:"png"`
	Bundle      bool     `json:"bundle"`
	SkipReason  string   `json:"skip_reason"`
	ReportBytes int      `json:"report_bytes"`
	Files       []string `json:"files"`
}

// emitFinalizationExport 在终态汇合点触发一次有界导出；LoadOrStore 原子去重，
// 保证同一任务只生成一次（即使后续终态原因翻转也不重复生成）。
func (e *Engine) emitFinalizationExport(t *Task) {
	if e == nil || e.m == nil || e.m.pg == nil || t == nil {
		return
	}
	reason := strings.TrimSpace(e.m.TaskStatus(t.ID))
	if reason == "" {
		reason = "terminal"
	}
	if _, loaded := e.finalizationExports.LoadOrStore(t.ID, reason); loaded {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[finalization] task %s 终态导出 panic（不影响终态）: %v", t.ID, r)
		}
	}()
	e.runFinalizationExport(t, reason)
}

// runFinalizationExport 完成确定性 0 Token 报告 + 证据包 + 有界 PNG 渲染；
// 任何环节失败都记入 SkipReason 与活动播报，绝不返回错误打断终态主链。
func (e *Engine) runFinalizationExport(t *Task, reason string) finalizationExportOutcome {
	taskIDStr := t.ID
	_, ok := e.taskNumericID(t)
	outcome := finalizationExportOutcome{TaskID: taskIDStr, Reason: reason, Generation: 1}
	if !ok {
		outcome.SkipReason = "任务号非法，跳过终态导出"
		e.persistFinalizationOutcome(t, outcome)
		return outcome
	}
	s := e.vetoServer
	if s == nil || e.m.dir == "" {
		outcome.SkipReason = "server/数据目录未装配，跳过终态导出"
		e.persistFinalizationOutcome(t, outcome)
		return outcome
	}
	dir := filepath.Join(e.m.dir, finalizationArtifactDir, taskIDStr)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("[finalization] task %s 产物目录创建失败: %v", taskIDStr, err)
		outcome.SkipReason = "产物目录创建失败：" + err.Error()
		e.persistFinalizationOutcome(t, outcome)
		return outcome
	}
	export, err := e.m.pg.ListFindingsForExportResult(db.FindingFilter{TaskID: taskIDStr}, nil)
	if err != nil {
		outcome.SkipReason = "读取任务发现失败：" + err.Error()
		e.persistFinalizationOutcome(t, outcome)
		return outcome
	}
	fs := export.Findings
	now := report.ExportGeneratedAt(fs)
	outcome.GeneratedAt = now.Format("2006-01-02 15:04:05")
	var skips []string
	if export.Truncated {
		skips = append(skips, "发现数超导出上限（已按有界行数截断）")
	}

	// 冻结绑定版本并复制流量正文（与 GET /api/findings/export 同一实现，0 Token）。
	stage, err := os.MkdirTemp("", "artex-finalization-stage-")
	if err == nil {
		defer os.RemoveAll(stage)
		if err := s.evidenceStore().StageFindingsExport(context.Background(), fs, stage, true); err != nil {
			skips = append(skips, "证据版本冻结失败："+err.Error())
		}
	} else {
		skips = append(skips, "证据暂存目录创建失败："+err.Error())
	}

	files := make(map[string][]byte, 12)
	put := func(name string, data []byte) {
		if len(data) > finalizationMaxArtifactBytes {
			skips = append(skips, fmt.Sprintf("%s 超过单文件上限 %d 字节，跳过", name, finalizationMaxArtifactBytes))
			return
		}
		files[name] = data
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			skips = append(skips, fmt.Sprintf("%s 落盘失败：%v", name, err))
		} else {
			outcome.Files = append(outcome.Files, name)
		}
	}
	put("report.md", []byte(report.FindingsMarkdown(fs, now)))
	put("report.html", report.FindingsHTML(fs, now))
	put("report.doc", report.FindingsDoc(fs, now))
	put("report.pdf.html", report.FindingsPrintHTML(fs, now))
	put("findings.csv", report.FindingsCSV(fs))
	put("findings.txt", report.FindingsTXT(fs, now))
	if sarif, err := report.FindingsSARIF(fs, now); err != nil {
		skips = append(skips, "SARIF 渲染失败："+err.Error())
	} else {
		put("findings.sarif.json", sarif)
	}
	// 合并 pro docx（封面/复测/流量证据引用/修复路线图），纯 Go 零子进程。
	if docx, err := s.renderFindingsDocx(fs, now); err != nil {
		skips = append(skips, "DOCX 渲染失败："+err.Error())
	} else {
		put("report.docx", docx)
	}
	// 证据 zip（CRC + SHA-256 重读校验，沿用导出面单一实现）。
	if stage != "" {
		zipPath := filepath.Join(dir, "evidence.zip")
		if err := buildFindingsEvidenceZip(zipPath, fs, stage, now); err != nil {
			skips = append(skips, "证据包 ZIP 生成失败："+err.Error())
		} else if fi, serr := os.Stat(zipPath); serr != nil {
			skips = append(skips, "证据包 ZIP 回读失败："+serr.Error())
		} else if fi.Size() > 32<<20 {
			skips = append(skips, "证据包 ZIP 超过 32MiB 上限，跳过")
		} else if f, oerr := os.Open(zipPath); oerr != nil {
			skips = append(skips, "证据包 ZIP 回读失败："+oerr.Error())
		} else {
			body, rerr := io.ReadAll(io.LimitReader(f, 32<<20+1))
			f.Close()
			if rerr != nil || len(body) > 32<<20 {
				skips = append(skips, "证据包 ZIP 回读失败或超限")
			} else {
				put("evidence.zip", body)
			}
		}
	}
	for _, b := range files {
		outcome.ReportBytes += len(b)
	}

	// 1.6 finalization 缓冲约束：预算启用且专用 10% 缓冲已耗尽时不做 PNG 渲染，
	// 但 0 Token 报告与证据包照常产出（确定性降级，原因可观测）。
	renderAllowed := true
	snap, err := e.m.pg.TaskBudgetSnapshot(taskIDStr)
	if err != nil {
		renderAllowed = false
		skips = append(skips, "读取 finalization 缓冲失败："+err.Error())
	} else if snap.BudgetTokens > 0 && snap.RemainingBufferTokens <= 0 {
		renderAllowed = false
		skips = append(skips, "finalization 收尾缓冲已耗尽，跳过 PNG 渲染（0 Token 报告/证据包已生成）")
	}
	if renderAllowed {
		renderFn := e.finalizationRenderFn
		if renderFn == nil {
			renderFn = (&renderpipeline.PlaywrightRenderer{}).RenderHTML
		}
		rctx, cancel := context.WithTimeout(context.Background(), finalizationRenderTimeout)
		// 注意：RenderHTML 内部统一占 renderSlots=3 并发闸 + 16MiB PNG 帽。
		png, rerr := renderFn(rctx, report.FindingsPrintHTML(fs, now))
		cancel()
		if rerr != nil {
			skips = append(skips, finalizationRenderDegradeReason(rerr))
		} else {
			hash, serr := s.renderStore().Save(png)
			if serr != nil {
				skips = append(skips, "PNG 内容寻址落盘失败（不是合法 PNG）："+serr.Error())
			} else {
				put("report.png", png)
				outcome.PNG = true
				log.Printf("[finalization] task %s 终态 PNG 渲染落盘 hash=%s", taskIDStr, hash)
			}
		}
	}

	// Merkle + DSSE/HMAC 证据包签发（平台主密钥域分离子密钥，不下发 agent/DB/settings）。
	if len(fs) > 0 {
		key, kerr := finalizationBundleKey()
		if kerr != nil {
			skips = append(skips, "证据包未签发（签名密钥不可用）："+kerr.Error())
		} else {
			bundleDir := filepath.Join(dir, "bundle")
			b, cerr := evidencebundle.Create(fs[0].ID, files, key)
			if cerr != nil {
				skips = append(skips, "证据包签发失败："+cerr.Error())
			} else {
				defer os.RemoveAll(b.Dir) //nolint:errcheck
				if merr := os.MkdirAll(bundleDir, 0o700); merr != nil {
					skips = append(skips, "证据包目录创建失败："+merr.Error())
				} else {
					// 复制完整包（清单 + 签名 + 全部成员文件）到产物目录，
					// 使 artifacts/.../bundle 本身可用 evidencebundle -verify 独立验真。
					members := []string{evidencebundle.ManifestName, evidencebundle.SignatureName}
					for _, entry := range b.Manifest.Files {
						members = append(members, entry.Path)
					}
					copyErr := false
					for _, name := range members {
						data, rerr := os.ReadFile(filepath.Join(b.Dir, name))
						if rerr != nil {
							skips = append(skips, "证据包成员读取失败："+rerr.Error())
							copyErr = true
							break
						}
						dst := filepath.Join(bundleDir, filepath.FromSlash(name))
						if werr := os.MkdirAll(filepath.Dir(dst), 0o700); werr != nil {
							skips = append(skips, "证据包目录创建失败："+werr.Error())
							copyErr = true
							break
						}
						if werr := os.WriteFile(dst, data, 0o600); werr != nil {
							skips = append(skips, "证据包成员落盘失败："+werr.Error())
							copyErr = true
							break
						}
					}
					if !copyErr {
						if vrep, verr := evidencebundle.Verify(bundleDir, key); verr != nil || vrep == nil || !vrep.OK {
							skips = append(skips, "证据包验真失败（不声明签发成功）")
						} else {
							outcome.Bundle = true
						}
					}
				}
			}
		}
	} else {
		skips = append(skips, "无 finding，跳过证据包签发")
	}

	outcome.SkipReason = strings.Join(skips, "；")
	e.persistFinalizationOutcome(t, outcome)
	summary := fmt.Sprintf("【终态导出】reason=%s report_bytes=%d png=%t bundle=%t",
		reason, outcome.ReportBytes, outcome.PNG, outcome.Bundle)
	if outcome.SkipReason != "" {
		summary += "；降级：" + trunc(outcome.SkipReason, 300)
	}
	e.emitActivity(t, db.Activity{Worker: "system", Kind: "text", Summary: summary})
	if outcome.SkipReason != "" {
		log.Printf("[finalization] task %s 终态导出降级: %s", taskIDStr, outcome.SkipReason)
	}
	return outcome
}

// finalizationRenderDegradeReason 把渲染失败分成可观测的分型原因，
// 明确区分「并发闸满」「环境不可用」「执行失败」「超时」，绝不静默吞错。
func finalizationRenderDegradeReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, renderpipeline.ErrRendererBusy):
		return "PNG 未生成：渲染并发已满（renderSlots=3 上限，请稍后人工重出）"
	case errors.Is(err, renderpipeline.ErrRendererUnavailable):
		return "PNG 未生成：playwright 渲染器不可用（" + err.Error() + "）"
	case errors.Is(err, renderpipeline.ErrRenderFailed):
		return "PNG 未生成：渲染执行失败（" + err.Error() + "）"
	case errors.Is(err, context.DeadlineExceeded):
		return "PNG 未生成：渲染超时（有界截止时间 " + finalizationRenderTimeout.String() + "）"
	default:
		return "PNG 未生成：" + err.Error()
	}
}

// finalizationBundleKey 从平台主密钥域分离出证据包专用 HMAC 子密钥；
// 不新增密钥材料、不写入 DB/settings、不下发 agent，符合 evidencebundle TCB 边界。
func finalizationBundleKey() ([]byte, error) {
	master, err := config.MasterKey()
	if err != nil || len(master) < evidencebundle.MinKeyBytes {
		return nil, errors.New("未配置平台主密钥（ARTEX_MASTER_KEY_FILE）")
	}
	mac := hmac.New(sha256.New, master)
	_, _ = mac.Write([]byte(evidencebundle.SignatureDomain + "\x00platform-evidence-key"))
	return mac.Sum(nil), nil
}

// persistFinalizationOutcome 原子写 finalization.json，供观测与回归断言读取。
func (e *Engine) persistFinalizationOutcome(t *Task, outcome finalizationExportOutcome) {
	if e == nil || e.m == nil || e.m.dir == "" || t == nil {
		return
	}
	dir := filepath.Join(e.m.dir, finalizationArtifactDir, t.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("[finalization] task %s 留痕目录创建失败: %v", t.ID, err)
		return
	}
	body, err := json.MarshalIndent(outcome, "", "  ")
	if err != nil {
		log.Printf("[finalization] task %s 留痕序列化失败: %v", t.ID, err)
		return
	}
	tmp, err := os.CreateTemp(dir, ".finalization-*.json")
	if err != nil {
		log.Printf("[finalization] task %s 留痕临时文件创建失败: %v", t.ID, err)
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		log.Printf("[finalization] task %s 留痕写入失败: %v", t.ID, err)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		log.Printf("[finalization] task %s 留痕关闭失败: %v", t.ID, err)
		return
	}
	if err := os.Rename(tmpName, filepath.Join(dir, "finalization.json")); err != nil {
		os.Remove(tmpName)
		log.Printf("[finalization] task %s 留痕落定失败: %v", t.ID, err)
	}
}
