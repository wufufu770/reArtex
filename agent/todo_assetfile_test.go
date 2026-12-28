//go:build !windows

// todo_assetfile_test.go：闭合替换后审查报告 §3.2「import_assets_from_file
// 不限常规文件、无 ctx（FIFO/软链）」的定向断言。
package agent

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// callTabular 在超时护栏下调用解析函数，避免 FIFO/设备节点把测试进程挂死。
func callTabular(t *testing.T, ctx context.Context, path string, withCtx bool) ([]HostHit, error) {
	t.Helper()
	type result struct {
		hits []HostHit
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		if withCtx {
			h, e := ParseTabularHostsCtx(ctx, path)
			ch <- result{h, e}
		} else {
			h, e := ParseTabularHosts(path)
			ch <- result{h, e}
		}
	}()
	select {
	case r := <-ch:
		return r.hits, r.err
	case <-time.After(3 * time.Second):
		t.Fatalf("解析超过 3s 未返回（疑似 FIFO/非普通文件挂死）: %s", path)
		return nil, nil
	}
}

func TestTodoAssetFileFIFORejectedFast(t *testing.T) {
	root := t.TempDir()
	fifo := filepath.Join(root, "fifo.csv")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	for _, withCtx := range []bool{true, false} {
		_, err := callTabular(t, context.Background(), fifo, withCtx)
		if err == nil {
			t.Fatalf("FIFO 命名 .csv 必须被拒绝（withCtx=%v）", withCtx)
		}
	}
	// 设备节点（/dev/null 以 .csv 命名路径也无法通过常规文件校验）。
	_, err := callTabular(t, context.Background(), "/dev/null", false)
	if err == nil {
		t.Fatal("设备节点必须被拒绝")
	}
}

func TestTodoAssetFileSymlinkOutsideRejected(t *testing.T) {
	root := t.TempDir()
	ws := filepath.Join(root, "workspace")
	if err := os.MkdirAll(filepath.Join(ws, "uploads"), 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(root, "outside.csv")
	if err := os.WriteFile(outside, []byte("host\nexample.com\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(ws, "uploads", "link.csv")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, withCtx := range []bool{true, false} {
		_, err := callTabular(t, context.Background(), link, withCtx)
		if err == nil {
			t.Fatalf("指向工作区外 .csv 的软链必须被拒绝（withCtx=%v）", withCtx)
		}
	}
	// 目录伪装 .csv 也必须在打开阶段快速拒绝。
	dir := filepath.Join(ws, "dir.csv")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := callTabular(t, context.Background(), dir, true); err == nil {
		t.Fatal("目录伪装 .csv 必须被拒绝")
	}
}

func TestTodoAssetFileNormalCSVAndXLSX(t *testing.T) {
	root := t.TempDir()
	csvPath := filepath.Join(root, "hosts.csv")
	csvBody := "name,asset\nexample.com,https://sub.example.org/path\n1.2.3.4,baidu-src.xlsx\n"
	if err := os.WriteFile(csvPath, []byte(csvBody), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, withCtx := range []bool{true, false} {
		hits, err := callTabular(t, context.Background(), csvPath, withCtx)
		if err != nil {
			t.Fatalf("正常 CSV 解析回归（withCtx=%v）: %v", withCtx, err)
		}
		want := map[string]bool{"example.com": false, "sub.example.org": false, "1.2.3.4": false}
		for _, h := range hits {
			if _, ok := want[h.Host]; ok {
				want[h.Host] = true
			}
			if strings.Contains(h.Host, "xlsx") {
				t.Fatalf("文件名形态 token 不应入库: %+v", h)
			}
		}
		for k, seen := range want {
			if !seen {
				t.Fatalf("CSV 缺少预期资产 %q: %+v", k, hits)
			}
		}
	}

	xlsxPath := filepath.Join(root, "hosts.xlsx")
	writeTestXLSX(t, xlsxPath, "shared.example.net")
	for _, withCtx := range []bool{true, false} {
		hits, err := callTabular(t, context.Background(), xlsxPath, withCtx)
		if err != nil {
			t.Fatalf("正常 XLSX 解析回归（withCtx=%v）: %v", withCtx, err)
		}
		found := false
		for _, h := range hits {
			if h.Host == "shared.example.net" {
				found = true
			}
		}
		if !found {
			t.Fatalf("XLSX 缺少预期资产 shared.example.net: %+v", hits)
		}
	}
}

func TestTodoAssetFileCtxCancelFast(t *testing.T) {
	root := t.TempDir()
	largeCSV := filepath.Join(root, "large.csv")
	buildCSVRows(t, largeCSV, maxCSVRecords/2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, err := ParseTabularHostsCtx(ctx, largeCSV)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消 ctx 必须返回 context.Canceled，实际: %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("已取消 ctx 未及时返回: %v", time.Since(start))
	}
	// XLSX 分支同样尊重 ctx。
	xlsxPath := filepath.Join(root, "hosts.xlsx")
	writeTestXLSX(t, xlsxPath, "shared.example.net")
	if _, err := ParseTabularHostsCtx(ctx, xlsxPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消 ctx 解析 XLSX 必须返回 context.Canceled，实际: %v", err)
	}
}

func TestTodoAssetFileCSVRowLimit(t *testing.T) {
	root := t.TempDir()
	largeCSV := filepath.Join(root, "too-many-rows.csv")
	buildCSVRows(t, largeCSV, maxCSVRecords+100)
	_, err := ParseTabularHostsCtx(context.Background(), largeCSV)
	if err == nil || !strings.Contains(err.Error(), "行数") {
		t.Fatalf("超过 CSV 行数上限必须拒绝，实际: %v", err)
	}
}

func buildCSVRows(t *testing.T, path string, rows int) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for i := 0; i < rows; i++ {
		fmt.Fprintf(&buf, "a%d.example.com\n", i)
		if buf.Len() >= 256<<10 {
			if _, err := f.Write(buf.Bytes()); err != nil {
				t.Fatal(err)
			}
			buf.Reset()
		}
	}
	if buf.Len() > 0 {
		if _, err := f.Write(buf.Bytes()); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeTestXLSX(t *testing.T, path, host string) {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	ss, err := zw.Create("xl/sharedStrings.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ss.Write([]byte(`<sst><si><t>` + host + `</t></si></sst>`)); err != nil {
		t.Fatal(err)
	}
	sh, err := zw.Create("xl/worksheets/sheet1.xml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sh.Write([]byte(`<worksheet><sheetData><row><c t="s"><v>0</v></c></row></sheetData></worksheet>`)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}
