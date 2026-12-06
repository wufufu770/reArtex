package server

// K-08（0.15.234）流量索引库回收面的 HTTP 层测试。行为断言（回收真的释放页、
// 压实真的转换旧库）在 traffic 包（reclaim_test.go）——这里验证 API 面：状态
// 字段真实（新建库 auto_vacuum=2、文件字节数>0）、删除触发后台回收后计数可见
// （轮询等待，reaping 句柄不导出）、压实返回前后对照、以及 nil traffic 404 /
// 未认证 401 的门。

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/traffic"
)

func trafficStorageServer(t *testing.T) (*Server, func(string, string, string) *httptest.ResponseRecorder) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	m.traffic, err = traffic.Open(filepath.Join(m.dir, "traffic"), ":0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	return s, func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
}

// seedStorageFlows 内联灌入大响应体（index.sqlite 长大的唯一来源——与 traffic
// 包 bulkRecord 同口径，但 server 侧 record 不导出，走 raw SQL 直插）。
func seedStorageFlows(t *testing.T, s *Server, host string, n, size int) {
	t.Helper()
	body := strings.Repeat("S", size)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("k08-%s-%d", host, i)
		path := fmt.Sprintf("/blob/%d", i)
		_, err := s.m.traffic.DB().Exec(
			`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
			 VALUES(?,1,?,'GET',?,?,200,'application/octet-stream',0,?,'')`,
			id, host, path, "http://"+host+path, len(body))
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.m.traffic.DB().Exec(
			`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body) VALUES(?,'GET','HTTP/1.1 200 OK','',?)`,
			id, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
	}
}

type k08StorageResp struct {
	AutoVacuum         int   `json:"auto_vacuum"`
	IncrementalVacuum  bool  `json:"incremental_vacuum"`
	FreelistPages      int   `json:"freelist_pages"`
	IndexFileBytes     int64 `json:"index_file_bytes"`
	LastReclaimAt      int64 `json:"last_reclaim_at"`
	LastReclaimedPages int   `json:"last_reclaimed_pages"`
}

