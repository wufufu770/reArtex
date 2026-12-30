//go:build !windows

package server

// S3-23B 发现 2：workspace 受控打开未带 O_NONBLOCK，agent 可写工作区内预置的
// FIFO 会让读/写/下载/上传请求永久挂起，ctx 也无法唤醒。先钉快速拒绝断言。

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

func r23bCallQuickly(t *testing.T, name string, call func() *httptest.ResponseRecorder) *httptest.ResponseRecorder {
	t.Helper()
	type outcome struct{ rec *httptest.ResponseRecorder }
	ch := make(chan outcome, 1)
	go func() { ch <- outcome{call()} }()
	select {
	case got := <-ch:
		return got.rec
	case <-time.After(2 * time.Second):
		t.Fatalf("%s 在预置 FIFO 上挂起，必须快速拒绝", name)
		return nil
	}
}

func TestR23BWorkspaceFIFODoesNotHang(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("FIFO 挂起回归仅在 Linux 上执行")
	}
	ws := t.TempDir()
	s := &Server{m: &Manager{dir: ws}}
	pipe := filepath.Join(ws, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	t.Run("read", func(t *testing.T) {
		rec := r23bCallQuickly(t, "wsRead", func() *httptest.ResponseRecorder {
			return w3dDo(t, s.wsRead, http.MethodGet, "/api/workspace/read?path=pipe", "")
		})
		if rec.Code < 400 || rec.Code >= 500 {
			t.Fatalf("读 FIFO 必须快速拒绝，实得 %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("write", func(t *testing.T) {
		rec := r23bCallQuickly(t, "wsWrite", func() *httptest.ResponseRecorder {
			return w3dDo(t, s.wsWrite, http.MethodPost, "/api/workspace/write", `{"path":"pipe","content":"SHOULD-NOT-BLOCK"}`)
		})
		if rec.Code < 400 || rec.Code >= 500 {
			t.Fatalf("写 FIFO 必须快速拒绝，实得 %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("download", func(t *testing.T) {
		rec := r23bCallQuickly(t, "wsDownload", func() *httptest.ResponseRecorder {
			return w3dDo(t, s.wsDownload, http.MethodGet, "/api/workspace/download?path=pipe", "")
		})
		if rec.Code < 400 || rec.Code >= 500 {
			t.Fatalf("下载 FIFO 必须快速拒绝，实得 %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("upload", func(t *testing.T) {
		rec := r23bCallQuickly(t, "wsUpload", func() *httptest.ResponseRecorder {
			var body bytes.Buffer
			mw := multipart.NewWriter(&body)
			fw, err := mw.CreateFormFile("file", "pipe")
			if err != nil {
				t.Fatal(err)
			}
			_, _ = fw.Write([]byte("SHOULD-NOT-BLOCK"))
			_ = mw.Close()
			req := httptest.NewRequest(http.MethodPost, "/api/workspace/upload?path=", &body)
			req.Header.Set("Content-Type", mw.FormDataContentType())
			rec := httptest.NewRecorder()
			s.wsUpload(rec, req)
			return rec
		})
		if rec.Code == 200 {
			t.Fatalf("上传覆盖 FIFO 必须快速拒绝，实得 %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("delete", func(t *testing.T) {
		rec := r23bCallQuickly(t, "wsDelete", func() *httptest.ResponseRecorder {
			return w3dDo(t, s.wsDelete, http.MethodDelete, "/api/workspace/delete?path=pipe", "")
		})
		if rec.Code < 400 || rec.Code >= 500 {
			t.Fatalf("删除 FIFO 必须拒绝，实得 %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("controlled-open", func(t *testing.T) {
		ch := make(chan error, 1)
		go func() {
			f, err := s.openWorkspaceControlled(pipe, os.O_RDONLY)
			if f != nil {
				_ = f.Close()
			}
			ch <- err
		}()
		select {
		case err := <-ch:
			if err == nil {
				t.Fatal("openWorkspaceControlled 必须拒绝 FIFO")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("openWorkspaceControlled 打开 FIFO 挂起")
		}
	})
	// 已有读端常驻时，O_WRONLY 打开不会阻塞；仍须由 checkWorkspaceFD 拒绝非普通文件。
	t.Run("write-with-reader-attached", func(t *testing.T) {
		reader, err := os.OpenFile(pipe, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		rec := r23bCallQuickly(t, "wsWrite-with-reader", func() *httptest.ResponseRecorder {
			return w3dDo(t, s.wsWrite, http.MethodPost, "/api/workspace/write", `{"path":"pipe","content":"SHOULD-NOT-BLOCK"}`)
		})
		if rec.Code < 400 || rec.Code >= 500 {
			t.Fatalf("读端常驻时写 FIFO 也必须拒绝，实得 %d %s", rec.Code, rec.Body.String())
		}
	})
	// 常规文件在 checkWorkspaceFD 通过后必须清除 O_NONBLOCK，恢复阻塞 I/O 语义。
	t.Run("regular-file-nonblock-cleared", func(t *testing.T) {
		regular := filepath.Join(ws, "regular.txt")
		if err := os.WriteFile(regular, []byte("hello-r23b"), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := s.openWorkspaceControlled(regular, os.O_RDONLY)
		if err != nil {
			t.Fatalf("常规文件受控打开失败: %v", err)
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
			t.Fatalf("读 fd flags 失败: %v %v", err, fErr)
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
