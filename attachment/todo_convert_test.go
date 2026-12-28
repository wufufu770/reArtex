package attachment

// 闭合替换后审查报告 §6「attachment/convert.go 裸 SQL 绕开 db 层校验与旧字节无回收」：
// 先钉「旧 hash 回收 + 仍被引用 hash 保留」「跨 finding/跨 task 归属写入被拒」，
// 再受控化 db 事务方法并在提交后做有界 GC。

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/renderstore"
)

// todoPNGVariant 造同尺寸不同内容的合法 PNG（IHDR 合法，尾部带版本标记区分哈希）。
func todoPNGVariant(tag string) []byte {
	return append(append([]byte(nil), fakePNG(8, 8)...), []byte(tag)...)
}

func todoImagePath(store *renderstore.Store, hash string) string {
	return filepath.Join(store.Dir, "images", hash[:2], hash+".png")
}

func todoMustExist(t *testing.T, store *renderstore.Store, hash, label string) {
	t.Helper()
	if _, err := os.Stat(todoImagePath(store, hash)); err != nil {
		t.Fatalf("%s 的页图字节应存在 hash=%s: %v", label, hash, err)
	}
}

func todoMustBeGone(t *testing.T, store *renderstore.Store, hash, label string) {
	t.Helper()
	if _, err := os.Stat(todoImagePath(store, hash)); !os.IsNotExist(err) {
		t.Fatalf("%s 的无引用旧 hash 应被回收 hash=%s err=%v", label, hash, err)
	}
}