func TestTrafficStorageAndCompactAPI(t *testing.T) {
	s, req := trafficStorageServer(t)

	// 新建库：增量回收已启用、文件非空、从未回收 ⇒ 计数为零值。
	w := req("GET", "/api/traffic/storage", "")
	if w.Code != 200 {
		t.Fatalf("GET storage: %d %s", w.Code, w.Body)
	}
	var st k08StorageResp
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.AutoVacuum != 2 || !st.IncrementalVacuum {
		t.Fatalf("新建库应报告增量回收（auto_vacuum=2）: %+v", st)
	}
	if st.IndexFileBytes <= 0 {
		t.Fatalf("index_file_bytes 应 > 0: %+v", st)
	}
	if st.LastReclaimAt != 0 || st.LastReclaimedPages != 0 {
		t.Fatalf("从未回收时计数应为零: %+v", st)
	}

	// 删除一批大流量 → 后台回收跑完后，状态里可见回收时间与释放页数
	// （reaping 句柄不导出，经 API 轮询等待——这也是端到端接线证明）。
	seedStorageFlows(t, s, "k08.example.com", 8, 200*1024)
	if w = req("DELETE", "/api/traffic/hosts", `{"hosts":["k08.example.com"]}`); w.Code != 200 {
		t.Fatalf("DELETE hosts: %d %s", w.Code, w.Body)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		w = req("GET", "/api/traffic/storage", "")
		if w.Code != 200 {
			t.Fatalf("poll storage: %d %s", w.Code, w.Body)
		}
		st = k08StorageResp{}
		if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st.LastReclaimAt > 0 && st.LastReclaimedPages > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("15s 内后台回收计数不可见: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// 压实：返回前后对照；对照字段同构；压实后录制面可用（Count 可查）。
	w = req("POST", "/api/traffic/compact", "")
	if w.Code != 200 {
		t.Fatalf("POST compact: %d %s", w.Code, w.Body)
	}
	var cmp struct {
		Before k08StorageResp `json:"before"`
		After  k08StorageResp `json:"after"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &cmp); err != nil {
		t.Fatal(err)
	}
	// 前后对照必须都是真实状态（页面靠这一对照展示压实效果）。
	if cmp.Before.IndexFileBytes <= 0 || cmp.After.IndexFileBytes <= 0 {
		t.Fatalf("压实对照缺少真实状态: before=%+v after=%+v", cmp.Before, cmp.After)
	}
	if cmp.After.AutoVacuum != 2 || !cmp.After.IncrementalVacuum {
		t.Fatalf("压实后应仍为增量回收: %+v", cmp.After)
	}
	if n, err := s.m.traffic.Count(); err != nil || n != 0 {
		t.Fatalf("压实后 Count=(%d,%v)，应为 (0,nil)", n, err)
	}

	// 门：无 token 401。
	r := httptest.NewRequest("GET", "/api/traffic/storage", nil)
	wr := httptest.NewRecorder()
	s.Handler().ServeHTTP(wr, r)
	if wr.Code != 401 {
		t.Fatalf("无 token 应 401，得到 %d", wr.Code)
	}
}

// TestTrafficCompactConvertsLegacyViaAPI 覆盖压实端点的行为语义：存量
// auto_vacuum=0 的旧库（建库早于增量回收默认值）不必清空，经 POST compact
// 就地转换为增量回收。跳过 CompactIndex 调用的回归（只读状态返回前后对照）
// 在这里必红——新库本就是增量模式，只有旧库才能区分「真压实」与「假压实」。
func TestTrafficCompactConvertsLegacyViaAPI(t *testing.T) {
	dir := t.TempDir()
	m, err := NewManager(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	// 预置旧库：建库时 auto_vacuum 留在默认 0（Open 只对空文件写入增量默认值，
	// 非空库按现状收养——与 traffic 包 openLegacyIndex 同款构造）。
	if err := os.MkdirAll(filepath.Join(dir, "traffic", "_index"), 0o755); err != nil {
		t.Fatal(err)
	}
	legacy, err := sql.Open("sqlite", filepath.Join(dir, "traffic", "_index", "index.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacy.Exec(`CREATE TABLE legacy_marker(x)`); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	m.traffic, err = traffic.Open(filepath.Join(dir, "traffic"), ":0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	req := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}

	// 压实前：旧库必须真的报告未启用增量回收、freelist 有货。
	w := req("GET", "/api/traffic/storage", "")
	if w.Code != 200 {
		t.Fatalf("GET storage: %d %s", w.Code, w.Body)
	}
	before := k08StorageResp{}
	if err := json.Unmarshal(w.Body.Bytes(), &before); err != nil {
		t.Fatal(err)
	}
	if before.IncrementalVacuum || before.AutoVacuum != 0 {
		t.Fatalf("旧库应报告 auto_vacuum=0 且未启用增量回收: %+v", before)
	}

	seedStorageFlows(t, s, "k08legacy.example.com", 8, 200*1024)
	if w = req("DELETE", "/api/traffic/hosts", `{"hosts":["k08legacy.example.com"]}`); w.Code != 200 {
		t.Fatalf("DELETE hosts: %d %s", w.Code, w.Body)
	}
	// 旧库增量回收是 no-op，等 freelist 沉淀（reaping 句柄不导出，轮询状态稳定）。
	time.Sleep(300 * time.Millisecond)

	if w = req("POST", "/api/traffic/compact", ""); w.Code != 200 {
		t.Fatalf("POST compact: %d %s", w.Code, w.Body)
	}
	var cmp struct {
		Before k08StorageResp `json:"before"`
		After  k08StorageResp `json:"after"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &cmp); err != nil {
		t.Fatal(err)
	}
	if cmp.After.AutoVacuum != 2 || !cmp.After.IncrementalVacuum {
		t.Fatalf("压实端点未把旧库转换为增量回收: %+v", cmp.After)
	}
	if cmp.After.FreelistPages >= cmp.Before.FreelistPages {
		t.Fatalf("压实后 freelist 应下降: %d → %d", cmp.Before.FreelistPages, cmp.After.FreelistPages)
	}
	// 转换持久化：再读状态仍是增量模式。
	w = req("GET", "/api/traffic/storage", "")
	if w.Code != 200 {
		t.Fatalf("GET storage after compact: %d %s", w.Code, w.Body)
	}
	final := k08StorageResp{}
	if err := json.Unmarshal(w.Body.Bytes(), &final); err != nil {
		t.Fatal(err)
	}
	if final.AutoVacuum != 2 || !final.IncrementalVacuum {
		t.Fatalf("压实后状态端点应确认增量回收: %+v", final)
	}
}

func TestTrafficStorageEndpointsWithoutTraffic(t *testing.T) {
	// 不装 traffic（NewManager 第二参空串 ⇒ m.traffic=nil）：两个端点都 404，
	// 与既有流量删除面同口径。
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := New(ctx, m, t.TempDir(), t.TempDir(), t.TempDir())
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/api/traffic/storage"},
		{"POST", "/api/traffic/compact"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(""))
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		if w.Code != 404 || !strings.Contains(w.Body.String(), "traffic disabled") {
			t.Fatalf("%s %s traffic 缺席应 404 traffic disabled，得到 %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
}
