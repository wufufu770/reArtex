package renderpipeline

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/annotate"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderstore"
)

// fakeRenderer 返回最小合法 PNG（IHDR 尺寸可配），并记录收到的区间。
type fakeRenderer struct {
	w, h  int
	last  Input
	calls int
}

func (f *fakeRenderer) Render(_ context.Context, in Input) ([]byte, error) {
	f.calls++
	f.last = in
	return fakePNG(f.w, f.h), nil
}

// fakePNG 最小 PNG：magic + IHDR。
func fakePNG(w, h int) []byte {
	b := make([]byte, 24)
	copy(b, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	copy(b[12:], "IHDR")
	b[16], b[17], b[18], b[19] = byte(w>>24), byte(w>>16), byte(w>>8), byte(w)
	b[20], b[21], b[22], b[23] = byte(h>>24), byte(h>>16), byte(h>>8), byte(h)
	return b
}

// testPipeline 起真 PG（无 DSN 则跳过）+ fake 渲染器 + 临时存图目录。
func testPipeline(t *testing.T, fr *fakeRenderer) *Pipeline {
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
	p := &Pipeline{R: fr, Store: renderstore.New(t.TempDir()), DB: d}
	return p
}

// testFinding 建一条最小 finding（findings.task_id 可空，直接插即可）。
func testFinding(t *testing.T, d *db.DB) int64 {
	t.Helper()
	var id int64
	err := d.QueryRow(`INSERT INTO findings(vulnclass, severity) VALUES ('test','low') RETURNING id`).
		Scan(&id)
	if err != nil {
		t.Fatalf("建 finding: %v", err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM findings WHERE id = $1`, id) })
	return id
}

func intPtr(i int) *int { return &i }

const msg = "line-one\nline-two\npassword=secret\nline-four\n"

func TestPipelineAnnotateAndStore(t *testing.T) {
	fr := &fakeRenderer{w: 640, h: 480}
	p := testPipeline(t, fr)
	fid := testFinding(t, p.DB)
	out, err := p.AnnotateAndStore(context.Background(), fid,
		annotate.SideRequest, msg,
		[]annotate.Annotation{
			{Side: annotate.SideRequest, Selector: annotate.Selector{From: intPtr(1), To: intPtr(2)}},
			{Side: annotate.SideRequest, Selector: annotate.Selector{Text: "password"}},
		}, "弱口令标注", "snap-1")
	if err != nil {
		t.Fatalf("AnnotateAndStore: %v", err)
	}
	if out.TotalHits != 2 || out.Width != 640 || out.Height != 480 {
		t.Errorf("outcome: %+v", out)
	}
	if out.ImageID <= 0 || len(out.Hash) != 64 {
		t.Errorf("入库不全: %+v", out)
	}
	// fake 收到的区间 = 行1-2 + 行3
	if len(fr.last.Ranges) != 2 || fr.last.Ranges[0].From != 1 || fr.last.Ranges[1].From != 3 {
		t.Errorf("renderer 区间: %+v", fr.last.Ranges)
	}
	// db 索引可查回
	rows, err := p.DB.ListRenderImagesForFinding(fid, db.RenderImageAnnotation)
	if err != nil || len(rows) != 1 || rows[0].Hash != out.Hash || rows[0].SnapshotID != "snap-1" {
		t.Errorf("索引回查: %+v err=%v", rows, err)
	}
	// 字节已落盘
	if _, err := p.Store.ReadAll(out.Hash); err != nil {
		t.Errorf("落盘缺失: %v", err)
	}
	// GetRenderImage 单行
	if m, err := p.DB.GetRenderImage(out.ImageID); err != nil || m.Hash != out.Hash {
		t.Errorf("GetRenderImage: %+v err=%v", m, err)
	}
}

func TestPipelineRejectsBadAnnotations(t *testing.T) {
	fr := &fakeRenderer{w: 10, h: 10}
	p := testPipeline(t, fr)
	fid := testFinding(t, p.DB)
	ctx := context.Background()
	// 空标注
	if _, err := p.AnnotateAndStore(ctx, fid, annotate.SideRequest, msg,
		nil, "", ""); err == nil {
		t.Error("空标注应拒绝")
	}
	// 超上限
	many := make([]annotate.Annotation, annotate.MaxAnnotations+1)
	for i := range many {
		many[i] = annotate.Annotation{Side: annotate.SideRequest, Selector: annotate.Selector{Text: "x"}}
	}
	if _, err := p.AnnotateAndStore(ctx, fid, annotate.SideRequest, msg, many, "", ""); err == nil {
		t.Error("超上限应拒绝")
	}
	// 结构性错：selector 缺失（不碰渲染器）
	if _, err := p.AnnotateAndStore(ctx, fid, annotate.SideRequest, msg,
		[]annotate.Annotation{{Selector: annotate.Selector{Text: "x"}}}, "", ""); err == nil {
		t.Error("side 缺失应参数错")
	}
	if fr.calls != 0 {
		t.Errorf("参数错不应触碰渲染器，实际 %d 次", fr.calls)
	}
	// 全部未命中：不是错，但无内容可框 → 拒绝出空图
	if _, err := p.AnnotateAndStore(ctx, fid, annotate.SideRequest, msg,
		[]annotate.Annotation{{Side: annotate.SideRequest, Selector: annotate.Selector{Text: "nope"}}}, "", ""); err == nil {
		t.Error("全未命中应拒绝出图")
	}
	if fr.calls != 0 {
		t.Errorf("无内容不应渲染，实际 %d 次", fr.calls)
	}
	// 部分未命中是合法的：命中的出图，未命中按明细返回
	out, err := p.AnnotateAndStore(ctx, fid, annotate.SideRequest, msg,
		[]annotate.Annotation{
			{Side: annotate.SideRequest, Selector: annotate.Selector{Text: "line-two"}},
			{Side: annotate.SideRequest, Selector: annotate.Selector{Text: "nope"}},
		}, "", "")
	if err != nil {
		t.Fatalf("部分未命中应成功: %v", err)
	}
	if out.Annotations[1].Hits != 0 || out.TotalHits != 1 {
		t.Errorf("未命中明细: %+v", out)
	}
}

func TestBuildAnnotatedHTMLEscapes(t *testing.T) {
	h := string(buildAnnotatedHTML(Input{Side: annotate.SideResponse,
		Content: "<script>alert(1)</script>\nb",
		Ranges:  []annotate.Range{{From: 1, To: 1}}}))
	if strings.Contains(h, "<script>alert") {
		t.Error("报文必须转义，不能当标记渲染")
	}
	if !strings.Contains(h, "&lt;script&gt;") || !strings.Contains(h, "row hl") {
		t.Error("应含转义正文与红框行")
	}
}

// TestRealPlaywrightRender 真实出图冒烟（本机/CI 装了 playwright + chromium
// 才跑，缺环境跳过不红——管线逻辑已由 fake 全覆盖）。
func TestRealPlaywrightRender(t *testing.T) {
	if err := PlaywrightAvailable(context.Background()); err != nil {
		t.Skipf("playwright 不可用，跳过真实渲染冒烟: %v", err)
	}
	p := &PlaywrightRenderer{}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	png, err := p.Render(ctx, Input{
		Side:    annotate.SideRequest,
		Content: "POST /login HTTP/1.1\nHost: example.com\nContent-Type: application/json\n\n{\"password\":\"hunter2\"}",
		Ranges:  []annotate.Range{{From: 1, To: 2}, {From: 5, To: 5}},
	})
	if err != nil {
		t.Fatalf("真实渲染失败: %v", err)
	}
	if _, _, err := renderstore.PNGDimensions(png); err != nil {
		t.Fatalf("产物不是合法 PNG: %v", err)
	}
}

// TestProbeRequiresRealBrowser：probe 必须以「能真出图」为可用判据（v0.17.3
// 首推 CI 实证：GitHub runner 上 npx 能现场解析 playwright CLI，--version
// 查询成功但浏览器二进制未装，只查版本的 probe 误判可用→真实渲染测试红了
// release 门）。假 npx 夹具：版本应答成功、截图必败——probe 必须判不可用且
// 归类 ErrRendererUnavailable。
func TestProbeRequiresRealBrowser(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "fake-npx")
	// 夹具报错文本刻意不带绝对路径形状（runner 真机报错含其家目录路径，
	// 原样回写会被敏感面扫描器的 /home/<user>/ 通用规则拦下——闸门不能拦
	// 自己；断言只认错误归类，不依赖文本内容）。
	script := "#!/bin/sh\n" +
		"if [ \"$1\" = \"playwright\" ] && [ \"$2\" = \"--version\" ]; then echo \"Version 1.0.0-fake\"; exit 0; fi\n" +
		"echo \"Executable doesn't exist (browser binary not installed)\" >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatalf("写假 npx 夹具: %v", err)
	}
	p := &PlaywrightRenderer{Npx: fake}
	err := p.probe(context.Background())
	if err == nil {
		t.Fatal("版本应答成功但截图必败的 npx 应判不可用，实际 probe 放行")
	}
	if !errors.Is(err, ErrRendererUnavailable) {
		t.Fatalf("应归类 ErrRendererUnavailable（环境事实），实际: %v", err)
	}
}
