package attachment

// 附件自动转图流水线（0.15.184 F-09）。工具链选型按卡面附录 N-11 的口径：
// **不写死未装的工具**——
//   - PDF → 图片：pdftoppm（poppler-utils），本机/镜像已有，真实启用；
//   - Word/Excel/PPT → PDF：LibreOffice headless（soffice），部署镜像未装，
//     运行时探测，缺 = ErrConverterUnavailable（可区分错误，绝不静默跳过），
//     选型决策（装进镜像 or 换纯 Go）留人工裁决，接口已定死换后端零改动；
//   - 截图（PNG/JPEG）：直接入库，只做结构校验（尺寸可解析）；缩略图归前端
//     （零新依赖裁决——后端出多套尺寸是又一个转换链，不值得）。
//
// 全程只做静态转换：不打开宏、不执行文档内脚本、不出网。转换在调用方给的
// context（超时）内执行，超时/失败返回错误，原附件与状态行保留、错误可见。

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderstore"
)

// ErrConverterUnavailable 转换器后端不可用（未安装）——可区分错误，端点按
// 状态呈现「工具未装」而不是「文件坏了」。
var ErrConverterUnavailable = errors.New("转换器后端不可用")

// ErrImageTooLarge 图片解码/出图超过资源上限（解码炸弹或超大 PDF 防护）。
var ErrImageTooLarge = errors.New("图片像素或体积超限")

// ErrConverterBusy 进程级上传转换并发闸饱和（暂时不可用，上传端点按 503 拒绝）。
var ErrConverterBusy = errors.New("附件转换并发已满，请稍后重试")

// 进程级转换并发闸（W4b / §3.1 发现 3b）：跨请求新建的 Pipeline 共用，
// 防止异步 go ConvertAttachment 无限并发 fork pdftoppm/soffice 并同时持有页图。
const maxConcurrentConversions = 4

var convertSlots = make(chan struct{}, maxConcurrentConversions)

// AcquireConvertSlot 非阻塞申请一个转换名额，返回幂等释放函数。
// 满则返回 ErrConverterBusy；调用方在转换 goroutine 内 defer release() 归还。
func AcquireConvertSlot() (func(), error) {
	select {
	case convertSlots <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-convertSlots }) }, nil
	default:
		return nil, ErrConverterBusy
	}
}

// readPNGCapped 先 Stat 拒绝超限文件，再以 LimitReader 读 limit+1 字节兜住
// Stat 与 Read 之间文件变大；绝不无界 os.ReadFile 一整份页图。
func readPNGCapped(path string, limit int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > limit {
		return nil, fmt.Errorf("%w：文件 %d 字节超过上限 %d", ErrImageTooLarge, info.Size(), limit)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%w：文件超过上限 %d 字节", ErrImageTooLarge, limit)
	}
	return b, nil
}

// readPNGHeader 只读 PNG 头部 24 字节解析 IHDR 尺寸，整份页图不必入内存。
func readPNGHeader(path string) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	var head [24]byte
	if _, err := io.ReadFull(io.LimitReader(f, 24), head[:]); err != nil {
		return 0, 0, err
	}
	return renderstore.PNGDimensions(head[:])
}

// ConvertTimeoutDefault 单附件转换超时（卡面默认 120 秒；超时记失败不阻塞
// 上传——异步化由调用方负责）。
const ConvertTimeoutDefault = 120 * time.Second

// 转换资源上限（P1-9）：先校验头信息/页数再分配解码缓冲或启动出图，
// 防「极小字节声明巨大像素」的解码炸弹与批量出图耗尽内存/磁盘。
const (
	maxImagePixels      = 16_000_000 // 单图 16MP（解码后 RGBA ≈ 64MB）
	maxImageDimension   = 8192       // 单边上限
	maxPageBytes        = 32 << 20   // 单页 PNG 上限 32MB
	maxTotalOutputBytes = 128 << 20  // 单次转换页图总量上限 128MB
	maxPDFPages         = 50         // PDF 转换页数上限
)

