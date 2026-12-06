// Package miniprogram 实现 K-11 微信小程序测试的 wxapkg 解包面。
//
// 边界（硬性，任务卡口径）：解包是**纯本地文件操作**——输入 wxapkg 字节，
// 输出产物目录；一切上限（输入大小/文件数/总大小/文件名长度）硬编码常量，
// 解包中途超限立即中止并清理已写文件（防 zip 炸弹）；产物只读展示，本包
// 不提供任何在线编辑面。
//
// wxapkg 容器格式（公开文档口径，逐字节校验不猜）：
//
//	[0]=0xBE 魔数；[1:5]=uint32 版本(1)；[5:9]=uint32 索引段长；
//	[9:13]=uint32 数据段长；[13]=0xED 结尾魔数；
//	随后索引段：uint32 文件数 N × (uint32 名长, 名, uint32 偏移, uint32 大小)；
//	数据段按偏移/大小取内容。
package miniprogram

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// 解包上限（防炸弹四件套；超限即中止并清理，绝不部分产出）。
const (
	MaxInputBytes  = 256 << 20 // 输入 wxapkg 大小上限 256MB
	MaxFiles       = 20000     // 文件数上限
	MaxTotalBytes  = 512 << 20 // 解包总大小上限 512MB
	MaxFileNameLen = 256       // 单文件名长度上限
)

var (
	ErrUnpackBadFormat  = errors.New("wxapkg: 格式不合法（魔数/段长校验失败）")
	ErrUnpackTooLarge   = errors.New("wxapkg: 超过解包上限（防炸弹闸）")
	ErrUnpackBadName    = errors.New("wxapkg: 产物文件名非法（路径逃逸拒绝）")
	ErrUnpackNotWxapkg  = errors.New("wxapkg: 扩展名非 .wxapkg")
	ErrUnpackEmptyAppID = errors.New("wxapkg: appID 为空")
)

// headerWxapkg 是容器头十三字节（魔数对 0xBE…0xED）。
const (
	markHead byte = 0xBE
	markTail byte = 0xED
)

// UnpackInto 把 wxapkgPath 解到 root/<appID>/（K-11 卡面 Unpack 的落地面：
// root 由调用方按产物目录约定解析注入——server 用 wsResolve(artifacts/miniprogram)）。
// 沙箱纪律：先解到 root/.unpack-<随机>/ 临时目录，全部成功后原子改名挂到
// <appID>；任何一步失败清理临时目录，不部分产出。
func UnpackInto(root, wxapkgPath, appID string) (string, error) {
	if strings.TrimSpace(appID) == "" {
		return "", ErrUnpackEmptyAppID
	}
	if !strings.HasSuffix(strings.ToLower(wxapkgPath), ".wxapkg") {
		return "", ErrUnpackNotWxapkg
	}
	st, err := os.Stat(wxapkgPath)
	if err != nil {
		return "", fmt.Errorf("wxapkg: 读取失败: %w", err)
	}
	if st.Size() > MaxInputBytes {
		return "", fmt.Errorf("%w: 输入 %d 字节 > %d", ErrUnpackTooLarge, st.Size(), MaxInputBytes)
	}
	raw, err := os.ReadFile(wxapkgPath)
	if err != nil {
		return "", err
	}
	files, err := parseWxapkg(raw)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", err
	}
	suffix := make([]byte, 6)
	if _, err := rand.Read(suffix); err != nil {
		return "", err
	}
	tmp := filepath.Join(root, fmt.Sprintf(".unpack-%x", suffix))
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return "", err
	}
	clean := func() { _ = os.RemoveAll(tmp) }
	var total int64
	for i, f := range files {
		if i >= MaxFiles {
			clean()
			return "", fmt.Errorf("%w: 文件数 %d > %d", ErrUnpackTooLarge, i+1, MaxFiles)
		}
		if err := safeJoin(tmp, f.Name); err != nil {
			clean()
			return "", err
		}
		total += int64(len(f.Data))
		if total > MaxTotalBytes {
			clean()
			return "", fmt.Errorf("%w: 解包总量 %d 字节 > %d", ErrUnpackTooLarge, total, MaxTotalBytes)
		}
		dst := filepath.Join(tmp, filepath.FromSlash(f.Name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			clean()
			return "", err
		}
		if err := os.WriteFile(dst, f.Data, 0o644); err != nil {
			clean()
			return "", err
		}
	}
	outDir := filepath.Join(root, appID)
	// 已有产物目录：先移除再挂新（重解包=覆盖语义，产物只读展示由面负责）。
	if err := os.RemoveAll(outDir); err != nil {
		clean()
		return "", err
	}
	if err := os.Rename(tmp, outDir); err != nil {
		clean()
		return "", err
	}
	return outDir, nil
}

