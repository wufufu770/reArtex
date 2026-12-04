package db

// 渲染图索引 CRUD（0.15.183 F-08）：kind 白名单/尺寸校验/按 finding 列表过滤
// /级联删除（finding 删 → 索引行删，字节归 renderstore GC 对账）。

import (
	"testing"
	"time"
)

func renderImagesSetup(t *testing.T) (*DB, int64) {
	t.Helper()
	d, _, _ := testSetup(t)
	var fid int64
	if err := d.QueryRow(`INSERT INTO findings(vulnclass, severity) VALUES ('renderimg','low') RETURNING id`).Scan(&fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM findings WHERE id = $1`, fid) })
	return d, fid
}

func TestInsertRenderImageValidation(t *testing.T) {
	d, fid := renderImagesSetup(t)
	base := InsertRenderImageInput{FindingID: fid, Kind: RenderImageAnnotation, Side: "request",
		SnapshotID: "snap-1", Summary: "s", Hash: genHash64(), Width: 100, Height: 50, Size: 1024}
	if _, err := d.InsertRenderImage(base); err != nil {
		t.Fatalf("合法入参应通过: %v", err)
	}
	// kind 白名单
	bad := base
	bad.Kind = "gif"
	if _, err := d.InsertRenderImage(bad); err == nil {
		t.Error("kind=gif 应拒绝")
	}
	// hash 必填
	bad = base
	bad.Hash = ""
	if _, err := d.InsertRenderImage(bad); err == nil {
		t.Error("空 hash 应拒绝")
	}
	// 尺寸必须为正
	bad = base
	bad.Width = 0
	if _, err := d.InsertRenderImage(bad); err == nil {
		t.Error("零宽应拒绝")
	}
	// finding 不存在（FK）
	bad = base
	bad.FindingID = 999999999
	if _, err := d.InsertRenderImage(bad); err == nil {
		t.Error("悬空 finding 应 FK 拒绝")
	}
}

func TestRenderImageListAndCascade(t *testing.T) {
	d, fid := renderImagesSetup(t)
	// 两张标注图 + 一张附件页（F-09 kind 复用同表）
	ids := make([]int64, 0, 3)
	for i, kind := range []string{RenderImageAnnotation, RenderImageAttachmentPage, RenderImageAnnotation} {
		id, err := d.InsertRenderImage(InsertRenderImageInput{FindingID: fid, Kind: kind,
			Side: "response", Hash: genHash64(), Width: 10 + i, Height: 20, Size: 100, Summary: "图"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
		time.Sleep(2 * time.Millisecond) // created_at 同秒也保证 id 序稳定即可，睡眠仅为可读排序断言
	}
	// kind 过滤
	anns, err := d.ListRenderImagesForFinding(fid, RenderImageAnnotation)
	if err != nil || len(anns) != 2 {
		t.Fatalf("annotation 过滤: %d err=%v", len(anns), err)
	}
	pages, err := d.ListRenderImagesForFinding(fid, RenderImageAttachmentPage)
	if err != nil || len(pages) != 1 {
		t.Fatalf("attachment_page 过滤: %d err=%v", len(pages), err)
	}
	all, err := d.ListRenderImagesForFinding(fid, "")
	if err != nil || len(all) != 3 {
		t.Fatalf("全部: %d err=%v", len(all), err)
	}
	// id 正序
	if all[0].ID > all[1].ID || all[1].ID > all[2].ID {
		t.Error("应按 id 正序")
	}
	// GetRenderImage 单行
	m, err := d.GetRenderImage(ids[1])
	if err != nil || m.Kind != RenderImageAttachmentPage || m.Width != 11 {
		t.Errorf("GetRenderImage: %+v err=%v", m, err)
	}
	// 级联：删 finding → 索引行消失
	d.Exec(`DELETE FROM findings WHERE id = $1`, fid)
	after, err := d.ListRenderImagesForFinding(fid, "")
	if err != nil || len(after) != 0 {
		t.Errorf("级联删除后应为空: %d err=%v", len(after), err)
	}
	// DeleteRenderImage 单行
	fid2 := mustFindingForRender(t, d)
	id, err := d.InsertRenderImage(InsertRenderImageInput{FindingID: fid2, Kind: RenderImageAnnotation, Hash: genHash64(), Width: 1, Height: 1, Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteRenderImage(id); err != nil {
		t.Fatal(err)
	}
	if _, err := d.GetRenderImage(id); err == nil {
		t.Error("删除后应查不到")
	}
}

func mustFindingForRender(t *testing.T, d *DB) int64 {
	t.Helper()
	var fid int64
	if err := d.QueryRow(`INSERT INTO findings(vulnclass, severity) VALUES ('renderimg2','low') RETURNING id`).Scan(&fid); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Exec(`DELETE FROM findings WHERE id = $1`, fid) })
	return fid
}

// genHash64 生成形态合法的 64 位小写 hex 测试哈希（内容不参与断言）。
func genHash64() string {
	const hexdigits = "0123456789abcdef"
	b := make([]byte, 64)
	for i := range b {
		b[i] = hexdigits[i%16]
	}
	return string(b)
}