// checkImageLimits 统一校验单图尺寸与字节体积（PNG IHDR / JPEG DecodeConfig 后调用）。
func checkImageLimits(w, h int, size int64) error {
	if w <= 0 || h <= 0 {
		return fmt.Errorf("图片尺寸非法：%dx%d", w, h)
	}
	if w > maxImageDimension || h > maxImageDimension || int64(w)*int64(h) > maxImagePixels {
		return fmt.Errorf("%w：%dx%d 超过上限（单边 %d px / 总像素 %d）",
			ErrImageTooLarge, w, h, maxImageDimension, maxImagePixels)
	}
	if size > maxPageBytes {
		return fmt.Errorf("%w：单图 %d 字节超过上限 %d", ErrImageTooLarge, size, maxPageBytes)
	}
	return nil
}

// Converter 是单类附件的转换器：输入源文件路径，输出每页一张 PNG 的路径列表
// （页序 1 基）。实现不写死命令：pdftoppm / soffice / 纯 Go 后端都实现同一
// 接口，运行时探测选择；未安装的后端返回 ErrConverterUnavailable。
type Converter interface {
	Convert(ctx context.Context, src, outDir string) ([]string, error)
	Kind() string // "pdf" | "word" | "excel" | "ppt" | "image"
}

// Pipeline 组装转换流水线：附件存取 + 图片库 + 转换器。DB/Store/Images 都
// 必填（复用 F-08 renderstore 与 render_images 表，kind='attachment_page'）。
type Pipeline struct {
	Store    *Store
	Images   *renderstore.Store
	Timeout  time.Duration // 零值 = ConvertTimeoutDefault
	probeMu  sync.RWMutex  // 保护 pdftoppm/soffice 探测缓存的并发读写
	pdftoppm string        // 探测缓存；"-" = 负缓存（已探测未装）
	soffice  string
}

// converterFor 按附件 kind 选转换器（运行时探测）。
func (p *Pipeline) converterFor(kind string) (Converter, error) {
	switch kind {
	case "image":
		return imageConverter{}, nil
	case "pdf":
		bin, err := p.lookup("pdftoppm")
		if err != nil {
			return nil, err
		}
		return pdftoppmConverter{bin: bin}, nil
	case "word", "excel", "ppt":
		bin, err := p.lookupSoffice()
		if err != nil {
			return nil, err
		}
		return officeConverter{bin: bin, kind: kind}, nil
	}
	return nil, fmt.Errorf("未知附件 kind: %s", kind)
}

// lookup 探测 pdftoppm（LookPath 负缓存，读写全程持 probeMu）。
func (p *Pipeline) lookup(bin string) (string, error) {
	_ = bin
	p.probeMu.RLock()
	cached := p.pdftoppm
	p.probeMu.RUnlock()
	if cached == "" {
		p.probeMu.Lock()
		if p.pdftoppm == "" {
			path, err := exec.LookPath("pdftoppm")
			if err != nil {
				p.pdftoppm = "-" // 负缓存
			} else {
				p.pdftoppm = path
			}
		}
		cached = p.pdftoppm
		p.probeMu.Unlock()
	}
	if cached == "-" {
		return "", fmt.Errorf("%w: pdftoppm 未安装（poppler-utils）", ErrConverterUnavailable)
	}
	return cached, nil
}

func (p *Pipeline) lookupSoffice() (string, error) {
	p.probeMu.RLock()
	cached := p.soffice
	p.probeMu.RUnlock()
	if cached == "" {
		p.probeMu.Lock()
		if p.soffice == "" {
			path, err := exec.LookPath("soffice")
			if err != nil {
				p.soffice = "-" // 负缓存
			} else {
				p.soffice = path
			}
		}
		cached = p.soffice
		p.probeMu.Unlock()
	}
	if cached == "-" {
		return "", fmt.Errorf("%w: LibreOffice（soffice）未安装——Office 转图工具链选型待定（附录 N-11），接口已定换后端零改动", ErrConverterUnavailable)
	}
	return cached, nil
}

// ── 各转换器实现 ─────────────────────────────────────────────────────────────