// wxapkgFile 是索引段的一条产物。
type wxapkgFile struct {
	Name string
	Data []byte
}

// parseWxapkg 按容器格式切出产物清单（逐字段校验，超限即错）。
func parseWxapkg(raw []byte) ([]wxapkgFile, error) {
	if len(raw) < 14 {
		return nil, ErrUnpackBadFormat
	}
	if raw[0] != markHead || raw[13] != markTail {
		return nil, ErrUnpackBadFormat
	}
	ver := binary.BigEndian.Uint32(raw[1:5])
	if ver != 1 {
		return nil, fmt.Errorf("%w: 头版本 %d 不支持", ErrUnpackBadFormat, ver)
	}
	indexLen := binary.BigEndian.Uint32(raw[5:9])
	bodyLen := binary.BigEndian.Uint32(raw[9:13])
	if uint64(indexLen)+uint64(bodyLen)+14 != uint64(len(raw)) {
		return nil, fmt.Errorf("%w: 段长与实际不符（index=%d body=%d total=%d）",
			ErrUnpackBadFormat, indexLen, bodyLen, len(raw))
	}
	// 解析上限前置：索引段本身也吃炸弹预算（N 个假条目=内存炸弹）。
	if uint64(indexLen) > uint64(MaxTotalBytes) {
		return nil, fmt.Errorf("%w: 索引段 %d 字节异常", ErrUnpackTooLarge, indexLen)
	}
	index := raw[14 : 14+indexLen]
	if len(index) < 4 {
		return nil, ErrUnpackBadFormat
	}
	count := binary.BigEndian.Uint32(index[0:4])
	if count > MaxFiles {
		return nil, fmt.Errorf("%w: 文件数 %d > %d", ErrUnpackTooLarge, count, MaxFiles)
	}
	pos := 4
	var out []wxapkgFile
	for i := uint32(0); i < count; i++ {
		if pos+4 > len(index) {
			return nil, ErrUnpackBadFormat
		}
		nameLen := binary.BigEndian.Uint32(index[pos : pos+4])
		pos += 4
		if nameLen == 0 || nameLen > MaxFileNameLen || pos+int(nameLen)+8 > len(index) {
			return nil, fmt.Errorf("%w: 第 %d 条目名长 %d 非法", ErrUnpackBadFormat, i, nameLen)
		}
		name := string(index[pos : pos+int(nameLen)])
		pos += int(nameLen)
		off := binary.BigEndian.Uint32(index[pos : pos+4])
		pos += 4
		size := binary.BigEndian.Uint32(index[pos : pos+4])
		pos += 4
		if uint64(off)+uint64(size) > uint64(bodyLen) {
			return nil, fmt.Errorf("%w: 条目 %q 越界（off=%d size=%d body=%d）",
				ErrUnpackBadFormat, name, off, size, bodyLen)
		}
		if err := safeName(name); err != nil {
			return nil, err
		}
		data := raw[14+indexLen+off : 14+indexLen+off+size]
		out = append(out, wxapkgFile{Name: name, Data: data})
	}
	return out, nil
}

// safeName 拒绝路径逃逸名（绝对路径/.. 段/反斜杠/NUL）。
func safeName(name string) error {
	if strings.ContainsAny(name, "\\\x00") {
		return fmt.Errorf("%w: %q", ErrUnpackBadName, name)
	}
	clean := filepath.Clean("/" + name) // 以 / 锚定后 Clean，吃掉 .. 语义
	if strings.HasPrefix(clean, "/..") || filepath.IsAbs(name) {
		return fmt.Errorf("%w: %q", ErrUnpackBadName, name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return fmt.Errorf("%w: %q", ErrUnpackBadName, name)
		}
	}
	return nil
}

// safeJoin 二次防线：沙箱内目标路径必须仍在沙箱内（与 safeName 双闸）。
func safeJoin(sandbox, name string) error {
	dst := filepath.Join(sandbox, filepath.FromSlash(name))
	rel, err := filepath.Rel(sandbox, dst)
	if err != nil || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("%w: %q", ErrUnpackBadName, name)
	}
	return nil
}
