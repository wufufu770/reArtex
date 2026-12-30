//go:build !windows

package server

// S3-24A 发现 1/2：openWorkspaceDirControlled 用 root.Open(rel) 未带 O_NONBLOCK，
// agent 在工作区预置 FIFO 后，wsList（GET /api/workspace/list?path=pipe）与
// wsUpload（POST /api/workspace/upload?path=pipe）会在打开目录句柄阶段永久挂死。
// 断言先于实现落地。

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestR24BWorkspaceDirFIFODoesNotHang(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("FIFO 挂起回归仅在 Linux 上执行")
	}
	ws := t.TempDir()
	s := &Server{m: &Manager{dir: ws}}
	pipe := filepath.Join(ws, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	t.Run("list", func(t *testing.T) {
		rec := r23bCallQuickly(t, "wsList", func() *httptest.ResponseRecorder {
			return w3dDo(t, s.wsList, http.MethodGet, "/api/workspace/list?path=pipe", "")
		})
		if rec.Code < 400 || rec.Code >= 500 {
			t.Fatalf("列目录 FIFO 必须快速拒绝，实得 %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("upload", func(t *testing.T) {
		rec := r23bCallQuickly(t, "wsUpload", func() *httptest.ResponseRecorder {
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			fw, err := mw.CreateFormFile("file", "note.txt")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fw.Write([]byte("SHOULD-NOT-BLOCK"))
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/workspace/upload?path=pipe", &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rec := httptest.NewRecorder()
			s.wsUpload(rec, req)
			return rec
		})
		if rec.Code == 200 {
			t.Fatalf("上传目标为 FIFO 必须快速拒绝，实得 %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("controlled-dir-open", func(t *testing.T) {
		ch := make(chan error, 1)
		go func() {
			f, err := s.openWorkspaceDirControlled(pipe)
			if f != nil {
				_ = f.Close()
			}
			ch <- err
		}()
		select {
		case err := <-ch:
			if err == nil {
				t.Fatal("openWorkspaceDirControlled 必须拒绝 FIFO")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("openWorkspaceDirControlled 打开 FIFO 挂起")
		}
	})
	// 常规目录在 checkWorkspaceFD 通过后必须清除 O_NONBLOCK。
	t.Run("regular-dir-nonblock-cleared", func(t *testing.T) {
		f, err := s.openWorkspaceDirControlled(ws)
		if err != nil {
			t.Fatalf("常规目录受控打开失败: %v", err)
		}
		defer f.Close()
		raw, err := f.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var flags int
		var fErr error
		if err := raw.Control(func(fd uintptr) {
			r0, _, errno := syscall.Syscall(syscall.SYS_FCNTL, fd, uintptr(syscall.F_GETFL), 0)
			if errno != 0 {
				fErr = errno
				return
			}
			flags = int(r0)
		}); err != nil || fErr != nil {
			t.Fatalf("读目录 fd flags 失败: %v %v", err, fErr)
		}
		if flags&syscall.O_NONBLOCK != 0 {
			t.Fatalf("checkWorkspaceFD 通过后必须清除 O_NONBLOCK，实得 flags=%#x", flags)
		}
	})
	st, err := os.Lstat(pipe)
	if err != nil || st.Mode()&os.ModeNamedPipe == 0 {
		t.Fatalf("FIFO 不应被上述请求改写/删除: err=%v mode=%v", err, st)
	}
}