// todoReplaceAttachment 模拟同名附件重传：删旧行/旧字节再存新内容（同名唯一约束）。
func todoReplaceAttachment(t *testing.T, s *Store, findingID int64, name string, content []byte) *db.FindingAttachment {
	t.Helper()
	atts, err := s.List(context.Background(), findingID)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range atts {
		if a.Name == name {
			if err := s.Delete(context.Background(), findingID, a.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	att, err := s.Save(context.Background(), findingID, name, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	return att
}

// TestTodoConvertGCOldHashKeepsReferenced 覆盖重复转换后旧 hash 有界回收、
// 以及仍被 render_images 引用的 hash（含跨 finding 引用）绝不误删。
func TestTodoConvertGCOldHashKeepsReferenced(t *testing.T) {
	s, fid := attTestStore(t, t.TempDir())
	ctx := context.Background()
	imgs := renderstore.New(t.TempDir())
	p := &Pipeline{Store: s, Images: imgs}

	v1, v2, v3 := todoPNGVariant("v1"), todoPNGVariant("v2"), todoPNGVariant("v3")
	att := todoReplaceAttachment(t, s, fid, "shot.png", v1)
	pages1, err := p.ConvertAttachment(ctx, att)
	if err != nil || len(pages1) != 1 {
		t.Fatalf("首次转换: pages=%+v err=%v", pages1, err)
	}
	h1 := pages1[0].SHA256
	todoMustExist(t, imgs, h1, "首次转换")

	// 第二次转换覆盖旧页图：旧 hash 已无任何 DB 引用 ⇒ 物理文件必须回收；
	// 新 hash 必须保留。
	att = todoReplaceAttachment(t, s, fid, "shot.png", v2)
	pages2, err := p.ConvertAttachment(ctx, att)
	if err != nil || len(pages2) != 1 {
		t.Fatalf("第二次转换: pages=%+v err=%v", pages2, err)
	}
	h2 := pages2[0].SHA256
	if h1 == h2 {
		t.Fatal("两次不同内容应产生不同 hash")
	}
	todoMustBeGone(t, imgs, h1, "第二次转换")
	todoMustExist(t, imgs, h2, "第二次转换")

	// 为 h2 建一条跨 finding 的 render_images 引用（annotation 即全局引用集合的一部分）。
	var fid2 int64
	if err := s.DB.QueryRow(`INSERT INTO findings(vulnclass, severity) VALUES ('att-gc-ref','low') RETURNING id`).Scan(&fid2); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Exec(`DELETE FROM findings WHERE id = $1`, fid2) }) //nolint:errcheck
	refID, err := s.DB.InsertRenderImage(db.InsertRenderImageInput{
		FindingID: fid2, Kind: db.RenderImageAnnotation, Side: "request",
		Summary: "仍被引用的页图", Hash: h2, Width: 8, Height: 8, Size: int64(len(v2)),
	})
	if err != nil || refID <= 0 {
		t.Fatalf("建立跨 finding 引用: id=%d err=%v", refID, err)
	}

	// 第三次转换：h2 虽旧但仍被 fid2 引用 ⇒ 必须保留；h3 保留。
	att = todoReplaceAttachment(t, s, fid, "shot.png", v3)
	pages3, err := p.ConvertAttachment(ctx, att)
	if err != nil || len(pages3) != 1 {
		t.Fatalf("第三次转换: pages=%+v err=%v", pages3, err)
	}
	h3 := pages3[0].SHA256
	todoMustExist(t, imgs, h2, "第三次转换（跨 finding 仍引用）")
	todoMustExist(t, imgs, h3, "第三次转换")

	// 再给当前新 hash h3 建跨 finding 引用并第四次转换：h3 虽成为旧页图，
	// 但仍被引用 ⇒ 必须保留；h2 的引用也仍在 ⇒ 继续保留。
	refID2, err := s.DB.InsertRenderImage(db.InsertRenderImageInput{
		FindingID: fid2, Kind: db.RenderImageAnnotation, Side: "response",
		Summary: "仍被引用的当前页图", Hash: h3, Width: 8, Height: 8, Size: int64(len(v3)),
	})
	if err != nil || refID2 <= 0 {
		t.Fatalf("建立 h3 跨 finding 引用: id=%d err=%v", refID2, err)
	}
	att = todoReplaceAttachment(t, s, fid, "shot.png", todoPNGVariant("v4"))
	pages4, err := p.ConvertAttachment(ctx, att)
	if err != nil || len(pages4) != 1 {
		t.Fatalf("第四次转换: pages=%+v err=%v", pages4, err)
	}
	todoMustBeGone(t, imgs, h1, "第四次转换（h1 始终无引用）")
	todoMustExist(t, imgs, h2, "第四次转换（h2 仍被引用）")
	todoMustExist(t, imgs, h3, "第四次转换（h3 仍被引用）")
	todoMustExist(t, imgs, pages4[0].SHA256, "第四次转换")
	rows, err := s.DB.ListAttachmentPagesForAttachment(fid, "shot.png")
	if err != nil || len(rows) != 1 || rows[0].Hash != pages4[0].SHA256 {
		t.Fatalf("页图索引应幂等仅保留当前一页: rows=%+v err=%v", rows, err)
	}
}

// TestTodoConvertCrossFindingOwnershipRejected 钉死跨 finding / 跨 task 归属写入必须被拒：
// 借 fidB 的同名附件把 fidA 的附件 ID 混进转换，db 层必须拒绝，不得往 fidB 写页图。
func TestTodoConvertCrossFindingOwnershipRejected(t *testing.T) {
	s, fidA := attTestStore(t, t.TempDir())
	ctx := context.Background()
	imgs := renderstore.New(t.TempDir())
	p := &Pipeline{Store: s, Images: imgs}

	attA, err := s.Save(ctx, fidA, "shot.png", bytes.NewReader(todoPNGVariant("owner-a")))
	if err != nil {
		t.Fatal(err)
	}
	// 先建立合法基线页图，随后验证越权写入失败不会破坏既有索引与字节。
	basePages, err := p.ConvertAttachment(ctx, attA)
	if err != nil || len(basePages) != 1 {
		t.Fatalf("基线转换: pages=%+v err=%v", basePages, err)
	}
	todoMustExist(t, imgs, basePages[0].SHA256, "基线转换")
	var fidB int64
	if err := s.DB.QueryRow(`INSERT INTO findings(vulnclass, severity) VALUES ('att-owner-b','low') RETURNING id`).Scan(&fidB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.DB.Exec(`DELETE FROM findings WHERE id = $1`, fidB) }) //nolint:errcheck
	if _, err := s.Save(ctx, fidB, "shot.png", bytes.NewReader(todoPNGVariant("owner-b"))); err != nil {
		t.Fatal(err)
	}

	// 归属伪造：ID 属于 fidA，却以 fidB 的 finding_id 完成解析并试图落库。
	spoof := *attA
	spoof.FindingID = fidB
	if _, err := p.convert(ctx, &spoof); err == nil {
		t.Fatal("跨 finding 归属写入必须被拒")
	}
	if rows, err := s.DB.ListAttachmentPagesForAttachment(fidB, "shot.png"); err != nil || len(rows) != 0 {
		t.Fatalf("被拒后不得写入目标 finding 页图: rows=%+v err=%v", rows, err)
	}
	if rows, err := s.DB.ListAttachmentPagesForAttachment(fidA, "shot.png"); err != nil || len(rows) != 1 || rows[0].Hash != basePages[0].SHA256 {
		t.Fatalf("被拒后源 finding 基线页图不应被改: rows=%+v err=%v", rows, err)
	}

	// task_id 与 findings.task_id 不一致也必须被拒（与 InsertFindingAttachment 同口径）。
	wrongTask := int64(987654321)
	spoofTask := *attA
	spoofTask.TaskID = &wrongTask
	if _, err := p.convert(ctx, &spoofTask); err == nil {
		t.Fatal("task_id 与 finding 归属不一致必须被拒")
	}
	if rows, err := s.DB.ListAttachmentPagesForAttachment(fidA, "shot.png"); err != nil || len(rows) != 1 || rows[0].Hash != basePages[0].SHA256 {
		t.Fatalf("错误 task_id 被拒后基线页图不得受损: rows=%+v err=%v", rows, err)
	}
	todoMustExist(t, imgs, basePages[0].SHA256, "越权被拒后基线页图")
}