// pdftoppmConverter：pdftoppm -png -r 110 src prefix → prefix-N.png。
// -r 110 DPI 在可读性与页图体积之间取平衡。
type pdftoppmConverter struct{ bin string }

func (c pdftoppmConverter) Kind() string { return "pdf" }

var pdfPageRe = regexp.MustCompile(`-(\d+)\.png$`)

// parsePDFPageCount 从 pdfinfo 输出提取 Pages 字段。
func parsePDFPageCount(out []byte) (int, error) {
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "Pages:") {
			n, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "Pages:")))
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("pdfinfo 页数解析失败: %q", line)
			}
			return n, nil
		}
	}
	return 0, fmt.Errorf("pdfinfo 输出缺少 Pages 字段")
}

func (c pdftoppmConverter) Convert(ctx context.Context, src, outDir string) ([]string, error) {
	// pdfinfo 页数预检：超大 PDF 在出图前即拒；pdfinfo 与 pdftoppm 同属
	// poppler-utils，缺失时由下方 -f/-l 与产出页数/体积复核兜底。
	if infoBin, err := exec.LookPath("pdfinfo"); err == nil {
		cmd := exec.CommandContext(ctx, infoBin, src)
		if out, err := cmd.CombinedOutput(); err != nil {
			if ctx.Err() != nil {
				return nil, fmt.Errorf("PDF 页数预检超时/取消: %w", ctx.Err())
			}
			return nil, fmt.Errorf("pdfinfo 失败: %v: %s", err, clipOut(out))
		} else {
			n, err := parsePDFPageCount(out)
			if err != nil {
				return nil, err
			}
			if n > maxPDFPages {
				return nil, fmt.Errorf("%w：PDF 共 %d 页，超过上限 %d 页", ErrImageTooLarge, n, maxPDFPages)
			}
		}
	}
	prefix := filepath.Join(outDir, "page")
	// -f 1 -l maxPDFPages 是页数硬上界（即便 pdfinfo 不可用或页数谎报）。
	cmd := exec.CommandContext(ctx, c.bin, "-png", "-r", "110", "-f", "1", "-l", fmt.Sprint(maxPDFPages), src, prefix)
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("PDF 转换超时/取消: %w", ctx.Err())
		}
		return nil, fmt.Errorf("pdftoppm 失败: %v: %s", err, clipOut(out))
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		return nil, err
	}
	type pageFile struct {
		page int
		path string
		size int64
	}
	var pages []pageFile
	var totalBytes int64
	for _, e := range entries {
		if m := pdfPageRe.FindStringSubmatch(e.Name()); m != nil {
			info, err := e.Info()
			if err != nil {
				return nil, err
			}
			n, _ := strconv.Atoi(m[1])
			sz := info.Size()
			totalBytes += sz
			if sz > maxPageBytes || totalBytes > maxTotalOutputBytes {
				return nil, fmt.Errorf("%w：PDF 出图体积超限（单页 %d / 累计 %d 字节）",
					ErrImageTooLarge, sz, totalBytes)
			}
			pages = append(pages, pageFile{n, filepath.Join(outDir, e.Name()), sz})
		}
	}
	if len(pages) == 0 {
		return nil, fmt.Errorf("pdftoppm 未产出页图（源可能损坏）")
	}
	if len(pages) > maxPDFPages {
		return nil, fmt.Errorf("%w：PDF 产出 %d 页，超过上限 %d 页", ErrImageTooLarge, len(pages), maxPDFPages)
	}
	// 页序稳定输出。
	for i := 1; i < len(pages); i++ {
		for j := i; j > 0 && pages[j].page < pages[j-1].page; j-- {
			pages[j], pages[j-1] = pages[j-1], pages[j]
		}
	}
	// 逐页按 IHDR 头校验单页像素上限（超大页面在读入内存前拦下）。
	for _, pf := range pages {
		w, h, err := readPNGHeader(pf.path)
		if err != nil {
			return nil, fmt.Errorf("第 %d 页产物不是合法 PNG: %w", pf.page, err)
		}
		if err := checkImageLimits(w, h, pf.size); err != nil {
			return nil, fmt.Errorf("第 %d 页: %w", pf.page, err)
		}
	}
	out := make([]string, len(pages))
	for i, pf := range pages {
		out[i] = pf.path
	}
	return out, nil
}

