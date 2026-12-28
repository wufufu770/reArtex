package server

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"
)

// Workspace file manager — browse / view / edit / download / upload / delete the
// shared work dir (s.m.dir), where all agents write their artifacts. Every path is
// confined to the work dir root (traversal via ".." is neutralised). All routes sit
// behind requireAuth (see Handler()).
//
// P2-5：wsResolve 的 EvalSymlinks 与后续 Stat/ReadFile/RemoveAll 之间存在
// TOCTOU（叶节点或中间目录换链可逃逸工作区）。所有读写删下载改走 os.Root +
// O_NOFOLLOW 的 fd 操作，并在已打开 fd 上用 /proc/self/fd 复核内核解析的真实
// 路径仍落在真实工作区内，且校验 fd 是常规文件/目录。

const (
	maxWorkspaceRead   = 2 << 20   // 2 MiB: files bigger than this aren't inlined for view/edit (download instead)
	maxWorkspaceUpload = 512 << 20 // 512 MiB per upload request
)

// wsPostResolveHook 仅供回归测试在 wsResolve 校验通过后、受控打开前注入叶节点换链。
var wsPostResolveHook func()

// wsResolve maps a user-supplied relative path to an absolute path INSIDE the work
// dir. It returns ok=false if the path would escape the root. filepath.Clean on a
// rooted copy collapses any ".." so nothing can climb above the root.
func (s *Server) wsResolve(rel string) (string, bool) {
	base := filepath.Clean(s.m.dir)
	rel = strings.TrimPrefix(strings.TrimSpace(rel), "/")
	clean := filepath.Clean("/" + rel) // e.g. "/a/../../etc" → "/etc" (still rooted at "/")
	abs := filepath.Clean(filepath.Join(base, clean))
	if abs != base && !strings.HasPrefix(abs, base+string(os.PathSeparator)) {
		return "", false
	}
	// 上方注释说 Clean 收敛 ".." 故爬不出根——那只对词法成立，工作目录内的
	// 符号链接仍可指向根外。须解析真实路径后再判。
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", false
	}
	realAbs, err := filepath.EvalSymlinks(abs)
	if err != nil {
		realAbs, err = resolveExistingAncestor(abs)
		if err != nil {
			return "", false
		}
	}
	if realAbs != realBase && !strings.HasPrefix(realAbs, realBase+string(os.PathSeparator)) {
		return "", false
	}
	return abs, true
}

// wsResolveChecked 在 wsResolve 的词法路径基础上再次解析真实路径并复核工作区边界；
// 若在校验后发生换链则拒绝。测试钩子 wsPostResolveHook 模拟「校验后、受控打开前」
// 的叶节点替换窗口。
func (s *Server) wsResolveChecked(rel string) (string, bool) {
	abs, ok := s.wsResolve(rel)
	if !ok {
		return "", false
	}
	if wsPostResolveHook != nil {
		wsPostResolveHook()
	}
	realBase, err := filepath.EvalSymlinks(filepath.Clean(s.m.dir))
	if err != nil {
		return "", false
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		real, err = resolveExistingAncestor(abs)
		if err != nil {
			return "", false
		}
	}
	if !withinDir(real, realBase) {
		return "", false
	}
	return abs, true
}

func resolveExistingAncestor(path string) (string, error) {
	cur := path
	for {
		if p, err := filepath.EvalSymlinks(cur); err == nil {
			return p, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no existing ancestor for %s", path)
		}
		cur = parent
	}
}

// wsRel renders an absolute path back as a workspace-relative path (forward slashes).
func (s *Server) wsRel(abs string) string {
	base := filepath.Clean(s.m.dir)
	rel, err := filepath.Rel(base, abs)
	if err != nil || rel == "." {
		return ""
	}
	return filepath.ToSlash(rel)
}

