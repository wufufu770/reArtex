package agent

// 表格文件（xlsx/csv）里的资产提取（方案 v10 §9 E2-5）——根治「baidu-src.xlsx
// 被当域名入库」：agent 把工作区文件喂给 import_assets_from_file，由这里解析出
// 真实 host/IP，而不是把文件名塞进 domain。零第三方依赖：xlsx 按 zip+xml 直读
// （sharedStrings + 第一个 sheet），csv 用标准库。

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/xml"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// xlsx 解压/提取上界：zip 压缩比可极高（zip bomb），必须按解压后的字节数封顶。
const (
	maxXLSXUncompressedEntry = 16 << 20 // 单个 xml entry 解压上限 16 MiB
	maxXLSXTotalUncompressed = 32 << 20 // 所有已读 entry 解压上限 32 MiB
	maxXLSXSharedStrings     = 50000    // sharedStrings 条目上限
	maxXLSXSheetCells        = 100000   // 提取单元格上限
	maxXLSXCellTextBytes     = 4096     // 单个单元格/共享字符串文本上限
	maxTabularFileBytes      = 10 << 20 // 输入文件大小上限 10 MiB
	maxCSVRecords            = 400000   // CSV 行数上限（防止逐行解析无界耗时）
)

// hostHit 是从表格里提取出的一个候选资产。
type HostHit struct {
	Kind string `json:"kind"` // domain | ip | url
	Raw  string `json:"raw"`
	Host string `json:"host"` // 归一后的登记对象（domain 或 IP；url 取 host）
}

var (
	hostTokenRe = regexp.MustCompile(`(?:https?://[^\s"'<>,;]+)|(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)+)`)
	ipTokenRe   = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	// 与 db.ValidateAssetDomain 的文件后缀黑名单同口径的粗筛：含常见文件后缀的
	// token 不当域名（精确校验由 db 层闸做）。
	fileishRe = regexp.MustCompile(`(?i)\.(xlsx?|docx?|pptx?|pdf|zip|rar|7z|t?gz|csv|json|xml|ya?ml|txt|md|log|sql|exe|dll|bin|iso|img|apk)([?#].*)?$`)
)

// ParseTabularHosts 保留原签名（server/asset_import.go 的私有临时文件调用）。
func ParseTabularHosts(path string) ([]HostHit, error) {
	return ParseTabularHostsCtx(context.Background(), path)
}

// openTabularControlled 以受控 fd 打开待解析的常规文件：
//   - os.Root.OpenFile 在 Unix 逐段 O_NOFOLLOW|O_DIRECTORY、叶节点 O_NOFOLLOW，
//     O_NONBLOCK 避免 FIFO 在打开阶段永久挂死；
//   - 在已打开的 fd 上 Stat 校验 Mode().IsRegular() 与 10MB 上限，
//     不再按路径 os.Stat + os.Open（消除 TOCTOU 换链与设备节点读）；
//   - Linux 经 /proc/self/fd 复核内核解析出的真实路径仍是「父目录实路径 + 文件基名」，
//     通过后清掉 O_NONBLOCK 恢复常规 I/O 语义。
func openTabularControlled(path string) (*os.File, int64, error) {
	if path == "" {
		return nil, 0, fmt.Errorf("文件路径为空")
	}
	clean := filepath.Clean(path)
	parent, base := filepath.Dir(clean), filepath.Base(clean)
	root, err := os.OpenRoot(parent)
	if err != nil {
		return nil, 0, err
	}
	defer root.Close()
	flags := os.O_RDONLY
	if runtime.GOOS != "windows" {
		flags |= syscall.O_NONBLOCK
	}
	f, err := root.OpenFile(base, flags, 0)
	if err != nil {
		return nil, 0, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, 0, fmt.Errorf("不是常规文件（拒绝 FIFO/软链/设备节点）")
	}
	if fi.Size() > maxTabularFileBytes {
		_ = f.Close()
		return nil, 0, fmt.Errorf("文件超过 10MB 上限")
	}
	if runtime.GOOS == "linux" {
		realParent, err := filepath.EvalSymlinks(parent)
		if err != nil {
			_ = f.Close()
			return nil, 0, fmt.Errorf("文件父目录实路径校验失败: %w", err)
		}
		fdReal, err := filepath.EvalSymlinks("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
		if err != nil {
			_ = f.Close()
			return nil, 0, fmt.Errorf("文件 fd 实路径校验失败: %w", err)
		}
		if fdReal != filepath.Join(realParent, base) {
			_ = f.Close()
			return nil, 0, fmt.Errorf("文件 fd 实路径与预期不一致，拒绝读取")
		}
	}
	if err := clearTabularNonBlock(f); err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, fi.Size(), nil
}

// clearTabularNonBlock 在常规文件校验通过后清 O_NONBLOCK；用反射适配
// syscall.SetNonblock 在 Unix(int) 与 Windows(syscall.Handle) 的 fd 类型差异。
func clearTabularNonBlock(f *os.File) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	fn := reflect.ValueOf(syscall.SetNonblock)
	var setErr error
	if err := raw.Control(func(fd uintptr) {
		arg := reflect.ValueOf(fd).Convert(fn.Type().In(0))
		out := fn.Call([]reflect.Value{arg, reflect.ValueOf(false)})
		if !out[0].IsNil() {
			setErr = out[0].Interface().(error)
		}
	}); err != nil {
		return err
	}
	return setErr
}

