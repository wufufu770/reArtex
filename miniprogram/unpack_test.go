// K-11 wxapkg 解包面测试：容器格式逐字段校验（魔数/段长/越界）、防炸弹四件套
// （输入大小/文件数/总量/文件名）、路径逃逸双闸、沙箱清理纪律（失败不部分产出）。
package miniprogram

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildWxapkg 按容器格式构造一份合法 wxapkg 字节（测试夹具）。
func buildWxapkg(t *testing.T, files map[string]string) []byte {
	t.Helper()
	type entry struct {
		name string
		off  uint32
		size uint32
	}
	var names []string
	total := uint32(0)
	for n := range files {
		names = append(names, n)
		total += uint32(len(files[n]))
	}
	// 稳定顺序（便于断言）。
	for i := 0; i < len(names); i++ {
		for j := i + 1; j < len(names); j++ {
			if names[j] < names[i] {
				names[i], names[j] = names[j], names[i]
			}
		}
	}
	var body bytes.Buffer
	entries := make([]entry, 0, len(names))
	for _, n := range names {
		data := files[n]
		entries = append(entries, entry{name: n, off: uint32(body.Len()), size: uint32(len(data))})
		body.WriteString(data)
	}
	var index bytes.Buffer
	binary.Write(&index, binary.BigEndian, uint32(len(entries)))
	for _, e := range entries {
		binary.Write(&index, binary.BigEndian, uint32(len(e.name)))
		index.WriteString(e.name)
		binary.Write(&index, binary.BigEndian, e.off)
		binary.Write(&index, binary.BigEndian, e.size)
	}
	var out bytes.Buffer
	out.WriteByte(0xBE)
	binary.Write(&out, binary.BigEndian, uint32(1)) // 头版本
	binary.Write(&out, binary.BigEndian, uint32(index.Len()))
	binary.Write(&out, binary.BigEndian, uint32(body.Len()))
	out.WriteByte(0xED)
	out.Write(index.Bytes())
	out.Write(body.Bytes())
	return out.Bytes()
}

func mustUnpack(t *testing.T, root string, blob []byte, appID string) string {
	t.Helper()
	src := filepath.Join(t.TempDir(), "in.wxapkg")
	if err := os.WriteFile(src, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	outDir, err := UnpackInto(root, src, appID)
	if err != nil {
		t.Fatalf("解包失败: %v", err)
	}
	return outDir
}

func TestUnpackHappyPath(t *testing.T) {
	root := t.TempDir()
	blob := buildWxapkg(t, map[string]string{
		"app.js":               "App({})",
		"pages/index/index.js": "wx.request({url:'https://x.example.com'})",
		"app.json":             `{"pages":["pages/index/index"]}`,
	})
	outDir := mustUnpack(t, root, blob, "wx1111111111")
	for _, rel := range []string{"app.js", "pages/index/index.js", "app.json"} {
		if _, err := os.Stat(filepath.Join(outDir, rel)); err != nil {
			t.Fatalf("产物缺失 %s: %v", rel, err)
		}
	}
	// 产物挂在 root/<appID> 下（沿用产物目录约定）。
	if filepath.Base(outDir) != "wx1111111111" {
		t.Fatalf("产物目录应为 <appID>，got %s", outDir)
	}
	// 沙箱临时目录已消失（成功后原子改名）。
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".unpack-") {
			t.Fatalf("成功解包后不应残留沙箱目录: %s", e.Name())
		}
	}
	// 重解包 = 覆盖语义。
	blob2 := buildWxapkg(t, map[string]string{"app.js": "App({v2:true})"})
	outDir2 := mustUnpack(t, root, blob2, "wx1111111111")
	data, _ := os.ReadFile(filepath.Join(outDir2, "app.js"))
	if string(data) != "App({v2:true})" {
		t.Fatalf("重解包应覆盖，got %q", data)
	}
}

