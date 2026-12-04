package renderstore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// 最小合法 PNG：magic + IHDR（宽高 1x1），无需完整 IDAT——本包只校验到 IHDR。
func fakePNG(w, h int) []byte {
	b := make([]byte, 24)
	copy(b, pngMagic)
	copy(b[12:], "IHDR")
	b[16] = byte(w >> 24)
	b[17] = byte(w >> 16)
	b[18] = byte(w >> 8)
	b[19] = byte(w)
	b[20] = byte(h >> 24)
	b[21] = byte(h >> 16)
	b[22] = byte(h >> 8)
	b[23] = byte(h)
	return b
}

func TestSaveAndReadBack(t *testing.T) {
	s := New(t.TempDir())
	png := fakePNG(800, 600)
	hash, err := s.Save(png)
	if err != nil {
		t.Fatalf("Save: %v", err)
	}
	if len(hash) != 64 {
		t.Errorf("hash 形态: %q", hash)
	}
	// 前缀目录落盘
	if _, err := os.Stat(filepath.Join(s.Dir, "images", hash[:2], hash+".png")); err != nil {
		t.Errorf("前缀路径未落盘: %v", err)
	}
	// 同内容幂等：重存同哈希
	if h2, _ := s.Save(png); h2 != hash {
		t.Errorf("重存哈希漂移: %s != %s", h2, hash)
	}
	// 读回一致
	back, err := s.ReadAll(hash)
	if err != nil || !bytes.Equal(back, png) {
		t.Errorf("读回不一致: %v", err)
	}
	// 尺寸解析
	w, h, err := PNGDimensions(png)
	if err != nil || w != 800 || h != 600 {
		t.Errorf("PNGDimensions: %dx%d err=%v", w, h, err)
	}
}

func TestSaveRejectsBadPNG(t *testing.T) {
	s := New(t.TempDir())
	if _, err := s.Save([]byte("not a png")); err == nil {
		t.Error("非 PNG 应拒收")
	}
	if _, err := s.Save(pngMagic); err == nil { // 截断
		t.Error("截断 PNG 应拒收")
	}
	if _, err := s.Save(fakePNG(0, 10)); err == nil {
		t.Error("零宽应拒收")
	}
	// Open/Remove 的 hash 形态校验
	if _, _, err := s.Open("../evil"); err == nil {
		t.Error("非法 hash 应拒绝")
	}
	if err := s.Remove("zz"); err == nil {
		t.Error("非法 hash 应拒绝")
	}
}

func TestRemoveMissingIsNoop(t *testing.T) {
	s := New(t.TempDir())
	hash, err := s.Save(fakePNG(3, 3))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(hash); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := s.Remove(hash); err != nil { // 再删 = 幂等
		t.Errorf("删除不存在应视为已删: %v", err)
	}
}