// officeConverter：soffice --headless --convert-to pdf（静态转换，不打开宏）
// → 委托 pdftoppm 按页转图。soffice 未装时 Pipeline 不会构造本类型。
type officeConverter struct {
	bin  string
	kind string
}

func (c officeConverter) Kind() string { return c.kind }

func (c officeConverter) Convert(ctx context.Context, src, outDir string) ([]string, error) {
	// C-P2-5：每次转换独立临时 LibreOffice profile（固定路径会让并发 soffice
	// 共用同一把 profile 锁互锁/串配置）；结束（含失败/超时）后一律清理。
	profileDir, err := os.MkdirTemp("", "artex-soffice-profile-*")
	if err != nil {
		return nil, fmt.Errorf("创建 LibreOffice 临时 profile 失败: %w", err)
	}
	defer os.RemoveAll(profileDir) //nolint:errcheck
	profileURL := (&url.URL{Scheme: "file", Path: profileDir}).String()
	cmd := exec.CommandContext(ctx, c.bin, "--headless", "--norestore",
		"-env:UserInstallation="+profileURL,
		"--convert-to", "pdf", "--outdir", outDir, src)
	if out, err := cmd.CombinedOutput(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("Office 转换超时/取消: %w", ctx.Err())
		}
		return nil, fmt.Errorf("soffice 失败: %v: %s", err, clipOut(out))
	}
	pdfPath := filepath.Join(outDir, strings.TrimSuffix(filepath.Base(src), filepath.Ext(src))+".pdf")
	if _, err := os.Stat(pdfPath); err != nil {
		return nil, fmt.Errorf("soffice 未产出 PDF: %v", err)
	}
	// 按页转图复用 pdftoppm（若其也未装则如实报不可用）。
	sub := pdftoppmConverter{}
	path, err := exec.LookPath("pdftoppm")
	if err != nil {
		return nil, fmt.Errorf("%w: pdftoppm 未安装（poppler-utils）", ErrConverterUnavailable)
	}
	sub.bin = path
	return sub.Convert(ctx, pdfPath, outDir)
}

// imageConverter：截图直接入库（页 1），只做结构校验（尺寸可解析），零转换。
// JPEG 先经纯标准库（image/jpeg→image/png）转码成 PNG——renderstore/DOCX 嵌图
// 的图片通道统一按 PNG 走，零新依赖。
type imageConverter struct{}

func (c imageConverter) Kind() string { return "image" }

func (c imageConverter) Convert(ctx context.Context, src, outDir string) ([]string, error) {
	raw, err := readPNGCapped(src, maxPageBytes)
	if err != nil {
		return nil, err
	}
	switch {
	case len(raw) >= 8 && string(raw[1:4]) == "PNG":
		w, h, err := renderstore.PNGDimensions(raw)
		if err != nil {
			return nil, err
		}
		if err := checkImageLimits(w, h, int64(len(raw))); err != nil {
			return nil, err
		}
		return []string{src}, nil // PNG 原样直通
	case len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xD8:
		// 解码炸弹防护：先只解析头信息取宽高并钉死像素上限，再允许
		// jpeg.Decode 分配完整解码缓冲。
		cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("JPEG 头解析失败: %w", err)
		}
		if format != "jpeg" {
			return nil, fmt.Errorf("不是 PNG/JPEG 图片")
		}
		if err := checkImageLimits(cfg.Width, cfg.Height, int64(len(raw))); err != nil {
			return nil, err
		}
		img, err := jpeg.Decode(bytes.NewReader(raw))
		if err != nil {
			return nil, fmt.Errorf("JPEG 解码失败: %w", err)
		}
		out := filepath.Join(outDir, "page-1.png")
		f, err := os.Create(out)
		if err != nil {
			return nil, err
		}
		if err := png.Encode(f, img); err != nil {
			f.Close()
			return nil, fmt.Errorf("JPEG 转 PNG 失败: %w", err)
		}
		f.Close()
		return []string{out}, nil
	}
	return nil, fmt.Errorf("不是 PNG/JPEG 图片")
}

