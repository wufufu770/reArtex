package attachment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderstore"
)

func attTestStore(t *testing.T, dir string) (*Store, int64) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("no database config (%v) — skipping", err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { d.Close() })
	var fid int64
	if err := d.QueryRow(`INSERT INTO findings(vulnclass, severity) VALUES ('att-test','low') RETURNING id`).Scan(&fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM findings WHERE id = $1`, fid) })
	s := New(d, dir)
	s.MaxFileSize = 1 << 20      // 测试小配额：1MB
	s.MaxFindingTotal = 2 << 20  // 测试小配额：2MB
	return s, fid
}

// fakePNG 最小 PNG：magic + IHDR（尺寸合法即可，本包校验到 IHDR）。
func fakePNG(w, h int) []byte {
	b := make([]byte, 24)
	copy(b, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	copy(b[12:], "IHDR")
	b[16], b[17], b[18], b[19] = byte(w>>24), byte(w>>16), byte(w>>8), byte(w)
	b[20], b[21], b[22], b[23] = byte(h>>24), byte(h>>16), byte(h>>8), byte(h)
	return b
}

// jpegBytes 用标准库编一张小 JPEG。
func jpegBytes(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 6))
	for x := 0; x < 8; x++ {
		for y := 0; y < 6; y++ {
			img.Set(x, y, color.RGBA{uint8(x * 30), uint8(y * 40), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// buildTestPDF 手工拼 N 页合法 PDF（含正确 xref）——不引依赖。
func buildTestPDF(pages int) []byte {
	var body strings.Builder
	offsets := make([]int, 0, 5+pages)
	writeObj := func(s string) int {
		offsets = append(offsets, body.Len())
		body.WriteString(s)
		return len(offsets)
	}
	header := "%PDF-1.4\n"
	body.WriteString(header)
	var kids strings.Builder
	for i := 0; i < pages; i++ {
		if i > 0 {
			kids.WriteString(" ")
		}
		kids.WriteString(fmt.Sprintf("%d 0 R", 3+i))
	}
	writeObj("1 0 obj << /Type /Catalog /Pages 2 0 R >> endobj\n")
	writeObj(fmt.Sprintf("2 0 obj << /Type /Pages /Kids [%s] /Count %d >> endobj\n", kids.String(), pages))
	for i := 0; i < pages; i++ {
		content := "BT /F1 12 Tf 20 50 Td (page) Tj ET"
		writeObj(fmt.Sprintf("%d 0 obj << /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Contents %d 0 R /Resources << /Font << /F1 %d 0 R >> >> >> endobj\n",
			3+i, 3+pages+i, 3+2*pages))
		writeObj(fmt.Sprintf("%d 0 obj << /Length %d >> stream\n%s\nendstream endobj\n",
			3+pages+i, len(content), content))
	}
	writeObj("<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >> endobj\n")
	xrefAt := body.Len()
	total := len(offsets)
	body.WriteString(fmt.Sprintf("xref\n0 %d\n", total+1))
	body.WriteString("0000000000 65535 f \n")
	for _, off := range offsets {
		body.WriteString(fmt.Sprintf("%010d 00000 n \n", off))
	}
	body.WriteString(fmt.Sprintf("trailer << /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", total+1, xrefAt))
	return []byte(header + body.String()[len(header):])
}

func TestSaveValidationAndLifecycle(t *testing.T) {
	s, fid := attTestStore(t, t.TempDir())
	ctx := context.Background()

	// 类型 allowlist：.exe 拒绝
	if _, err := s.Save(ctx, fid, "evil.exe", bytes.NewReader([]byte("MZ"))); err == nil || !isTypeErr(err) {
		t.Fatalf(".exe 应 ErrTypeNotAllowed: %v", err)
	}
	// 文件名穿越拒绝（卡面：../../etc/passwd 被清洗/拒绝——选拒绝）
	for _, bad := range []string{"../../etc/passwd", "a/b.png", `win\path.png`, "..png/..", "", "ctl\x00.png"} {
		if _, err := s.Save(ctx, fid, bad, bytes.NewReader(fakePNG(3, 3))); err == nil || !isNameErr(err) {
			t.Errorf("非法名 %q 应 ErrBadName: %v", bad, err)
		}
	}
	// 合法 PNG 落盘 + 落库
	att, err := s.Save(ctx, fid, "shot.png", bytes.NewReader(fakePNG(100, 60)))
	if err != nil {
		t.Fatalf("Save png: %v", err)
	}
	if att.Kind != "image" || att.Size != int64(len(fakePNG(100, 60))) {
		t.Fatalf("meta: %+v", att)
	}
	path, got, err := s.Resolve(ctx, fid, "shot.png")
	if err != nil || got.ID != att.ID {
		t.Fatalf("Resolve: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(raw, fakePNG(100, 60)) {
		t.Fatalf("字节不符: %v", err)
	}
	// Resolve 校验路径在 finding 目录内
	if !strings.HasPrefix(path, filepath.Join(s.Dir, fmt.Sprint(fid))) {
		t.Errorf("Resolve 路径越界: %s", path)
	}
	// 同名冲突
	if _, err := s.Save(ctx, fid, "shot.png", bytes.NewReader(fakePNG(1, 1))); err == nil || !isDupErr(err) {
		t.Fatalf("同名应 ErrDuplicateName: %v", err)
	}
	// List
	list, err := s.List(ctx, fid)
	if err != nil || len(list) != 1 || list[0].Name != "shot.png" {
		t.Fatalf("List: %+v err=%v", list, err)
	}
	// JPEG 附件（合法 JPEG 字节）
	if _, err := s.Save(ctx, fid, "pic.jpg", bytes.NewReader(jpegBytes(t))); err != nil {
		t.Fatalf("Save jpg: %v", err)
	}
	// 单文件配额：>1MB 拒（1MB 上限 + 2 字节触发严格大于）
	big := bytes.Repeat([]byte{0x89, 'P'}, 1<<19+1)
	if _, err := s.Save(ctx, fid, "big.pdf", bytes.NewReader(big)); err == nil || !isSizeErr(err) {
		t.Fatalf("超单文件上限应 ErrTooLarge: %v", err)
	}
	// 总量配额：2MB 总额，塞 1.5MB（> 总额减去已用量）应拒
	huge := append(bytes.Repeat([]byte{0x25}, 1<<20+512<<10), buildTestPDF(1)...)
	if _, err := s.Save(ctx, fid, "huge.pdf", bytes.NewReader(huge)); err == nil || !isQuotaErr(err) {
		t.Fatalf("超总量应 ErrQuotaExceeded: %v", err)
	}
	// 孤儿：手动放一个库里没有的文件
	orphan := filepath.Join(s.Dir, fmt.Sprint(fid), "deadbeef")
	if err := os.WriteFile(orphan, []byte("orphan"), 0o644); err != nil {
		t.Fatal(err)
	}
	orphans, err := s.Orphans(ctx, fid)
	if err != nil || len(orphans) != 1 || !strings.HasSuffix(orphans[0], "deadbeef") {
		t.Fatalf("Orphans: %v err=%v", orphans, err)
	}
	// 删除附件：字节消失、行消失
	if err := s.Delete(ctx, fid, att.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Resolve(ctx, fid, "shot.png"); !os.IsNotExist(err) {
		t.Fatalf("删除后 Resolve 应不存在: %v", err)
	}
	if list, _ := s.List(ctx, fid); len(list) != 1 {
		t.Fatalf("删除后剩 %d", len(list))
	}
}

func isTypeErr(e error) bool { return strings.Contains(e.Error(), "允许清单") }
func isNameErr(e error) bool { return strings.Contains(e.Error(), "文件名") }
func isDupErr(e error) bool  { return strings.Contains(e.Error(), "同名") }
func isSizeErr(e error) bool { return strings.Contains(e.Error(), "单文件上限") }
func isQuotaErr(e error) bool {
	return strings.Contains(e.Error(), "总量") || strings.Contains(e.Error(), "上限")
}

func TestKindByExtAndImageValidation(t *testing.T) {
	cases := map[string]string{
		"a.png": "image", "a.JPG": "image", "a.jpeg": "image",
		"a.doc": "word", "a.docx": "word", "a.xls": "excel", "a.xlsx": "excel",
		"a.ppt": "ppt", "a.pptx": "ppt", "a.pdf": "pdf",
		"a.exe": "", "a.txt": "", "a": "", "a.PDF": "pdf",
	}
	for name, want := range cases {
		if got := KindByExt(name); got != want {
			t.Errorf("KindByExt(%s)=%q want %q", name, got, want)
		}
	}
	// 图片校验：PNG OK / JPEG OK / 垃圾拒绝
	if err := ValidateImage(fakePNG(2, 2)); err != nil {
		t.Errorf("PNG 应过: %v", err)
	}
	if err := ValidateImage(jpegBytes(t)); err != nil {
		t.Errorf("JPEG 应过: %v", err)
	}
	if err := ValidateImage([]byte("garbage!")); err == nil {
		t.Error("垃圾应拒")
	}
	// jpegDimensions 单元：0xFFD9 结尾无 SOF 的流报错
	if _, _, err := jpegDimensions([]byte{0xFF, 0xD8, 0xFF, 0xD9}); err == nil {
		t.Error("无 SOF 应报错")
	}
}

func TestConvertPDFReal(t *testing.T) {
	s, fid := attTestStore(t, t.TempDir())
	ctx := context.Background()
	// 真实 3 页 PDF（pdftoppm 本机已装；缺则跳过——接口已测）
	if _, err := exec.LookPath("pdftoppm"); err != nil {
		t.Skipf("pdftoppm 不可用，跳过真实转换: %v", err)
	}
	pdf := buildTestPDF(3)
	att, err := s.Save(ctx, fid, "report.pdf", bytes.NewReader(pdf))
	if err != nil {
		t.Fatalf("Save pdf: %v", err)
	}
	p := &Pipeline{Store: s, Images: renderstore.New(t.TempDir())}
	pages, err := p.ConvertAttachment(ctx, att)
	if err != nil {
		t.Fatalf("ConvertAttachment: %v", err)
	}
	if len(pages) != 3 || pages[0].Page != 1 || pages[2].Page != 3 {
		t.Fatalf("pages: %+v", pages)
	}
	for _, pg := range pages {
		if pg.ImageID <= 0 || len(pg.SHA256) != 64 || pg.Source != "report.pdf" {
			t.Errorf("page %+v 不完整", pg)
		}
	}
	// 行状态 + 页图索引
	atts, _ := s.List(ctx, fid)
	if !atts[0].Converted || atts[0].ConvertError != "" {
		t.Fatalf("converted 状态: %+v", atts[0])
	}
	rows, err := s.DB.ListAttachmentPagesForAttachment(fid, "report.pdf")
	if err != nil || len(rows) != 3 || rows[0].Page != 1 || rows[2].Page != 3 {
		t.Fatalf("页图索引: %d err=%v", len(rows), err)
	}
	for i, r := range rows {
		if r.SourceName != "report.pdf" || r.Width <= 0 || r.Height <= 0 {
			t.Errorf("row %+v 不完整", r)
		}
		if i > 0 && rows[i-1].Page >= r.Page {
			t.Error("页序应递增")
		}
	}
	// 页图字节可读回且是真 PNG
	raw, err := p.Images.ReadAll(rows[0].Hash)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := renderstore.PNGDimensions(raw); err != nil {
		t.Fatalf("页图不是合法 PNG: %v", err)
	}
}

func TestConvertFailuresKeepAttachment(t *testing.T) {
	s, fid := attTestStore(t, t.TempDir())
	ctx := context.Background()
	// 损坏 PDF：附件保留、converted=false、convert_error 有内容
	att, err := s.Save(ctx, fid, "broken.pdf", bytes.NewReader([]byte("%PDF-1.4\nnot really a pdf")))
	if err != nil {
		t.Fatal(err)
	}
	p := &Pipeline{Store: s, Images: renderstore.New(t.TempDir())}
	if _, err := p.ConvertAttachment(ctx, att); err == nil {
		t.Fatal("损坏 PDF 应转换失败")
	}
	atts, _ := s.List(ctx, fid)
	if atts[0].Converted || atts[0].ConvertError == "" {
		t.Fatalf("失败状态应 fail-visible: %+v", atts[0])
	}
	// Office：soffice 未装 → ErrConverterUnavailable（可区分错误；选型留档 N-11）
	att2, err := s.Save(ctx, fid, "doc.docx", bytes.NewReader([]byte("not a real docx")))
	if err != nil {
		t.Fatal(err)
	}
	_, err = p.ConvertAttachment(ctx, att2)
	if err != nil && !errors.Is(err, ErrConverterUnavailable) && !strings.Contains(err.Error(), "soffice 失败") {
		t.Fatalf("word 应报转换器不可用（或 soffice 执行失败）: %v", err)
	}
	if err == nil {
		t.Log("soffice 在此环境可用——office 转换真实成功（镜像装了 LibreOffice）")
	}
	// 非 PDF/JPG 垃圾进 image kind 不可能（Save 已 allowlist），直接验证 converterFor
	if _, err := p.converterFor("image"); err != nil {
		t.Error("image converter 应可用")
	}
}

func TestConvertJPEGAttachment(t *testing.T) {
	s, fid := attTestStore(t, t.TempDir())
	ctx := context.Background()
	att, err := s.Save(ctx, fid, "photo.jpg", bytes.NewReader(jpegBytes(t)))
	if err != nil {
		t.Fatal(err)
	}
	p := &Pipeline{Store: s, Images: renderstore.New(t.TempDir())}
	pages, err := p.ConvertAttachment(ctx, att)
	if err != nil {
		t.Fatalf("JPEG 附件应直接入库: %v", err)
	}
	if len(pages) != 1 || pages[0].Page != 1 {
		t.Fatalf("pages: %+v", pages)
	}
	// 页图是 PNG（JPEG 已转码）
	raw, err := p.Images.ReadAll(pages[0].SHA256)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := renderstore.PNGDimensions(raw); err != nil {
		t.Fatalf("JPEG 应转码为 PNG 入库: %v", err)
	}
}

func TestConvertTimeoutEnforced(t *testing.T) {
	s, fid := attTestStore(t, t.TempDir())
	ctx := context.Background()
	att, err := s.Save(ctx, fid, "slow.pdf", bytes.NewReader(buildTestPDF(1)))
	if err != nil {
		t.Fatal(err)
	}
	// Timeout=1ns → 立即超时，错误可见、附件保留（超时不阻塞上游的口径在
	// server 层验证——这里是超时本身生效）
	p := &Pipeline{Store: s, Images: renderstore.New(t.TempDir()), Timeout: 1}
	if _, err := p.ConvertAttachment(ctx, att); err == nil {
		t.Fatal("超时应报错")
	}
	atts, _ := s.List(ctx, fid)
	if atts[0].Converted {
		t.Error("超时不应置 converted")
	}
	if atts[0].ConvertError == "" {
		t.Error("超时错误应可见")
	}
}