// checkWorkspaceFD 在已打开的 fd 上做最终防线：类型（常规文件/目录）与
// /proc/self/fd 内核解析出的真实路径必须仍落在真实工作区内（Linux）。
func (s *Server) checkWorkspaceFD(f *os.File, wantDir bool) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if wantDir {
		if !info.IsDir() {
			return errors.New("工作区目标不是目录")
		}
	} else if !info.Mode().IsRegular() {
		return errors.New("工作区目标不是常规文件")
	}
	if runtime.GOOS == "linux" {
		realBase, err := filepath.EvalSymlinks(filepath.Clean(s.m.dir))
		if err != nil {
			return err
		}
		fdReal, err := filepath.EvalSymlinks("/proc/self/fd/" + strconv.Itoa(int(f.Fd())))
		if err != nil {
			return fmt.Errorf("工作区 fd 实路径校验失败: %w", err)
		}
		if !withinDir(fdReal, realBase) {
			return fmt.Errorf("工作区 fd 实路径越界: %s", fdReal)
		}
	}
	return nil
}

// clearWorkspaceNonBlock 在 checkWorkspaceFD 确认是常规文件后清除 O_NONBLOCK，
// 恢复常规文件句柄的阻塞 I/O 语义。syscall.SetNonblock 的 fd 参数在 Unix 为 int、
// Windows 为 syscall.Handle，用反射转换以在单一文件内保持跨平台可编译。
func clearWorkspaceNonBlock(f *os.File) error {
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

// openWorkspaceControlled 统一受控打开工作区常规文件：os.Root.OpenFile 对每级
// 父目录用 openat(O_NOFOLLOW|O_DIRECTORY)、叶节点带 O_NOFOLLOW|O_NONBLOCK，
// 再经 checkWorkspaceFD 做 /proc/self/fd 实路径与常规文件复核，通过后清掉
// O_NONBLOCK。O_NONBLOCK 防止 agent 预置的 FIFO 在打开阶段永久阻塞且无法被
// ctx 唤醒（S3-23B 发现 2）；Windows 侧无 O_NONBLOCK 语义，先 Lstat 拒非普通文件。
func (s *Server) openWorkspaceControlled(abs string, flags int) (*os.File, error) {
	rel := s.wsRel(abs)
	if rel == "" {
		return nil, errors.New("不能在工作区根上执行文件操作")
	}
	root, err := os.OpenRoot(filepath.Clean(s.m.dir))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	openFlags := flags | openNoFollow
	if runtime.GOOS != "windows" {
		openFlags |= syscall.O_NONBLOCK
	} else if st, err := root.Lstat(rel); err == nil && !st.Mode().IsRegular() {
		return nil, errors.New("工作区目标不是常规文件")
	}
	f, err := root.OpenFile(rel, openFlags, 0o644)
	if err != nil {
		return nil, err
	}
	if err := s.checkWorkspaceFD(f, false); err != nil {
		_ = f.Close()
		return nil, err
	}
	if runtime.GOOS != "windows" {
		if err := clearWorkspaceNonBlock(f); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

// openWorkspaceDirControlled 受控打开工作区目录句柄并做 fd 实路径复核。
// 与 openWorkspaceControlled 同口径：非 Windows 用 O_NONBLOCK 打开，避免 agent
// 预置的 FIFO 在打开阶段永久阻塞（S3-24A 发现 1/2，wsList/wsUpload 也会被挂死）；
// Windows 无 O_NONBLOCK 语义，先 Lstat 拒非目录。checkWorkspaceFD 通过后清掉
// O_NONBLOCK 恢复常规 I/O 语义。
func (s *Server) openWorkspaceDirControlled(abs string) (*os.File, error) {
	root, err := os.OpenRoot(filepath.Clean(s.m.dir))
	if err != nil {
		return nil, err
	}
	defer root.Close()
	rel := s.wsRel(abs)
	if rel == "" {
		rel = "."
	}
	openFlags := os.O_RDONLY
	if runtime.GOOS != "windows" {
		openFlags |= syscall.O_NONBLOCK
	} else if st, err := root.Lstat(rel); err == nil && !st.Mode().IsDir() {
		return nil, errors.New("工作区目标不是目录")
	}
	f, err := root.OpenFile(rel, openFlags, 0)
	if err != nil {
		return nil, err
	}
	if err := s.checkWorkspaceFD(f, true); err != nil {
		_ = f.Close()
		return nil, err
	}
	if runtime.GOOS != "windows" {
		if err := clearWorkspaceNonBlock(f); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return f, nil
}

type wsEntry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Dir   bool   `json:"dir"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"` // unix millis
}

// GET /api/workspace/list?path=<rel>
func (s *Server) wsList(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolveChecked(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	f, err := s.openWorkspaceDirControlled(abs)
	if err != nil {
		writeErr(w, 404, "路径不存在或不是目录")
		return
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	out := make([]wsEntry, 0, len(ents))
	for _, e := range ents {
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, wsEntry{
			Name:  e.Name(),
			Path:  s.wsRel(filepath.Join(abs, e.Name())),
			Dir:   e.IsDir(),
			Size:  info.Size(),
			MTime: info.ModTime().UnixMilli(),
		})
	}
	// 目录在前，各自按名称排序。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "entries": out})
}

// GET /api/workspace/read?path=<rel> — inline text for view/edit. Binary or oversize
// files return {binary:true}/{too_large:true} with no content (use download instead).
func (s *Server) wsRead(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolveChecked(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	f, err := s.openWorkspaceControlled(abs, os.O_RDONLY)
	if err != nil {
		writeErr(w, 404, "文件不存在或不可读")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if fi.Size() > maxWorkspaceRead {
		writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "size": fi.Size(), "too_large": true, "binary": true})
		return
	}
	data, err := io.ReadAll(io.LimitReader(f, maxWorkspaceRead))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "size": fi.Size(), "binary": true})
		return
	}
	writeJSON(w, 200, map[string]any{"path": s.wsRel(abs), "size": fi.Size(), "binary": false, "content": string(data)})
}

// POST /api/workspace/write  {path, content} — create/overwrite a text file.
func (s *Server) wsWrite(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	abs, ok := s.wsResolveChecked(req.Path)
	rel := s.wsRel(abs)
	if !ok || rel == "" {
		writeErr(w, 400, "非法路径")
		return
	}
	root, err := os.OpenRoot(filepath.Clean(s.m.dir))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	if st, err := root.Lstat(rel); err == nil {
		if st.IsDir() {
			writeErr(w, 400, "目标是目录")
			return
		}
		if st.Mode()&os.ModeSymlink != 0 {
			writeErr(w, 400, "不允许写入符号链接")
			return
		}
	}
	if err := root.MkdirAll(filepath.ToSlash(filepath.Dir(rel)), 0o755); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	f, err := s.openWorkspaceControlled(abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		writeErr(w, 400, "目标文件不可写或命中安全策略: "+err.Error())
		return
	}
	_, werr := io.WriteString(f, req.Content)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		writeErr(w, 500, "写入失败")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": s.wsRel(abs)})
}

// POST /api/workspace/mkdir  {path}
func (s *Server) wsMkdir(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Path string `json:"path"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	abs, ok := s.wsResolveChecked(req.Path)
	rel := s.wsRel(abs)
	if !ok || rel == "" {
		writeErr(w, 400, "非法路径")
		return
	}
	root, err := os.OpenRoot(filepath.Clean(s.m.dir))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	if err := root.MkdirAll(rel, 0o755); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": s.wsRel(abs)})
}

// DELETE /api/workspace/delete?path=<rel> — removes a file or a directory tree
// (confined to the work dir; the root itself can't be deleted).
func (s *Server) wsDelete(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolveChecked(r.URL.Query().Get("path"))
	rel := s.wsRel(abs)
	if !ok || rel == "" {
		writeErr(w, 400, "非法路径")
		return
	}
	root, err := os.OpenRoot(filepath.Clean(s.m.dir))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	defer root.Close()
	st, err := root.Lstat(rel)
	if err != nil {
		writeErr(w, 404, "路径不存在")
		return
	}
	if st.Mode()&os.ModeSymlink != 0 {
		writeErr(w, 400, "不允许删除符号链接")
		return
	}
	if st.IsDir() {
		// Root.OpenRoot / Root.RemoveAll 在 Linux 上通过 openat(O_NOFOLLOW|O_DIRECTORY)
		// 逐段打开目录并以 unlinkat 受控删除，绝不跟随换出的软链。
		droot, err := root.OpenRoot(rel)
		if err != nil {
			writeErr(w, 400, "目录不可删除或命中安全策略")
			return
		}
		_ = droot.Close()
		f, err := s.openWorkspaceDirControlled(abs)
		if err != nil {
			writeErr(w, 400, "目录实路径越界或命中安全策略")
			return
		}
		_ = f.Close()
		if err := root.RemoveAll(rel); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	} else if st.Mode().IsRegular() {
		// fd 级 O_NOFOLLOW + /proc/self/fd 复核，拒绝校验后叶节点换链。
		f, err := s.openWorkspaceControlled(abs, os.O_RDONLY)
		if err != nil {
			writeErr(w, 400, "文件不可删除或命中安全策略")
			return
		}
		_ = f.Close()
		if err := root.Remove(rel); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
	} else {
		writeErr(w, 400, "不支持删除该类型")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// GET /api/workspace/download?path=<rel> — stream a file as an attachment.
func (s *Server) wsDownload(w http.ResponseWriter, r *http.Request) {
	abs, ok := s.wsResolveChecked(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	f, err := s.openWorkspaceControlled(abs, os.O_RDONLY)
	if err != nil {
		writeErr(w, 404, "文件不存在")
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		writeErr(w, 404, "文件不存在")
		return
	}
	name := filepath.Base(abs)
	// RFC 5987 filename* keeps non-ASCII names intact; plain filename is the fallback.
	w.Header().Set("Content-Disposition", "attachment; filename=\""+sanitizeFilename(name)+"\"; filename*=UTF-8''"+url.PathEscape(name))
	// 直接复用已受控打开的 fd，不再按路径重开（http.ServeFile 会重新按路径打开，留 TOCTOU 窗口）。
	http.ServeContent(w, r, name, fi.ModTime(), f)
}

// POST /api/workspace/upload?path=<dir> — multipart form field "file" (one or more).
func (s *Server) wsUpload(w http.ResponseWriter, r *http.Request) {
	dirAbs, ok := s.wsResolveChecked(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, 400, "非法路径")
		return
	}
	dirF, err := s.openWorkspaceDirControlled(dirAbs)
	if err != nil {
		writeErr(w, 400, "目标目录不存在或命中安全策略")
		return
	}
	_ = dirF.Close()
	r.Body = http.MaxBytesReader(w, r.Body, maxWorkspaceUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		writeErr(w, 400, "解析上传失败或超出大小限制："+err.Error())
		return
	}
	files := r.MultipartForm.File["file"]
	if len(files) == 0 {
		writeErr(w, 400, "缺少上传文件(表单字段 file)")
		return
	}
	saved := 0
	for _, hdr := range files {
		name := filepath.Base(hdr.Filename) // strip any path component
		if name == "" || name == "." || name == ".." {
			continue
		}
		destAbs, okd := s.wsResolve(filepath.Join(s.wsRel(dirAbs), name))
		if !okd {
			continue
		}
		if err := s.saveWorkspaceUpload(hdr, destAbs); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		saved++
	}
	writeJSON(w, 200, map[string]any{"uploaded": saved})
}

// saveWorkspaceUpload 走统一受控打开（os.Root openat O_NOFOLLOW|O_DIRECTORY +
// /proc/self/fd 复核），消除 wsResolve 与上传落盘之间的换链窗口。
func (s *Server) saveWorkspaceUpload(hdr *multipart.FileHeader, dest string) error {
	src, err := hdr.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := s.openWorkspaceControlled(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, src)
	return err
}

func saveUpload(hdr *multipart.FileHeader, dest string) error {
	src, err := hdr.Open()
	if err != nil {
		return err
	}
	defer src.Close()
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC|openNoFollow, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, src)
	return err
}

// sanitizeFilename strips characters unsafe for a Content-Disposition filename token.
func sanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\"", "")
	name = strings.ReplaceAll(name, "\\", "")
	name = strings.ReplaceAll(name, "\n", "")
	name = strings.ReplaceAll(name, "\r", "")
	return name
}
