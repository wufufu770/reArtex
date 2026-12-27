// Package renderstore 是渲染图的内容寻址存取（0.15.183 F-08）：PNG 字节按
// SHA-256 前缀目录落盘（与 evidence.Store 的 blobs 同构），哈希即键、同图只存
// 一份。元数据（来源 finding/kind/side）在 db.render_images，本包只管字节。
//
// 入口强制 PNG 合法性校验（magic + IHDR 尺寸可解析）：坏图宁可拒收，不把
// 下载时才发现损坏的半成品留给报告端。
package renderstore

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Store 是一个根目录下的内容寻址 PNG 库。
type Store struct {
	Dir string
}

// New 返回以 dir 为根的存图库（目录惰性创建）。
func New(dir string) *Store { return &Store{Dir: dir} }

// hashPath 校验 hash 形态（64 位小写 hex）并给出两级前缀落盘路径。
func hashPath(dir, hash string) (string, error) {
	if len(hash) != 64 {
		return "", errors.New("invalid render image hash")
	}
	if _, err := hex.DecodeString(hash); err != nil || strings.ToLower(hash) != hash {
		return "", errors.New("invalid render image hash")
	}
	return filepath.Join(dir, "images", hash[:2], hash+".png"), nil
}

// pngMagic 是 PNG 文件签名；IHDR 固定是第一个数据块（偏移 8..36）。
var pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

// PNGDimensions 解析 PNG IHDR 的宽高（偏移 16 起各 4 字节大端）。不整包解码
// ——出图方是我们自己的渲染管线，只需要结构性校验。
func PNGDimensions(png []byte) (w, h int, err error) {
	if len(png) < 24 || !bytesEqual(png[:8], pngMagic) {
		return 0, 0, errors.New("不是合法的 PNG（magic 不符）")
	}
	if string(png[12:16]) != "IHDR" {
		return 0, 0, errors.New("PNG 首块不是 IHDR")
	}
	w = int(binary.BigEndian.Uint32(png[16:20]))
	h = int(binary.BigEndian.Uint32(png[20:24]))
	if w <= 0 || h <= 0 {
		return 0, 0, fmt.Errorf("PNG 尺寸非法：%dx%d", w, h)
	}
	return w, h, nil
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Save 校验并落盘一张 PNG，返回其内容哈希。同哈希已存在时直接复用（内容寻
// 址语义），写入走临时文件 + rename 的原子路径。
func (s *Store) Save(png []byte) (string, error) {
	w, h, err := PNGDimensions(png)
	if err != nil {
		return "", err
	}
	_ = w
	_ = h
	sum := sha256.Sum256(png)
	hash := hex.EncodeToString(sum[:])
	path, err := hashPath(s.Dir, hash)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(path); err == nil {
		return hash, nil // 已存在：内容寻址幂等
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	// 唯一临时文件名：并发同内容 Save 不争同一个固定 .tmp。
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+hash+".*.tmp")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(png); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	// 落盘 fsync：rename 前确保字节真正写入介质，避免崩溃后留下同名的空/半截图。
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	return hash, nil
}

// Open 按哈希打开一张已存图；逐字节计算 SHA-256 与文件名的哈希比对，
// 不符即报错（防落盘损坏/截断静默流转到报告端），校验通过后将文件游标
// 复位到开头返回，供调用方直接读取。
func (s *Store) Open(hash string) (*os.File, int64, error) {
	path, err := hashPath(s.Dir, hash)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		f.Close()
		return nil, 0, fmt.Errorf("渲染图哈希计算失败: %w", err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != hash {
		f.Close()
		return nil, 0, fmt.Errorf("渲染图 SHA-256 校验失败: 期望 %s，实际 %s", hash, got)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, n, nil
}

// ReadAll 按哈希读整张图（DOCX 嵌图走这里，量级单图几 MB 可接受）。
func (s *Store) ReadAll(hash string) ([]byte, error) {
	f, size, err := s.Open(hash)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, size)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, fmt.Errorf("渲染图读取不完整: %w", err)
	}
	return buf, nil
}

// Remove 按哈希删字节文件（GC/级联清理用；文件不存在视为已删）。
func (s *Store) Remove(hash string) error {
	path, err := hashPath(s.Dir, hash)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
