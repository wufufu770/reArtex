package server

// docx image() 嵌图单元测试（0.15.183 F-08）：media 分区/关系/Content_Types/
// drawing 引用四处对齐 + 超宽等比缩 + 图题。纯内存，不碰 PG。

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"strings"
	"testing"
)

func testPNG(w, h int) []byte {
	b := make([]byte, 24)
	copy(b, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	copy(b[12:], "IHDR")
	binary.BigEndian.PutUint32(b[16:], uint32(w))
	binary.BigEndian.PutUint32(b[20:], uint32(h))
	return b
}

func TestDocxBuilderImageEmbedsMedia(t *testing.T) {
	png := testPNG(500, 400)
	b := newDocxBuilder()
	b.headerFooter("t")
	b.image(png, "红框标注：password 行")
	out, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	ar, err := zip.NewReader(bytes.NewReader(out), int64(len(out)))
	if err != nil {
		t.Fatal(err)
	}
	get := func(name string) ([]byte, bool) {
		for _, f := range ar.File {
			if f.Name == name {
				r, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				var buf bytes.Buffer
				buf.ReadFrom(r)
				r.Close()
				return buf.Bytes(), true
			}
		}
		return nil, false
	}
	// media 分区字节原样
	media, ok := get("word/media/image1.png")
	if !ok || !bytes.Equal(media, png) {
		t.Fatalf("media 分区缺失或字节不符（%d bytes）", len(media))
	}
	ct, _ := get("[Content_Types].xml")
	if !strings.Contains(string(ct), `<Default Extension="png" ContentType="image/png"/>`) {
		t.Error("Content_Types 缺 png Default")
	}
	rels, _ := get("word/_rels/document.xml.rels")
	if !strings.Contains(string(rels), `Id="rIdArtexImg1"`) || !strings.Contains(string(rels), `Target="media/image1.png"`) {
		t.Error("rels 缺图片关系")
	}
	doc, _ := get("word/document.xml")
	ds := string(doc)
	if !strings.Contains(ds, `r:embed="rIdArtexImg1"`) || !strings.Contains(ds, "<wp:inline") {
		t.Error("document 缺 drawing 嵌帧")
	}
	// 500px 未超 600 上限 → 原尺寸 EMU
	if !strings.Contains(ds, `cx="4762500"`) { // 500*9525
		t.Error("EMU 宽不符")
	}
	if !strings.Contains(ds, "红框标注：password 行") {
		t.Error("图题缺失")
	}
}

func TestDocxBuilderImageScalesWide(t *testing.T) {
	b := newDocxBuilder()
	b.image(testPNG(1200, 600), "")
	out, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	ar, _ := zip.NewReader(bytes.NewReader(out), int64(len(out)))
	var doc strings.Builder
	for _, f := range ar.File {
		if f.Name == "word/document.xml" {
			r, _ := f.Open()
			buf := make([]byte, f.UncompressedSize64)
			r.Read(buf)
			r.Close()
			doc.Write(buf)
		}
	}
	ds := doc.String()
	if !strings.Contains(ds, `cx="5715000"`) { // 600*9525
		t.Errorf("超宽应缩到 600px，got: %s", ds[strings.Index(ds, "wp:extent")-10:strings.Index(ds, "wp:extent")+80])
	}
	// 等比：600/1200 * 600h = 300 → 2857500
	if !strings.Contains(ds, `cy="2857500"`) {
		t.Error("等比高度不符")
	}
}

func TestDocxBuilderNoImageNoMedia(t *testing.T) {
	out, err := newDocxBuilder().para("hi").build()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("image/png")) || bytes.Contains(out, []byte("media/")) {
		t.Error("无图不应产 media 相关内容")
	}
}

// TestDocxBuilderImageMultiOrder 两张图：image1/image2 命名与关系一一对应。
func TestDocxBuilderImageMultiOrder(t *testing.T) {
	b := newDocxBuilder()
	b.image(testPNG(10, 10), "第一").
		image(testPNG(20, 20), "第二")
	out, err := b.build()
	if err != nil {
		t.Fatal(err)
	}
	ar, _ := zip.NewReader(bytes.NewReader(out), int64(len(out)))
	names := map[string]bool{}
	for _, f := range ar.File {
		if strings.HasPrefix(f.Name, "word/media/") {
			names[f.Name] = true
		}
	}
	if !names["word/media/image1.png"] || !names["word/media/image2.png"] {
		t.Fatalf("media 命名: %v", names)
	}
	var rels string
	for _, f := range ar.File {
		if f.Name == "word/_rels/document.xml.rels" {
			r, _ := f.Open()
			buf := make([]byte, f.UncompressedSize64)
			r.Read(buf)
			r.Close()
			rels = string(buf)
		}
	}
	if !strings.Contains(rels, `Id="rIdArtexImg2"`) {
		t.Error("第二张图关系缺失")
	}
}