// ValidateImage 图片结构校验：PNG 走 IHDR 尺寸解析；JPEG 扫 SOF 段取尺寸。
// 解析不出尺寸 = 拒收（坏图不进证据链）。
func ValidateImage(raw []byte) error {
	if len(raw) >= 24 && string(raw[1:4]) == "PNG" {
		_, _, err := renderstore.PNGDimensions(raw)
		return err
	}
	if len(raw) >= 4 && raw[0] == 0xFF && raw[1] == 0xD8 {
		_, _, err := jpegDimensions(raw)
		return err
	}
	return fmt.Errorf("不是 PNG/JPEG 图片")
}

// jpegDimensions 最小 JPEG SOF 解析：扫段标记直到 SOFn（C0-CF 除 C4/C8/CC），
// 段内高度在前宽度在后（各 2 字节大端）。
func jpegDimensions(raw []byte) (w, h int, err error) {
	i := 2
	for i+9 < len(raw) {
		if raw[i] != 0xFF {
			i++
			continue
		}
		marker := raw[i+1]
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			i += 2
			continue
		}
		if i+3 >= len(raw) {
			break
		}
		segLen := int(binary.BigEndian.Uint16(raw[i+2 : i+4]))
		if (marker >= 0xC0 && marker <= 0xCF) && marker != 0xC4 && marker != 0xC8 && marker != 0xCC {
			if i+8 >= len(raw) {
				break
			}
			h = int(binary.BigEndian.Uint16(raw[i+5 : i+7]))
			w = int(binary.BigEndian.Uint16(raw[i+7 : i+9]))
			if w <= 0 || h <= 0 {
				return 0, 0, fmt.Errorf("JPEG 尺寸非法：%dx%d", w, h)
			}
			return w, h, nil
		}
		i += 2 + segLen
	}
	return 0, 0, fmt.Errorf("JPEG 未找到 SOF 段（文件损坏）")
}

// clipOut 截断工具输出（错误信息留有用片段）。
func clipOut(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}

// ── 入口 ────────────────────────────────────────────────────────────────────

// ConvertedPage 是一页转换结果（卡面口径）。
type ConvertedPage struct {
	Page    int    `json:"page"`     // 页码（1 基）
	ImageID int64  `json:"image_id"` // render_images id
	Source  string `json:"source"`   // 源附件名
	SHA256  string `json:"sha256"`   // 页图内容哈希
}

