package renderstore

import (
	"encoding/binary"
	"testing"
)

// renderstore 性能基线（优化#12）：Save 每次都要整图 SHA-256 + fsync，Open 每次
// 都要整图重算 SHA-256 做完整性校验（防落盘损坏）。这两条是渲染图读写链路的
// 固定开销，也是「重复校验」优化项的对照基线。
//
// 纪律：只给对比基准，不内置阈值断言。

// benchPNG 造一张结构合法的 PNG 头（magic + IHDR 宽高）并补 payload 字节
// ——本包只做结构性校验（magic/IHDR/尺寸），不解码像素，因此不需要真实图像
// 数据即可量到 Save/Open 的完整开销（含整图哈希）。
func benchPNG(w, h uint32, payload int) []byte {
	buf := make([]byte, 24+payload)
	copy(buf[:8], pngMagic)
	binary.BigEndian.PutUint32(buf[8:12], 13) // IHDR 数据长度
	copy(buf[12:16], "IHDR")
	binary.BigEndian.PutUint32(buf[16:20], w)
	binary.BigEndian.PutUint32(buf[20:24], h)
	for i := 24; i < len(buf); i++ {
		buf[i] = byte(i % 251)
	}
	return buf
}

func BenchmarkPNGDimensions(b *testing.B) {
	png := benchPNG(1280, 720, 0)
	b.ReportAllocs()
	b.SetBytes(int64(len(png)))
	for i := 0; i < b.N; i++ {
		if _, _, err := PNGDimensions(png); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSave 量内容寻址幂等分支（同内容重复 Save ⇒ os.Stat 命中后直返）。
func BenchmarkSave(b *testing.B) {
	s := New(b.TempDir())
	png := benchPNG(1280, 720, 64*1024)
	if _, err := s.Save(png); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(png)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.Save(png); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSaveDistinct 量真落盘分支（每轮改一个字节 ⇒ 新哈希 ⇒ 临时文件 +
// fsync + rename 全走一遍）。
func BenchmarkSaveDistinct(b *testing.B) {
	s := New(b.TempDir())
	base := benchPNG(1280, 720, 64*1024)
	b.ReportAllocs()
	b.SetBytes(int64(len(base)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		png := append([]byte(nil), base...)
		binary.BigEndian.PutUint32(png[24:28], uint32(i))
		if _, err := s.Save(png); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkOpen(b *testing.B) {
	s := New(b.TempDir())
	png := benchPNG(1280, 720, 64*1024)
	hash, err := s.Save(png)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(png)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f, _, err := s.Open(hash)
		if err != nil {
			b.Fatal(err)
		}
		f.Close()
	}
}

func BenchmarkReadAll(b *testing.B) {
	s := New(b.TempDir())
	png := benchPNG(1280, 720, 256*1024)
	hash, err := s.Save(png)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(png)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.ReadAll(hash); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkSaveThenOpenRoundTrip 跑一次「落盘 → 校验读回」的完整往返，供
// 「重复校验是否可省」的改动前后对比。
func BenchmarkSaveThenOpenRoundTrip(b *testing.B) {
	s := New(b.TempDir())
	png := benchPNG(800, 600, 32*1024)
	b.ReportAllocs()
	b.SetBytes(int64(len(png)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		hash, err := s.Save(png)
		if err != nil {
			b.Fatal(err)
		}
		f, _, err := s.Open(hash)
		if err != nil {
			b.Fatal(err)
		}
		f.Close()
	}
}