// ParseTabularHostsCtx 解析 xlsx/csv 文件，提取去重后的候选资产（≤500 条）；
// 全程响应 ctx 取消，FIFO/软链/设备节点一律快速拒绝。
func ParseTabularHostsCtx(ctx context.Context, path string) ([]HostHit, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path = strings.TrimSpace(path)
	f, size, err := openTabularControlled(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var cells []string
	if strings.HasSuffix(strings.ToLower(path), ".csv") {
		cells, err = readCSVCells(ctx, f)
	} else {
		cells, err = readXLSXCells(ctx, f, size)
	}
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	out := []HostHit{}
	add := func(kind, raw, host string) {
		host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
		if host == "" || seen[host] || fileishRe.MatchString(host) {
			return
		}
		if net.ParseIP(host) != nil {
			seen[host] = true
			out = append(out, HostHit{Kind: "ip", Raw: raw, Host: host})
			return
		}
		if strings.Contains(host, ".") && !strings.ContainsAny(host, " \t") {
			seen[host] = true
			out = append(out, HostHit{Kind: kind, Raw: raw, Host: host})
		}
	}
	for _, c := range cells {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if c == "" {
			continue
		}
		if u, err := url.Parse(strings.TrimSpace(c)); err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" {
			add("url", c, u.Hostname())
			continue
		}
		for _, tok := range hostTokenRe.FindAllString(c, -1) {
			if strings.HasPrefix(tok, "http://") || strings.HasPrefix(tok, "https://") {
				if u, err := url.Parse(tok); err == nil && u.Host != "" {
					add("url", tok, u.Hostname())
				}
				continue
			}
			add("domain", tok, tok)
		}
		for _, ip := range ipTokenRe.FindAllString(c, -1) {
			add("ip", ip, ip)
		}
		if len(out) >= 500 {
			break
		}
	}
	return out, nil
}

// readCSVCells 从已受控打开的 fd 逐行读取单元格文本，逐行检查 ctx 与行数上限。
func readCSVCells(ctx context.Context, f *os.File) ([]string, error) {
	r := csv.NewReader(f)
	out := []string{}
	for rows := 0; ; rows++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if rows >= maxCSVRecords {
			return nil, fmt.Errorf("CSV 行数超过 %d 上限", maxCSVRecords)
		}
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		out = append(out, rec...)
	}
	return out, nil
}