// ConvertAttachment 自动转换入口：按附件 kind 分发 → 逐页内容寻址入库
// （render_images kind='attachment_page'，page/source_name 记来源）→ 成功置
// converted=true，失败置 convert_error（附件行不删，错误可见）。
// 超时用 p.Timeout（零值默认 120s）。返回页清单；失败时 error 非空且状态行
// 已更新。
func (p *Pipeline) ConvertAttachment(ctx context.Context, att *db.FindingAttachment) ([]ConvertedPage, error) {
	if p.Store == nil || p.Images == nil {
		return nil, fmt.Errorf("转换流水线未装配（Store/Images 缺一不可）")
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = ConvertTimeoutDefault
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	pages, err := p.convert(cctx, att)
	if err != nil {
		_ = p.Store.DB.MarkFindingAttachmentConverted(att.FindingID, att.ID, err.Error())
		return nil, err
	}
	if err := p.Store.DB.MarkFindingAttachmentConverted(att.FindingID, att.ID, ""); err != nil {
		return pages, err
	}
	return pages, nil
}

// convert 实际转换：Resolve 取源字节路径 → 临时出图目录 → 逐页 Save+登记。
func (p *Pipeline) convert(ctx context.Context, att *db.FindingAttachment) ([]ConvertedPage, error) {
	src, _, err := p.Store.Resolve(ctx, att.FindingID, att.Name)
	if err != nil {
		return nil, fmt.Errorf("源附件取回失败: %w", err)
	}
	conv, err := p.converterFor(att.Kind)
	if err != nil {
		return nil, err
	}
	outDir, err := os.MkdirTemp("", "artex-convert-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(outDir)
	pagePaths, err := conv.Convert(ctx, src, outDir)
	if err != nil {
		return nil, err
	}
	// 所有页先完成尺寸/体积校验，再落盘与写库——任一步失败保留既有页图行
	// （fail-visible），不留半套新行。
	type readyPage struct {
		w, h int
		size int64
		hash string
	}
	ready := make([]readyPage, 0, len(pagePaths))
	var totalBytes int64
	for i, pp := range pagePaths {
		info, err := os.Stat(pp)
		if err != nil {
			return nil, err
		}
		w, h, err := readPNGHeader(pp)
		if err != nil {
			return nil, fmt.Errorf("第 %d 页产物不是合法 PNG: %w", i+1, err)
		}
		if err := checkImageLimits(w, h, info.Size()); err != nil {
			return nil, fmt.Errorf("第 %d 页: %w", i+1, err)
		}
		totalBytes += info.Size()
		if totalBytes > maxTotalOutputBytes {
			return nil, fmt.Errorf("%w：单次转换输出总量超限 %d 字节", ErrImageTooLarge, totalBytes)
		}
		// 单页逐张有界读入→存图→释放，不把整次转换的页图常驻内存。
		png, err := readPNGCapped(pp, maxPageBytes)
		if err != nil {
			return nil, fmt.Errorf("第 %d 页: %w", i+1, err)
		}
		hash, err := p.Images.Save(png)
		png = nil
		if err != nil {
			return nil, err
		}
		ready = append(ready, readyPage{w: w, h: h, size: info.Size(), hash: hash})
	}
	// 重复转换幂等：由 db 层受控事务按 (finding_id, source_name, kind) 原子替换
	// 旧页图索引，并复核 findings.task_id / finding_attachments 归属与页图入参；
	// 返回新 image_id 与替换后全局无引用的旧 hash。任一失败整体回滚，不留半套行。
	inputs := make([]db.AttachmentPageInput, 0, len(ready))
	for _, pg := range ready {
		inputs = append(inputs, db.AttachmentPageInput{
			Hash: pg.hash, Width: pg.w, Height: pg.h, Size: pg.size,
		})
	}
	res, err := p.Store.DB.ReplaceAttachmentPages(ctx, db.ReplaceAttachmentPagesInput{
		FindingID:    att.FindingID,
		AttachmentID: att.ID,
		TaskID:       att.TaskID,
		SourceName:   att.Name,
		Pages:        inputs,
	})
	if err != nil {
		return nil, err
	}
	// 事务已提交：对无引用的旧 hash 字节做有界 GC（上限 = 旧页数 ≤ 100）。
	// 删前再按 DB 现存 render_images 引用集合复核，仅删本 finding 的旧 hash，
	// 绝不删仍被引用的文件；GC 失败只记日志，不回滚已提交的主流程。
	for _, h := range res.StaleHashes {
		referenced, refErr := p.Store.DB.RenderImageHashReferenced(h)
		if refErr != nil {
			log.Printf("[attachment-convert] 旧页图引用复核失败 finding_id=%d hash=%s: %v",
				att.FindingID, h, refErr)
			continue
		}
		if referenced {
			continue
		}
		if rmErr := p.Images.Remove(h); rmErr != nil {
			log.Printf("[attachment-convert] 旧页图字节回收失败 finding_id=%d hash=%s: %v",
				att.FindingID, h, rmErr)
		}
	}
	out := make([]ConvertedPage, 0, len(res.ImageIDs))
	for i, id := range res.ImageIDs {
		out = append(out, ConvertedPage{
			Page: i + 1, ImageID: id, Source: att.Name, SHA256: ready[i].hash,
		})
	}
	return out, nil
}
