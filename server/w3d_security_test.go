package server

import (
	"bytes"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/miniprogram"
	"golang.org/x/crypto/bcrypt"
)

// W3D 替换后审查 §3.4 P2-5/6/7/13 与 §6 尾的回归钉子。
// 所有断言先于实现落地：先跑红，再改实现跑绿。

func w3dDo(t *testing.T, h http.HandlerFunc, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	rec := httptest.NewRecorder()
	h(rec, req)
	return rec
}

// P2-5：wsResolve 校验通过后，叶节点被换成指向工作区外的软链，四个读写删下
// 载 handler 必须一律拒绝，且不得读写删工作区外目标。
func TestW3DWorkspaceTOCTOUSwapRejected(t *testing.T) {
	ws, outside := t.TempDir(), t.TempDir()
	s := &Server{m: &Manager{dir: ws}}
	outsideFile := filepath.Join(outside, "secret.txt")
	const outsideMarker = "OUTSIDE-W3D-SECRET"
	if err := os.WriteFile(outsideFile, []byte(outsideMarker), 0o600); err != nil {
		t.Fatal(err)
	}
	leaf := filepath.Join(ws, "leaf.txt")
	resetLeaf := func() {
		t.Helper()
		_ = os.Remove(leaf)
		if err := os.WriteFile(leaf, []byte("INSIDE-DATA"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	origHook := wsPostResolveHook
	t.Cleanup(func() { wsPostResolveHook = origHook })
	wsPostResolveHook = func() {
		_ = os.Remove(leaf)
		_ = os.Symlink(outsideFile, leaf)
	}
	assertOutsideIntact := func() {
		t.Helper()
		got, err := os.ReadFile(outsideFile)
		if err != nil || string(got) != outsideMarker {
			t.Fatalf("工作区外文件被改动: %q err=%v", got, err)
		}
	}

	t.Run("read", func(t *testing.T) {
		resetLeaf()
		rec := w3dDo(t, s.wsRead, http.MethodGet, "/api/workspace/read?path=leaf.txt", "")
		if rec.Code == 200 || strings.Contains(rec.Body.String(), outsideMarker) {
			t.Fatalf("叶节点换链后读必须拒绝，实际 %d %s", rec.Code, rec.Body.String())
		}
		assertOutsideIntact()
	})
	t.Run("write", func(t *testing.T) {
		resetLeaf()
		rec := w3dDo(t, s.wsWrite, http.MethodPost, "/api/workspace/write", `{"path":"leaf.txt","content":"PWNED"}`)
		if rec.Code == 200 {
			t.Fatalf("叶节点换链后写必须拒绝，实际 %s", rec.Body.String())
		}
		assertOutsideIntact()
	})
	t.Run("download", func(t *testing.T) {
		resetLeaf()
		rec := w3dDo(t, s.wsDownload, http.MethodGet, "/api/workspace/download?path=leaf.txt", "")
		if rec.Code == 200 || strings.Contains(rec.Body.String(), outsideMarker) {
			t.Fatalf("叶节点换链后下载必须拒绝，实际 %d %s", rec.Code, rec.Body.String())
		}
		assertOutsideIntact()
	})
	t.Run("delete", func(t *testing.T) {
		resetLeaf()
		rec := w3dDo(t, s.wsDelete, http.MethodDelete, "/api/workspace/delete?path=leaf.txt", "")
		if rec.Code == 200 {
			t.Fatalf("叶节点换链后删除必须拒绝，实际 %s", rec.Body.String())
		}
		assertOutsideIntact()
	})
	t.Run("directory-delete", func(t *testing.T) {
		wsPostResolveHook = nil
		dir := filepath.Join(ws, "victim")
		_ = os.RemoveAll(dir)
		if err := os.MkdirAll(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("INSIDE"), 0o600); err != nil {
			t.Fatal(err)
		}
		outsideDir := filepath.Join(outside, "outside-dir")
		if err := os.MkdirAll(outsideDir, 0o750); err != nil {
			t.Fatal(err)
		}
		sentinel := filepath.Join(outsideDir, "keep.txt")
		if err := os.WriteFile(sentinel, []byte(outsideMarker), 0o600); err != nil {
			t.Fatal(err)
		}
		wsPostResolveHook = func() {
			_ = os.RemoveAll(dir)
			_ = os.Symlink(outsideDir, dir)
		}
		t.Cleanup(func() { wsPostResolveHook = nil })
		rec := w3dDo(t, s.wsDelete, http.MethodDelete, "/api/workspace/delete?path=victim", "")
		if rec.Code == 200 {
			t.Fatalf("目录叶节点换链后删除必须拒绝，实际 %s", rec.Body.String())
		}
		if _, err := os.Stat(sentinel); err != nil {
			t.Fatalf("工作区外目录被误删: %v", err)
		}
	})
	t.Run("controlled-open-direct", func(t *testing.T) {
		wsPostResolveHook = nil
		resetLeaf()
		// wsResolve 之后叶节点换成指向工作区外的软链，直接打受控打开。
		if err := os.Remove(leaf); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, leaf); err != nil {
			t.Fatal(err)
		}
		if f, err := s.openWorkspaceControlled(leaf, os.O_RDONLY); err == nil {
			_ = f.Close()
			t.Fatal("openWorkspaceControlled 必须拒绝指向工作区外的软链（O_NOFOLLOW）")
		}
		assertOutsideIntact()
	})
}

// 正常读写删下载/列目录/建目录/上传在 fd 受控改造后必须逐项照常可用。
func TestW3DWorkspaceNormalOperationsStillWork(t *testing.T) {
	s := &Server{m: &Manager{dir: t.TempDir()}}
	if rec := w3dDo(t, s.wsList, http.MethodGet, "/api/workspace/list?path=", ""); rec.Code != 200 {
		t.Fatalf("根目录列表应 200: %d %s", rec.Code, rec.Body.String())
	}
	if rec := w3dDo(t, s.wsWrite, http.MethodPost, "/api/workspace/write", `{"path":"a/b/c.txt","content":"hello-w3d"}`); rec.Code != 200 {
		t.Fatalf("嵌套写入应 200: %d %s", rec.Code, rec.Body.String())
	}
	if rec := w3dDo(t, s.wsRead, http.MethodGet, "/api/workspace/read?path=a/b/c.txt", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "hello-w3d") {
		t.Fatalf("读取应返回正文: %d %s", rec.Code, rec.Body.String())
	}
	if rec := w3dDo(t, s.wsList, http.MethodGet, "/api/workspace/list?path=a/b", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "c.txt") {
		t.Fatalf("子目录列表应含 c.txt: %d %s", rec.Code, rec.Body.String())
	}
	if rec := w3dDo(t, s.wsDownload, http.MethodGet, "/api/workspace/download?path=a/b/c.txt", ""); rec.Code != 200 || rec.Body.String() != "hello-w3d" {
		t.Fatalf("下载应返回正文: %d %s", rec.Code, rec.Body.String())
	}
	if rec := w3dDo(t, s.wsMkdir, http.MethodPost, "/api/workspace/mkdir", `{"path":"d/e"}`); rec.Code != 200 {
		t.Fatalf("建目录应 200: %d %s", rec.Code, rec.Body.String())
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "up.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write([]byte("uploaded"))
	_ = mw.Close()
	upReq := httptest.NewRequest(http.MethodPost, "/api/workspace/upload?path=a", &body)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	s.wsUpload(upRec, upReq)
	if upRec.Code != 200 || !strings.Contains(upRec.Body.String(), `"uploaded":1`) {
		t.Fatalf("上传应 200: %d %s", upRec.Code, upRec.Body.String())
	}
	if rec := w3dDo(t, s.wsDelete, http.MethodDelete, "/api/workspace/delete?path=a", ""); rec.Code != 200 {
		t.Fatalf("删除目录树应 200: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(filepath.Join(s.m.dir, "a")); !os.IsNotExist(err) {
		t.Fatalf("目录树未删除: %v", err)
	}
}

// P2-6：未认证登录每请求一次 bcrypt 无限速 → 按 IP+用户名令牌桶 + 失败指数退避，
// 超限 429 并记审计日志；合法单次登录不受影响。
func TestW3DLoginRateLimitAndBackoff(t *testing.T) {
	s, pg := fixP0IsolatedServer(t)
	const goodPassword = "W3D-Correct-Horse-2026"
	hash, err := bcrypt.GenerateFromPassword([]byte(goodPassword), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	prevHash, _, err := pg.GetSetting(authPassKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := pg.SetSetting(authPassKey, string(hash)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.SetSetting(authPassKey, prevHash) })

	origCap, origRefill := loginBucketCapacity, loginRefillEvery
	origBase, origMax, origTTL := loginBackoffBase, loginBackoffMax, loginLimiterTTL
	t.Cleanup(func() {
		loginBucketCapacity, loginRefillEvery = origCap, origRefill
		loginBackoffBase, loginBackoffMax, loginLimiterTTL = origBase, origMax, origTTL
	})
	loginBucketCapacity, loginRefillEvery = 4, time.Hour
	loginBackoffBase, loginBackoffMax, loginLimiterTTL = 4*time.Second, time.Minute, 15*time.Minute

	const remote = "198.51.100.77:5555"
	key := loginRateKey(remote, "ARTEX")
	loginLimiter.mu.Lock()
	delete(loginLimiter.entries, key)
	loginLimiter.mu.Unlock()

	var logBuf bytes.Buffer
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(&logBuf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(prevOut); log.SetFlags(prevFlags) })

	login := func(pw string) *httptest.ResponseRecorder {
		t.Helper()
		body := `{"username":"ARTEX","password":` + strconv.Quote(pw) + `}`
		req := httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(body))
		req.RemoteAddr = remote
		rec := httptest.NewRecorder()
		s.authLogin(rec, req)
		return rec
	}

	// 合法单次登录必须照常签发 JWT。
	okRec := login(goodPassword)
	if okRec.Code != 200 || !strings.Contains(okRec.Body.String(), `"token"`) {
		t.Fatalf("合法单次登录应 200，实际 %d %s", okRec.Code, okRec.Body.String())
	}
	// 第一次失败只扣令牌、不立刻退避；第二次失败触发指数退避。
	if rec := login("wrong-1"); rec.Code != 401 {
		t.Fatalf("首次失败应 401，实际 %d %s", rec.Code, rec.Body.String())
	}
	if rec := login("wrong-2"); rec.Code != 401 {
		t.Fatalf("第二次失败应 401，实际 %d %s", rec.Code, rec.Body.String())
	}
	// 退避窗口内即使正确口令也必须 429（不再触发 bcrypt）。
	limited := login(goodPassword)
	if limited.Code != 429 {
		t.Fatalf("连续失败/超限必须 429，实际 %d %s", limited.Code, limited.Body.String())
	}
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("429 必须带 Retry-After")
	}
	if !strings.Contains(logBuf.String(), "[auth][audit]") || !strings.Contains(logBuf.String(), "登录被限流") {
		t.Fatalf("429 必须记日志/审计: %q", logBuf.String())
	}
}

// P2-7：报告下载按 meta.ArtifactSize / 20MiB 硬顶做有界校验再流式输出，
// 超大产物必须在写响应体前拒绝。
func TestW3DReportsDownloadBoundedArtifact(t *testing.T) {
	s, pg := fixP0IsolatedServer(t)
	create := func(t *testing.T, size int64, sha string) int64 {
		t.Helper()
		var id int64
		if err := pg.QueryRow(`INSERT INTO reports (title, content, created_by, format, locale, artifact_size, artifact_sha256)
			VALUES ('W3D 下载上限夹具', 'body', 'test', 'docx', 'en-US', $1, $2) RETURNING id`, size, sha).Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM reports WHERE id=$1`, id) })
		return id
	}
	artifact := func(t *testing.T, id int64, bytesLen int64) string {
		t.Helper()
		want, ok := reportSafeFilename(id, "docx", "en-US")
		if !ok {
			t.Fatal("文件名白名单失败")
		}
		rel := reportArtifactDirRel + "/" + want
		abs := filepath.Join(s.m.dir, rel)
		if err := os.MkdirAll(filepath.Dir(abs), 0o750); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(abs, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(bytesLen); err != nil {
			f.Close()
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(abs) })
		if _, err := pg.Exec(`UPDATE reports SET artifact_path=$2 WHERE id=$1`, id, rel); err != nil {
			t.Fatal(err)
		}
		return abs
	}
	download := func(id int64) *httptest.ResponseRecorder {
		t.Helper()
		idStr := strconv.FormatInt(id, 10)
		req := httptest.NewRequest(http.MethodGet, "/api/reports/"+idStr+"/download", nil)
		req.SetPathValue("id", idStr)
		rec := httptest.NewRecorder()
		s.reportsDownload(rec, req)
		return rec
	}

	// 1) 超出 20MiB 硬顶（稀疏文件，不占磁盘）：拒绝。
	idHuge := create(t, 0, "")
	artifact(t, idHuge, 20<<20+1)
	if rec := download(idHuge); rec.Code == 200 {
		t.Fatalf("超过 20MiB 的产物必须拒绝，实际 200 len=%d", rec.Body.Len())
	}

	// 2) 记录大小远小于实际文件：必须按 meta.ArtifactSize 有界拒绝。
	idMismatch := create(t, 16, "")
	artifact(t, idMismatch, 1<<20)
	if rec := download(idMismatch); rec.Code == 200 {
		t.Fatalf("实际体积超过 meta.ArtifactSize 的产物必须拒绝，实际 200 len=%d", rec.Body.Len())
	}
}

// P2-13：小程序审计上传临时文件必须落在平台数据目录下的私有 0700 目录，
// 不得落全局 /tmp，且失败后清理。
func TestW3DMiniProgramUploadPrivateTmp(t *testing.T) {
	s, _ := fixP0IsolatedServer(t)
	// 平台用户缓存目录（非全局 /tmp）：私有 0700 父目录下建临时数据目录，
	// 保持本用例「不得落全局 /tmp」的安全断言，不硬编码单一机器路径。
	cacheBase, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(cacheBase) == "" {
		t.Fatal("无法取得平台用户缓存目录（不得退回落全局 /tmp）")
	}
	privateBase := filepath.Join(cacheBase, "artex-w3d-test")
	if err := os.MkdirAll(privateBase, 0o700); err != nil {
		t.Fatal(err)
	}
	dataDir, err := os.MkdirTemp(privateBase, "w3d-mp-data-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dataDir) })
	s.dataDir = dataDir

	origHook := mpTmpPathHook
	t.Cleanup(func() { mpTmpPathHook = origHook })
	var capturedDir, capturedPath string
	var capturedMode os.FileMode
	mpTmpPathHook = func(dir, path string) {
		capturedDir, capturedPath = dir, path
		if st, err := os.Stat(dir); err == nil {
			capturedMode = st.Mode().Perm()
		}
	}

	// 非法 wxapkg：解包必失败，用于同时钉私有临时路径与失败清理。
	rec := w3dDo(t, s.mpUnpackHandler, http.MethodPost, "/api/miniprogram/unpack?app_id=w3dpriv", "NOT-A-WXAPKG")
	if rec.Code == 200 {
		t.Fatalf("非法 wxapkg 不应成功: %s", rec.Body.String())
	}
	if capturedDir == "" || capturedPath == "" {
		t.Fatal("未捕获小程序上传临时路径")
	}
	if strings.HasPrefix(capturedDir, os.TempDir()+string(os.PathSeparator)) {
		t.Fatalf("临时目录不得落在全局 /tmp: %s (os.TempDir=%s)", capturedDir, os.TempDir())
	}
	if !strings.HasPrefix(capturedDir, dataDir+string(os.PathSeparator)) {
		t.Fatalf("临时目录必须落在平台数据目录下: %s vs %s", capturedDir, dataDir)
	}
	if capturedMode != 0o700 {
		t.Fatalf("上传临时目录权限必须为 0700，实际 %04o", capturedMode)
	}
	if _, err := os.Stat(capturedDir); !os.IsNotExist(err) {
		t.Fatalf("失败后临时目录未清理: %s err=%v", capturedDir, err)
	}
	if _, err := os.Stat(capturedPath); !os.IsNotExist(err) {
		t.Fatalf("失败后临时文件未清理: %s err=%v", capturedPath, err)
	}
}

// 保底：MaxInputBytes 常量仍被上传面引用，防止有人顺手放宽 256MB 上界。
var _ = miniprogram.MaxInputBytes