// safeXLSXEntryName 拒绝含 ".."、绝对路径或反斜杠的 zip entry，防路径穿越。
func safeXLSXEntryName(name string) bool {
	if name == "" || strings.HasPrefix(name, "/") || strings.HasPrefix(name, `\`) ||
		strings.Contains(name, "..") || strings.Contains(name, `\`) {
		return false
	}
	return true
}

// readXLSXCells 从已受控打开的 fd 直读 xlsx（zip.NewReader，不再按路径重开）：
// sharedStrings + 第一个 worksheet 的全部单元格，解压上界保持不变。
func readXLSXCells(ctx context.Context, f *os.File, size int64) ([]string, error) {
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return nil, fmt.Errorf("不是有效的 xlsx（zip）文件: %w", err)
	}
	var shared []string
	var sheetData []byte
	totalUncompressed := 0
	for _, zf := range zr.File {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if !safeXLSXEntryName(zf.Name) {
			return nil, fmt.Errorf("xlsx zip entry 路径非法: %q", zf.Name)
		}
		switch zf.Name {
		case "xl/sharedStrings.xml":
			if zf.FileInfo().IsDir() {
				continue
			}
			rc, e := zf.Open()
			if e != nil {
				continue
			}
			// LimitReader 封顶单 entry 的解压字节数；多读 1 字节用于判定超限。
			limited := &io.LimitedReader{R: rc, N: maxXLSXUncompressedEntry + 1}
			shared = parseSharedStrings(ctx, limited)
			rc.Close()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			totalUncompressed += maxXLSXUncompressedEntry + 1 - int(limited.N)
			if totalUncompressed > maxXLSXTotalUncompressed {
				return nil, fmt.Errorf("xlsx 解压内容超过 %d 字节上限", maxXLSXTotalUncompressed)
			}
		case "xl/worksheets/sheet1.xml", "xl/worksheets/sheet.xml":
			if zf.FileInfo().IsDir() {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			rc, e := zf.Open()
			if e != nil {
				continue
			}
			data, rerr := io.ReadAll(io.LimitReader(rc, maxXLSXUncompressedEntry+1))
			rc.Close()
			if rerr != nil {
				return nil, fmt.Errorf("读取 xlsx sheet 失败: %w", rerr)
			}
			if len(data) > maxXLSXUncompressedEntry {
				return nil, fmt.Errorf("xlsx sheet1.xml 解压超过 %d 字节上限", maxXLSXUncompressedEntry)
			}
			totalUncompressed += len(data)
			if totalUncompressed > maxXLSXTotalUncompressed {
				return nil, fmt.Errorf("xlsx 解压内容超过 %d 字节上限", maxXLSXTotalUncompressed)
			}
			sheetData = data
		}
	}
	if sheetData == nil {
		return nil, fmt.Errorf("xlsx 里没有找到 sheet1.xml")
	}
	cells := parseSheetCells(ctx, sheetData, shared)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return cells, nil
}

// parseSharedStrings 抽 <si><t>…</t></si> 文本（输入与条目数均有上界）。
func parseSharedStrings(ctx context.Context, r io.Reader) []string {
	out := []string{}
	dec := xml.NewDecoder(io.LimitReader(r, maxXLSXUncompressedEntry))
	inSI := false
	var buf strings.Builder
	inT := false
	for {
		if len(out) >= maxXLSXSharedStrings {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil
		}
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "si":
				inSI, buf = true, strings.Builder{}
			case "t":
				if inSI {
					inT = true
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "si":
				if inSI {
					out = append(out, buf.String())
					inSI = false
				}
			case "t":
				inT = false
			}
		case xml.CharData:
			if inSI && inT && buf.Len() < maxXLSXCellTextBytes {
				room := maxXLSXCellTextBytes - buf.Len()
				if len(t) > room {
					t = t[:room]
				}
				buf.Write(t)
			}
		}
	}
	return out
}

// parseSheetCells 抽每个 <c> 的文本（t="s" 走 sharedStrings，其余取 <v>）。
func parseSheetCells(ctx context.Context, data []byte, shared []string) []string {
	out := []string{}
	dec := xml.NewDecoder(bytes.NewReader(data))
	inC, inV := false, false
	isShared := false
	var val strings.Builder
	flush := func() {
		if !inC {
			return
		}
		s := strings.TrimSpace(val.String())
		if isShared {
			if i, e := fmtSatoi(s); e == nil && i >= 0 && i < len(shared) {
				s = shared[i]
			} else {
				s = ""
			}
		}
		if s != "" {
			out = append(out, s)
		}
		inC, inV, isShared = false, false, false
		val = strings.Builder{}
	}
	for len(out) < maxXLSXSheetCells {
		if ctx.Err() != nil {
			return nil
		}
		tok, err := dec.Token()
		if err != nil {
			break
		}
		switch t := tok.(type) {
		case xml.StartElement:
			switch t.Name.Local {
			case "c":
				flush()
				inC = true
				isShared = attrVal(t, "t") == "s"
			case "v":
				if inC {
					inV = true
					val = strings.Builder{}
				}
			}
		case xml.EndElement:
			switch t.Name.Local {
			case "c":
				flush()
			case "v":
				inV = false
			}
		case xml.CharData:
			if inC && inV && val.Len() < maxXLSXCellTextBytes {
				room := maxXLSXCellTextBytes - val.Len()
				if len(t) > room {
					t = t[:room]
				}
				val.Write(t)
			}
		}
	}
	flush()
	return out
}

func attrVal(se xml.StartElement, name string) string {
	for _, a := range se.Attr {
		if a.Name.Local == name {
			return a.Value
		}
	}
	return ""
}

// fmtSatoi 是解析 sharedStrings 下标的小工具（避免为它引 strconv 到多处）。
func fmtSatoi(s string) (int, error) {
	n := 0
	if s == "" {
		return 0, fmt.Errorf("empty")
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("not number")
		}
		n = n*10 + int(c-'0')
	}
	return n, nil
}