func TestUnpackRejectsBadInputs(t *testing.T) {
	root := t.TempDir()
	tmp := t.TempDir()
	// 扩展名词表闸。
	src := filepath.Join(tmp, "in.bin")
	os.WriteFile(src, []byte("whatever"), 0o644)
	if _, err := UnpackInto(root, src, "wxX"); !errors.Is(err, ErrUnpackNotWxapkg) {
		t.Fatalf("非 .wxapkg 扩展应拒绝，got %v", err)
	}
	// 空 appID。
	src = filepath.Join(tmp, "in.wxapkg")
	os.WriteFile(src, buildWxapkg(t, map[string]string{"a.js": "x"}), 0o644)
	if _, err := UnpackInto(root, src, " "); !errors.Is(err, ErrUnpackEmptyAppID) {
		t.Fatalf("空 appID 应拒绝，got %v", err)
	}
	// 坏魔数（0xBE/0xED 对）。
	bad := buildWxapkg(t, map[string]string{"a.js": "x"})
	bad[0] = 0xCE
	os.WriteFile(src, bad, 0o644)
	if _, err := UnpackInto(root, src, "wxX"); !errors.Is(err, ErrUnpackBadFormat) {
		t.Fatalf("坏魔数应 ErrUnpackBadFormat，got %v", err)
	}
	// 头版本 !=1。
	bad = buildWxapkg(t, map[string]string{"a.js": "x"})
	binary.BigEndian.PutUint32(bad[1:5], 9)
	os.WriteFile(src, bad, 0o644)
	if _, err := UnpackInto(root, src, "wxX"); !errors.Is(err, ErrUnpackBadFormat) {
		t.Fatalf("未知头版本应拒绝，got %v", err)
	}
	// 段长与实际不符（截断体）。
	bad = buildWxapkg(t, map[string]string{"a.js": "x"})
	bad = bad[:len(bad)-1]
	os.WriteFile(src, bad, 0o644)
	if _, err := UnpackInto(root, src, "wxX"); !errors.Is(err, ErrUnpackBadFormat) {
		t.Fatalf("截断体应拒绝，got %v", err)
	}
	// 条目越界（off/size 超出 body 段）。
	// 直接构造：合法头+假索引。
	var out bytes.Buffer
	out.WriteByte(0xBE)
	binary.Write(&out, binary.BigEndian, uint32(1))
	idx := func() []byte {
		var b bytes.Buffer
		binary.Write(&b, binary.BigEndian, uint32(1))
		binary.Write(&b, binary.BigEndian, uint32(4))
		b.WriteString("a.js")
		binary.Write(&b, binary.BigEndian, uint32(0))
		binary.Write(&b, binary.BigEndian, uint32(1<<20)) // size 越界
		return b.Bytes()
	}()
	binary.Write(&out, binary.BigEndian, uint32(len(idx)))
	binary.Write(&out, binary.BigEndian, uint32(4))
	out.WriteByte(0xED)
	out.Write(idx)
	out.WriteString("body")
	os.WriteFile(src, out.Bytes(), 0o644)
	if _, err := UnpackInto(root, src, "wxX"); !errors.Is(err, ErrUnpackBadFormat) {
		t.Fatalf("条目越界应拒绝，got %v", err)
	}
}

// 卡面验收②前半：恶意构造的解包炸弹被上限拦截。
func TestUnpackBombGuards(t *testing.T) {
	root := t.TempDir()
	tmp := t.TempDir()
	// 文件数超限：声明 count > MaxFiles（不需要真塞 N 个条目——count 字段校验前置）。
	var out bytes.Buffer
	out.WriteByte(0xBE)
	binary.Write(&out, binary.BigEndian, uint32(1))
	idx := func() []byte {
		var b bytes.Buffer
		binary.Write(&b, binary.BigEndian, uint32(MaxFiles+1)) // 假文件数
		return b.Bytes()
	}()
	binary.Write(&out, binary.BigEndian, uint32(len(idx)))
	binary.Write(&out, binary.BigEndian, uint32(0))
	out.WriteByte(0xED)
	out.Write(idx)
	src := filepath.Join(tmp, "bomb.wxapkg")
	os.WriteFile(src, out.Bytes(), 0o644)
	if _, err := UnpackInto(root, src, "wxBomb"); !errors.Is(err, ErrUnpackTooLarge) {
		t.Fatalf("文件数炸弹应 ErrUnpackTooLarge，got %v", err)
	}
	// 失败后无部分产出：root 无 appID 目录、无 .unpack-* 残留。
	if _, err := os.Stat(filepath.Join(root, "wxBomb")); !os.IsNotExist(err) {
		t.Fatalf("失败解包不应有产物目录")
	}
	entries, _ := os.ReadDir(root)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".unpack-") {
			t.Fatalf("失败解包不应残留沙箱目录: %s", e.Name())
		}
	}
}

// 卡面验收③的面：产物文件名路径逃逸双闸（safeName + safeJoin）。
func TestUnpackRejectsPathEscape(t *testing.T) {
	root := t.TempDir()
	parent := filepath.Dir(root) // 逃逸目标在 root 外
	tmp := t.TempDir()
	src := filepath.Join(tmp, "evil.wxapkg")
	blob := buildWxapkg(t, map[string]string{
		"../evil.txt": "pwned",
		"a.js":        "ok",
	})
	if err := os.WriteFile(src, blob, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := UnpackInto(root, src, "wxEvil")
	if !errors.Is(err, ErrUnpackBadName) {
		t.Fatalf("路径逃逸名应 ErrUnpackBadName，got %v", err)
	}
	// 逃逸目标不存在；失败解包无部分产出。
	if _, e := os.Stat(filepath.Join(parent, "evil.txt")); !os.IsNotExist(e) {
		t.Fatalf("路径逃逸产物落到了沙箱外！")
	}
	if _, e := os.Stat(filepath.Join(root, "wxEvil")); !os.IsNotExist(e) {
		t.Fatalf("失败解包不应有产物目录")
	}
}
