package server

// K-05（0.15.231）/api/idscan/* 的路由测试：走**真实路由表**（s.Handler()）——
// 中间件链、鉴权、路由冲突都在线上形状下验证。
//
// 卡面三条验收：
//   ① 已知 favicon 哈希 + 标题的测试资产 → 扫描后候选表出现该资产，产品名/置信度
//      与指纹一致；has_traffic 与录制库（真实 SQLite 索引库）实际有无该 host 一致；
//   ② 扫描全程无出网：HTTP 默认传输与默认解析器被换成「一律失败并计数」的陷阱
//      （先自检陷阱拦得住），陷阱零命中且结果与断网前逐字段一致；另有静态检查：
//      idscan 三个源文件不含 HTTP 客户端/拨号原语；
//   ③ 候选「确认」后不产生 finding（findings 计数不变）。
//
// 夹具一律带唯一后缀并在结束时清行（审计链只追加不删，断言用增量/存在性）。

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

// idScanTestServer 造一个**挂了真实流量录制索引库**的测试服务（录制代理不启动，
// 只开 SQLite 索引）——has_traffic 的验收要与 exchanges 表实际情况对账。
func idScanTestServer(t *testing.T) (*Server, *db.DB) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { m.Close() })
	m.traffic, err = traffic.Open(filepath.Join(m.dir, "traffic"), ":0")
	if err != nil {
		t.Fatal(err)
	}
	td := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s := New(ctx, m, td, td, td)
	return s, m.pg
}

// wire 结构逐字段镜像 web/src/app/(main)/idscan/page.tsx 的 TS 类型——改其一必须
// 改其二（线上形状的错位只能在这里抓）。
type idScanWireSummary struct {
	AssetsScanned int    `json:"assets_scanned"`
	Signatures    int    `json:"signatures"`
	Candidates    int    `json:"candidates"`
	WithTraffic   int    `json:"with_traffic"`
	NoTraffic     int    `json:"no_traffic"`
	TrafficStore  bool   `json:"traffic_store"`
	CoveredHosts  int    `json:"covered_hosts"`
	Hint          string `json:"hint"`
}

type idScanWireCandidate struct {
	ID          int64      `json:"id"`
	AssetID     int64      `json:"asset_id"`
	Product     string     `json:"product"`
	Confidence  string     `json:"confidence"`
	HasTraffic  bool       `json:"has_traffic"`
	Status      string     `json:"status"`
	MatchedOn   string     `json:"matched_on"`
	SignatureID int64      `json:"signature_id"`
	ReviewedAt  *time.Time `json:"reviewed_at"`
	Asset       *struct {
		ID        int64  `json:"id"`
		Type      string `json:"type"`
		Domain    string `json:"domain"`
		IP        string `json:"ip"`
		URL       string `json:"url"`
		PageTitle string `json:"page_title"`
	} `json:"asset"`
}

type idScanWireCands struct {
	Candidates []idScanWireCandidate `json:"candidates"`
	Counts     struct {
		Pending       int64 `json:"pending"`
		Confirmed     int64 `json:"confirmed"`
		FalsePositive int64 `json:"false_positive"`
		NoTraffic     int64 `json:"no_traffic"`
	} `json:"counts"`
}

type idScanWireSigs struct {
	Signatures []struct {
		ID         int64  `json:"id"`
		Product    string `json:"product"`
		Field      string `json:"field"`
		Pattern    string `json:"pattern"`
		Confidence string `json:"confidence"`
		Source     string `json:"source"`
	} `json:"signatures"`
}

func idScanDo(t *testing.T, h http.Handler, tok, method, path, body string) (int, []byte) {
	t.Helper()
	rec := mcpRealDo(h, tok, method, path, body)
	return rec.Code, rec.Body.Bytes()
}

func idScanCount(t *testing.T, pg *db.DB, table string) int64 {
	t.Helper()
	var n int64
	if err := pg.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatalf("数 %s: %v", table, err)
	}
	return n
}

// idScanRecord 往录制库写一条 host 的录制（带端口的写法也允许——归一化要覆盖）。
func idScanRecord(t *testing.T, tr *traffic.Traffic, id, host string) {
	t.Helper()
	if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, id, 1, host, "GET", "/", "http://"+host+"/", 200, "text/html", 0, 0, host+"/GET/"+id); err != nil {
		t.Fatalf("写录制 %s: %v", host, err)
	}
}

// idScanRecorded 直接查 exchanges：该 host 实际有几条录制（带/不带端口都算）。
func idScanRecorded(t *testing.T, tr *traffic.Traffic, host string) int {
	t.Helper()
	var n int
	if err := tr.DB().QueryRow(`SELECT count(*) FROM exchanges WHERE host IN (?, ?)`, host, host+":8443").Scan(&n); err != nil {
		t.Fatalf("查录制 %s: %v", host, err)
	}
	return n
}

type idScanSrvFixture struct {
	suffix                   string
	titleProd, faviconProd   string
	titlePat, faviconHash    string
	hostA, hostB, ipC        string
	assets                   []int64
	titleSigID, faviconSigID int64
}

func newIDScanSrvFixture(t *testing.T, s *Server, pg *db.DB, tok string, h http.Handler) *idScanSrvFixture {
	t.Helper()
	full := rngSuffix()
	f := &idScanSrvFixture{suffix: full[len(full)-9:]}
	f.titleProd = "K05-服务端-标题-" + f.suffix
	f.faviconProd = "K05-服务端-图标-" + f.suffix
	f.titlePat = "K05 控制台 " + f.suffix
	f.faviconHash = "9" + f.suffix // 纯数字，形如 mmh3
	f.hostA = "k05-" + f.suffix + "-a.example.com"
	f.hostB = "k05-" + f.suffix + "-b.example.com"
	n, _ := strconv.ParseInt(f.suffix, 10, 64)
	f.ipC = fmt.Sprintf("10.77.%d.%d", n%250+1, (n/250)%250+1)

	mk := func(req db.UpsertHTTPServiceReq) int64 {
		id, err := pg.Assets().UpsertHTTPService(req)
		if err != nil {
			t.Fatalf("造资产 %s: %v", req.URL, err)
		}
		f.assets = append(f.assets, id)
		return id
	}
	// A：favicon 哈希 + 标题都命中（两个产品）；B：只有标题；C：IP 直连只有标题。
	mk(db.UpsertHTTPServiceReq{URL: "https://" + f.hostA + "/", PageTitle: f.titlePat + " 管理后台", FaviconMMH3: f.faviconHash})
	mk(db.UpsertHTTPServiceReq{URL: "https://" + f.hostB + ":8443/", PageTitle: f.titlePat + " 登录页"})
	mk(db.UpsertHTTPServiceReq{URL: "http://" + f.ipC + ":8080/", PageTitle: "欢迎来到 " + f.titlePat})

	src := "https://example.invalid/k05/" + f.suffix
	f.titleSigID = idScanSaveSig(t, h, tok, map[string]any{"product": f.titleProd, "field": "page_title",
		"pattern": f.titlePat, "confidence": "high", "source": src})
	f.faviconSigID = idScanSaveSig(t, h, tok, map[string]any{"product": f.faviconProd, "field": "favicon_mmh3",
		"pattern": f.faviconHash, "confidence": "medium", "source": src})

	t.Cleanup(func() {
		// 先删指纹（之后别的用例扫描不再命中夹具资产），再清候选与资产。
		_ = pg.DeleteIDScanSignature(f.titleSigID)
		_ = pg.DeleteIDScanSignature(f.faviconSigID)
		_, _ = pg.Exec(`DELETE FROM idscan_candidates WHERE asset_id = ANY($1::bigint[])`, f.assets)
		_, _ = pg.Exec(`DELETE FROM assets WHERE id = ANY($1::bigint[])`, f.assets)
	})
	return f
}

func idScanToken(t *testing.T, s *Server) string {
	t.Helper()
	tok, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func idScanSaveSig(t *testing.T, h http.Handler, tok string, body map[string]any) int64 {
	t.Helper()
	raw, _ := json.Marshal(body)
	code, resp := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/signatures", string(raw))
	if code != http.StatusOK {
		t.Fatalf("存指纹应 200: %d %s", code, resp)
	}
	var out struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(resp, &out); err != nil || out.ID == 0 {
		t.Fatalf("存指纹响应不符: %s (%v)", resp, err)
	}
	return out.ID
}

func idScanScan(t *testing.T, h http.Handler, tok string) idScanWireSummary {
	t.Helper()
	code, body := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/scan", "")
	if code != http.StatusOK {
		t.Fatalf("扫描应 200: %d %s", code, body)
	}
	var sum idScanWireSummary
	if err := json.Unmarshal(body, &sum); err != nil {
		t.Fatalf("扫描汇总不是 JSON: %v — %s", err, body)
	}
	return sum
}

func idScanList(t *testing.T, h http.Handler, tok, query string) idScanWireCands {
	t.Helper()
	code, body := idScanDo(t, h, tok, http.MethodGet, "/api/idscan/candidates"+query, "")
	if code != http.StatusOK {
		t.Fatalf("候选列表应 200: %d %s", code, body)
	}
	var out idScanWireCands
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("候选列表不是 JSON: %v — %s", err, body)
	}
	return out
}

// mine 取夹具资产的候选，按 (资产 id, 产品) 归并。
func (f *idScanSrvFixture) mine(list idScanWireCands) map[string]idScanWireCandidate {
	out := map[string]idScanWireCandidate{}
	for _, c := range list.Candidates {
		if slices.Contains(f.assets, c.AssetID) {
			out[strconv.FormatInt(c.AssetID, 10)+"|"+c.Product] = c
		}
	}
	return out
}

func (f *idScanSrvFixture) key(assetID int64, product string) string {
	return strconv.FormatInt(assetID, 10) + "|" + product
}

// 业务字段快照（行 id/时间戳不在内）：断网不变性用它逐字段比对。
type idScanSnap struct {
	AssetID, SignatureID int64
	Product, Confidence  string
	Status, MatchedOn    string
	HasTraffic           bool
}

func idScanSnapshot(t *testing.T, h http.Handler, tok string, f *idScanSrvFixture) []idScanSnap {
	t.Helper()
	mine := f.mine(idScanList(t, h, tok, "?limit=2000"))
	out := make([]idScanSnap, 0, len(mine))
	for _, c := range mine {
		out = append(out, idScanSnap{AssetID: c.AssetID, SignatureID: c.SignatureID, Product: c.Product,
			Confidence: c.Confidence, Status: c.Status, MatchedOn: c.MatchedOn, HasTraffic: c.HasTraffic})
	}
	slices.SortFunc(out, func(a, b idScanSnap) int {
		if c := cmp.Compare(a.AssetID, b.AssetID); c != 0 {
			return c
		}
		return strings.Compare(a.Product, b.Product)
	})
	return out
}

func TestIDScanAcceptance(t *testing.T) {
	s, pg := idScanTestServer(t)
	h := s.Handler() // 全量注册不冲突（冲突即 panic）
	tok := idScanToken(t, s)
	f := newIDScanSrvFixture(t, s, pg, tok, h)
	tr := s.m.Traffic()

	// 录制库：B 带端口写入、C 的 IP 不带端口、外加一个无关 host；A 没有任何录制。
	idScanRecord(t, tr, "k05-"+f.suffix+"-1", f.hostB+":8443")
	idScanRecord(t, tr, "k05-"+f.suffix+"-2", f.ipC)
	idScanRecord(t, tr, "k05-"+f.suffix+"-3", "unrelated-k05-"+f.suffix+".example.com")

	scanBefore := mcpCountAudit(t, pg, "idscan", "scan_run", "")
	reviewBefore := mcpCountAudit(t, pg, "idscan", "candidate_reviewed", "")
	findingsBefore := idScanCount(t, pg, "findings")

	sum := idScanScan(t, h, tok)
	if !sum.TrafficStore || sum.CoveredHosts != 3 || sum.Hint != "" {
		t.Fatalf("扫描汇总不符（录制库启用、3 个 host 有录制）: %+v", sum)
	}
	if sum.Signatures < 8 || sum.AssetsScanned < 3 || sum.Candidates < 4 {
		t.Fatalf("扫描汇总数量不符: %+v", sum)
	}

	// 卡面验收 ①：候选表出现该资产，产品名/置信度与指纹一致。
	list := idScanList(t, h, tok, "?limit=2000")
	mine := f.mine(list)
	if len(mine) != 4 {
		t.Fatalf("夹具资产应恰有 4 条候选（A 两个产品、B 一个、C 一个）: %+v", mine)
	}
	aTitle := mine[f.key(f.assets[0], f.titleProd)]
	aFavicon := mine[f.key(f.assets[0], f.faviconProd)]
	bTitle := mine[f.key(f.assets[1], f.titleProd)]
	cTitle := mine[f.key(f.assets[2], f.titleProd)]
	if aTitle.Confidence != "high" || aTitle.Status != "pending" ||
		aTitle.MatchedOn != "page_title:"+f.titlePat || aTitle.SignatureID != f.titleSigID {
		t.Fatalf("标题候选与指纹不一致: %+v", aTitle)
	}
	if aFavicon.Confidence != "medium" || aFavicon.MatchedOn != "favicon_mmh3:"+f.faviconHash || aFavicon.SignatureID != f.faviconSigID {
		t.Fatalf("favicon 候选与指纹不一致: %+v", aFavicon)
	}
	if aTitle.Asset == nil || aTitle.Asset.Domain != f.hostA || !strings.HasPrefix(aTitle.Asset.URL, "https://"+f.hostA) {
		t.Fatalf("候选应带出资产摘要: %+v", aTitle.Asset)
	}

	// has_traffic 与 exchanges 表实际有无该 host 录制一致（A 无、B 有、C 有）。
	if idScanRecorded(t, tr, f.hostA) != 0 || idScanRecorded(t, tr, f.hostB) == 0 || idScanRecorded(t, tr, f.ipC) == 0 {
		t.Fatal("录制库夹具不符")
	}
	if aTitle.HasTraffic || aFavicon.HasTraffic {
		t.Fatalf("没有任何录制的 host 不应标记有流量覆盖: %+v", aTitle)
	}
	if !bTitle.HasTraffic || !cTitle.HasTraffic {
		t.Fatalf("有录制的 host（带端口写法 / IP 直连）应标记有流量覆盖: B=%+v C=%+v", bTitle, cTitle)
	}

	// 列表过滤：只看无流量覆盖 → B/C 行不出现；状态过滤。
	noTraffic := f.mine(idScanList(t, h, tok, "?no_traffic=1&limit=2000"))
	if len(noTraffic) != 2 || noTraffic[f.key(f.assets[0], f.titleProd)].Product == "" {
		t.Fatalf("只看无流量应恰为 A 的两条: %+v", noTraffic)
	}
	if got := f.mine(idScanList(t, h, tok, "?status=confirmed&limit=2000")); len(got) != 0 {
		t.Fatalf("复核前不应有 confirmed: %+v", got)
	}
	if code, _ := idScanDo(t, h, tok, http.MethodGet, "/api/idscan/candidates?status=bogus", ""); code != http.StatusBadRequest {
		t.Fatalf("非法 status 应 400: %d", code)
	}

	// 卡面验收 ③：确认 → 不产生 finding。
	review := func(id int64, status string) int {
		code, body := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/candidates/"+strconv.FormatInt(id, 10)+"/review",
			`{"status":"`+status+`"}`)
		if code == http.StatusOK {
			var out struct {
				ID     int64  `json:"id"`
				Status string `json:"status"`
			}
			if err := json.Unmarshal(body, &out); err != nil || out.ID != id || out.Status != status {
				t.Fatalf("复核响应不符: %s (%v)", body, err)
			}
		}
		return code
	}
	if code := review(aTitle.ID, "confirmed"); code != http.StatusOK {
		t.Fatalf("确认应 200: %d", code)
	}
	if got := idScanCount(t, pg, "findings"); got != findingsBefore {
		t.Fatalf("候选确认后不得产生 finding: before=%d after=%d", findingsBefore, got)
	}
	// 单向：已复核的不能再改（换目标状态也不行）。
	if code := review(aTitle.ID, "false_positive"); code != http.StatusConflict {
		t.Fatalf("二次复核应 409: %d", code)
	}
	if code := review(aFavicon.ID, "false_positive"); code != http.StatusOK {
		t.Fatalf("误报应 200: %d", code)
	}
	// 非法目标状态 400；不存在的候选 409。
	if code, _ := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/candidates/"+strconv.FormatInt(aFavicon.ID, 10)+"/review", `{"status":"pending"}`); code != http.StatusBadRequest {
		t.Fatalf("复核成 pending 应 400: %d", code)
	}
	if code, _ := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/candidates/4000000000000/review", `{"status":"confirmed"}`); code != http.StatusConflict {
		t.Fatalf("不存在的候选应 409: %d", code)
	}

	// 列表反映复核结论。
	confirmed := f.mine(idScanList(t, h, tok, "?status=confirmed&limit=2000"))
	if len(confirmed) != 1 || confirmed[f.key(f.assets[0], f.titleProd)].ReviewedAt == nil {
		t.Fatalf("confirmed 过滤应恰为 A 的标题候选且带复核时间: %+v", confirmed)
	}
	falsePos := f.mine(idScanList(t, h, tok, "?status=false_positive&limit=2000"))
	if len(falsePos) != 1 || falsePos[f.key(f.assets[0], f.faviconProd)].Product == "" {
		t.Fatalf("false_positive 过滤应恰为 A 的图标候选: %+v", falsePos)
	}

	// 重扫：已复核结论保留（upsert 不动状态），B 仍命中仍 pending。
	idScanScan(t, h, tok)
	again := f.mine(idScanList(t, h, tok, "?limit=2000"))
	if len(again) != 4 {
		t.Fatalf("重扫后夹具候选应仍为 4 条: %+v", again)
	}
	if r := again[f.key(f.assets[0], f.titleProd)]; r.ID != aTitle.ID || r.Status != "confirmed" {
		t.Fatalf("重扫不应改动已复核结论: %+v", r)
	}
	if r := again[f.key(f.assets[0], f.faviconProd)]; r.ID != aFavicon.ID || r.Status != "false_positive" {
		t.Fatalf("重扫不应改动误报结论: %+v", r)
	}
	if r := again[f.key(f.assets[1], f.titleProd)]; r.Status != "pending" || !r.HasTraffic {
		t.Fatalf("重扫后 B 应仍为 pending 且有流量覆盖: %+v", r)
	}

	// 审计：扫描与复核落链，复核留痕带产品名；findings 始终不变。
	if got := mcpCountAudit(t, pg, "idscan", "scan_run", "") - scanBefore; got != 2 {
		t.Fatalf("两次扫描应落 2 条审计: +%d", got)
	}
	if got := mcpCountAudit(t, pg, "idscan", "candidate_reviewed", f.titleProd) - reviewBefore; got != 1 {
		t.Fatalf("确认应落 1 条带产品名的审计: +%d", got)
	}
	if got := mcpCountAudit(t, pg, "idscan", "candidate_reviewed", `"status":"false_positive"`); got < 1 {
		t.Fatalf("误报应落审计: %d", got)
	}
	if got := idScanCount(t, pg, "findings"); got != findingsBefore {
		t.Fatalf("复核全程不得产生 finding: before=%d after=%d", findingsBefore, got)
	}
}

func TestIDScanSignatureRoutes(t *testing.T) {
	s, pg := idScanTestServer(t)
	h := s.Handler()
	tok := idScanToken(t, s)
	suffix := rngSuffix()
	suffix = suffix[len(suffix)-9:]
	product := "K05-服务端-指纹路由-" + suffix
	var sigID int64
	t.Cleanup(func() {
		if sigID != 0 {
			_ = pg.DeleteIDScanSignature(sigID)
		}
		_, _ = pg.Exec(`DELETE FROM idscan_signatures WHERE product LIKE $1`, product+"%")
	})

	find := func() (int64, string, string) {
		code, body := idScanDo(t, h, tok, http.MethodGet, "/api/idscan/signatures", "")
		if code != http.StatusOK {
			t.Fatalf("指纹列表应 200: %d %s", code, body)
		}
		var out idScanWireSigs
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("指纹列表不是 JSON: %v", err)
		}
		for _, sg := range out.Signatures {
			if sg.Product == product {
				return sg.ID, sg.Pattern, sg.Confidence
			}
		}
		return 0, "", ""
	}

	// 无来源：400，且不落库。
	before := idScanCount(t, pg, "idscan_signatures")
	code, body := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/signatures",
		`{"product":"`+product+`","field":"page_title","pattern":"x","confidence":"high","source":"   "}`)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "来源") {
		t.Fatalf("无来源应 400 且点明原因: %d %s", code, body)
	}
	// 字段不在枚举：400。
	if code, _ := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/signatures",
		`{"product":"`+product+`-b","field":"body_hash","pattern":"x","source":"https://example.invalid/k05"}`); code != http.StatusBadRequest {
		t.Fatalf("字段不在枚举应 400: %d", code)
	}
	if got := idScanCount(t, pg, "idscan_signatures"); got != before {
		t.Fatalf("被拒的指纹不应落库: before=%d after=%d", before, got)
	}

	// 新增：置信度缺省 medium。
	id := idScanSaveSig(t, h, tok, map[string]any{"product": product, "field": "page_title",
		"pattern": "K05 路由 " + suffix, "source": "https://example.invalid/k05/route"})
	sigID = id
	if gotID, pattern, conf := find(); gotID != id || pattern != "K05 路由 "+suffix || conf != "medium" {
		t.Fatalf("新增后列表不符: id=%d pattern=%q conf=%q", gotID, pattern, conf)
	}
	auditBefore := mcpCountAudit(t, pg, "idscan", "signature_updated", `"pattern":"K05 改写 `+suffix+`"`)

	// 带 id 改既有条目：同一行被更新，不是新插一行。
	code, body = idScanDo(t, h, tok, http.MethodPost, "/api/idscan/signatures", fmt.Sprintf(
		`{"id":%d,"product":"%s","field":"page_title","pattern":"K05 改写 %s","confidence":"low","source":"https://example.invalid/k05/edited"}`,
		id, product, suffix))
	if code != http.StatusOK || !strings.Contains(string(body), strconv.FormatInt(id, 10)) {
		t.Fatalf("改指纹应 200 并回同一 id: %d %s", code, body)
	}
	if gotID, pattern, conf := find(); gotID != id || pattern != "K05 改写 "+suffix || conf != "low" {
		t.Fatalf("按 id 更新后列表不符: id=%d pattern=%q conf=%q", gotID, pattern, conf)
	}
	if got := idScanCount(t, pg, "idscan_signatures"); got != before+1 {
		t.Fatalf("改指纹不应新插行: before=%d after=%d", before, got)
	}
	if got := mcpCountAudit(t, pg, "idscan", "signature_updated", `"pattern":"K05 改写 `+suffix+`"`) - auditBefore; got != 1 {
		t.Fatalf("改指纹应落 1 条审计: +%d", got)
	}
	// 带 id 但来源被清空：400，不改库。
	if code, _ := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/signatures", fmt.Sprintf(
		`{"id":%d,"product":"%s","field":"page_title","pattern":"K05 清来源","confidence":"low","source":""}`, id, product)); code != http.StatusBadRequest {
		t.Fatalf("带 id 清空来源应 400: %d", code)
	}
	if _, pattern, _ := find(); pattern != "K05 改写 "+suffix {
		t.Fatalf("被拒的保存不应改库: %q", pattern)
	}
	// 带 id 改不存在的条目：400。
	if code, _ := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/signatures",
		`{"id":999999999,"product":"`+product+`-x","field":"page_title","pattern":"x","source":"https://example.invalid/k05"}`); code != http.StatusBadRequest {
		t.Fatalf("改不存在的指纹应 400: %d", code)
	}

	// 删除：列表不再有；非法 id 400。
	code, body = idScanDo(t, h, tok, http.MethodDelete, "/api/idscan/signatures/"+strconv.FormatInt(id, 10), "")
	if code != http.StatusOK {
		t.Fatalf("删指纹应 200: %d %s", code, body)
	}
	sigID = 0
	if gotID, _, _ := find(); gotID != 0 {
		t.Fatalf("删除后列表不应再有: %d", gotID)
	}
	if code, _ := idScanDo(t, h, tok, http.MethodDelete, "/api/idscan/signatures/abc", ""); code != http.StatusBadRequest {
		t.Fatalf("非法 id 应 400: %d", code)
	}
	if got := mcpCountAudit(t, pg, "idscan", "signature_deleted", product); got < 1 {
		t.Fatalf("删指纹应落审计: %d", got)
	}
}

func TestIDScanOfflineInvariance(t *testing.T) {
	s, pg := idScanTestServer(t)
	h := s.Handler()
	tok := idScanToken(t, s)
	f := newIDScanSrvFixture(t, s, pg, tok, h)
	idScanRecord(t, s.m.Traffic(), "k05-"+f.suffix+"-1", f.hostB+":8443")

	// 第一轮：正常网络栈下跑一遍，留快照。
	sum1 := idScanScan(t, h, tok)
	snap1 := idScanSnapshot(t, h, tok, f)
	if len(snap1) != 4 {
		t.Fatalf("第一轮夹具候选应恰有 4 条: %+v", snap1)
	}
	// 清掉夹具候选，逼第二轮真算真写（而不是原样读回）。
	if _, err := pg.Exec(`DELETE FROM idscan_candidates WHERE asset_id = ANY($1::bigint[])`, f.assets); err != nil {
		t.Fatalf("清夹具候选: %v", err)
	}

	// 卡面验收 ②：断网。先自检陷阱拦得住，否则「零命中」是空话。
	hits := idScanInstallTrap(t)
	if _, err := http.Get("http://127.0.0.1:9/k05-trap-selftest"); err == nil {
		t.Fatal("陷阱未生效：默认客户端的请求竟然成功了")
	}
	if hits.Load() == 0 {
		t.Fatal("陷阱未生效：默认客户端的请求没被计数")
	}
	hits.Store(0)
	// 自检名必须不在 /etc/hosts 里（localhost 不走 DNS，拦不到）；一次查询会并发拨
	// 多个 nameserver，命中数不固定，只要求 > 0。
	if _, err := net.DefaultResolver.LookupHost(context.Background(), "k05-trap-selftest.invalid"); err == nil {
		t.Fatal("陷阱未生效：默认解析器的查询竟然成功了")
	}
	if hits.Load() == 0 {
		t.Fatal("陷阱未生效：默认解析器的查询没被计数")
	}
	hits.Store(0)

	sum2 := idScanScan(t, h, tok)
	snap2 := idScanSnapshot(t, h, tok, f)
	if n := hits.Load(); n != 0 {
		t.Fatalf("扫描全程不得出网（陷阱命中 %d 次）", n)
	}
	if !reflect.DeepEqual(snap1, snap2) {
		t.Fatalf("断网后结果变了:\n 联网=%+v\n 断网=%+v", snap1, snap2)
	}
	if sum1 != sum2 {
		t.Fatalf("断网后汇总变了:\n 联网=%+v\n 断网=%+v", sum1, sum2)
	}

	// 第三轮：行已存在（upsert 路径）且一条已复核——同样离线，结果同样稳定。
	var reviewed int64
	for key, c := range f.mine(idScanList(t, h, tok, "?limit=2000")) {
		if key == f.key(f.assets[0], f.titleProd) {
			reviewed = c.ID
		}
	}
	if code, _ := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/candidates/"+strconv.FormatInt(reviewed, 10)+"/review", `{"status":"confirmed"}`); code != http.StatusOK {
		t.Fatalf("复核应 200: %d", code)
	}
	hits.Store(0)
	idScanScan(t, h, tok)
	snap3 := idScanSnapshot(t, h, tok, f)
	if n := hits.Load(); n != 0 {
		t.Fatalf("重扫全程不得出网（陷阱命中 %d 次）", n)
	}
	want := slices.Clone(snap1)
	for i := range want {
		if want[i].AssetID == f.assets[0] && want[i].Product == f.titleProd {
			want[i].Status = "confirmed"
		}
	}
	if !reflect.DeepEqual(want, snap3) {
		t.Fatalf("重扫结果应与首轮一致（仅复核状态变化）:\n want=%+v\n got=%+v", want, snap3)
	}
}

// idScanInstallTrap 把进程的 HTTP 默认传输与默认解析器换成「一律失败并计数」。
//
// 诚实边界：它拦得住经 net/http 默认传输的请求与经默认解析器的 DNS 查询，拦不住
// 自带传输/裸 socket 的拨号——那一半由 TestIDScanSourceHasNoEgress 的静态检查兜底
// （扫描源文件里没有这些原语）。
type idScanTrapRT struct{ hits *atomic.Int32 }

func (f idScanTrapRT) RoundTrip(*http.Request) (*http.Response, error) {
	f.hits.Add(1)
	return nil, errors.New("idscan 测试：断网")
}

func idScanInstallTrap(t *testing.T) *atomic.Int32 {
	t.Helper()
	hits := &atomic.Int32{}
	oldRT := http.DefaultTransport
	http.DefaultTransport = idScanTrapRT{hits: hits}
	oldRes := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		hits.Add(1)
		return nil, errors.New("idscan 测试：断网")
	}}
	t.Cleanup(func() { http.DefaultTransport = oldRT; net.DefaultResolver = oldRes })
	return hits
}

// idscanEgressFindings 列出一段源码里的出网原语（HTTP 客户端/请求构造/拨号/解析）。
func idscanEgressFindings(src, path string) []string {
	bannedSel := map[string]bool{
		"http.Get": true, "http.Post": true, "http.PostForm": true, "http.Head": true,
		"http.NewRequest": true, "http.NewRequestWithContext": true,
		"http.Client": true, "http.Transport": true, "http.DefaultClient": true, "http.DefaultTransport": true,
		"net.Dial": true, "net.DialTimeout": true, "net.Dialer": true,
		"net.LookupHost": true, "net.LookupIP": true, "net.LookupAddr": true, "net.DefaultResolver": true,
	}
	file, err := parser.ParseFile(token.NewFileSet(), path, src, 0)
	if err != nil {
		return []string{"解析失败: " + err.Error()}
	}
	var found []string
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		if key := id.Name + "." + sel.Sel.Name; bannedSel[key] {
			found = append(found, key)
		}
		return true
	})
	return found
}

// TestIDScanSourceHasNoEgress 静态兜底「全程离线」：idscan 三个源文件里不得出现
// HTTP 客户端/拨号原语；匹配与数据层更是整个 net/http 都不导入。
func TestIDScanSourceHasNoEgress(t *testing.T) {
	// 检查器自检：三种写法（调用、复合字面量、带导入的请求构造）都得抓到。
	for _, bad := range []string{
		`package x

import "net/http"

func f() { http.Get("https://example.invalid") }
`,
		`package x

import "net/http"

var c = &http.Client{}
`,
		`package x

import "net"

func f() { net.Dial("tcp", "127.0.0.1:80") }
`,
		`package x

import "net/http"

func f() { http.NewRequest("GET", "https://example.invalid", nil) }
`,
	} {
		if got := idscanEgressFindings(bad, "selftest.go"); len(got) == 0 {
			t.Fatalf("检查器漏报:\n%s", bad)
		}
	}
	if got := idscanEgressFindings("package x\n\nimport \"net/http\"\n\nfunc f(w http.ResponseWriter) { http.MaxBytesReader(w, nil, 1) }\n", "ok.go"); len(got) != 0 {
		t.Fatalf("处理器常用写法不应误报: %v", got)
	}

	for _, tc := range []struct{ path, banImport string }{
		{"idscan_api.go", ""},
		{"../db/idscan.go", "net/http"},
		{"../agent/idscan.go", "net/http"},
	} {
		src, err := os.ReadFile(tc.path)
		if err != nil {
			t.Fatalf("读 %s: %v", tc.path, err)
		}
		if tc.banImport != "" && strings.Contains(string(src), `"`+tc.banImport+`"`) {
			t.Fatalf("%s 不得导入 %s", tc.path, tc.banImport)
		}
		if got := idscanEgressFindings(string(src), tc.path); len(got) != 0 {
			t.Fatalf("%s 含出网原语（扫描必须全程离线）: %v", tc.path, got)
		}
	}
}

func TestIDScanNoTrafficStore(t *testing.T) {
	s, pg := taskHallTestServer(t) // 录制代理未配置：Traffic() 为 nil
	if s.m.Traffic() != nil {
		t.Fatal("前置：本用例假定录制库未启用")
	}
	h := s.Handler()
	tok := idScanToken(t, s)
	f := newIDScanSrvFixture(t, s, pg, tok, h)

	sum := idScanScan(t, h, tok)
	if sum.TrafficStore || sum.CoveredHosts != 0 || sum.Hint == "" || sum.WithTraffic != 0 {
		t.Fatalf("录制库未启用应如实上报: %+v", sum)
	}
	for key, c := range f.mine(idScanList(t, h, tok, "?limit=2000")) {
		if c.HasTraffic {
			t.Fatalf("没有录制库就不该有流量覆盖: %s %+v", key, c)
		}
	}
	if len(f.mine(idScanList(t, h, tok, "?no_traffic=1&limit=2000"))) != 4 {
		t.Fatal("录制库未启用时夹具 4 条候选应全部计入无流量覆盖")
	}
}

func TestIDScanRoutesRequireAuth(t *testing.T) {
	s, _ := taskHallTestServer(t)
	h := s.Handler()
	for _, rt := range [][2]string{
		{http.MethodGet, "/api/idscan/signatures"},
		{http.MethodPost, "/api/idscan/signatures"},
		{http.MethodDelete, "/api/idscan/signatures/1"},
		{http.MethodPost, "/api/idscan/scan"},
		{http.MethodGet, "/api/idscan/candidates"},
		{http.MethodPost, "/api/idscan/candidates/1/review"},
	} {
		if code, _ := idScanDo(t, h, "", rt[0], rt[1], `{"status":"confirmed"}`); code != http.StatusUnauthorized {
			t.Fatalf("%s %s 未鉴权应 401: %d", rt[0], rt[1], code)
		}
	}
}

func TestIDScanScanConflict(t *testing.T) {
	s, pg := taskHallTestServer(t)
	h := s.Handler()
	tok := idScanToken(t, s)
	newIDScanSrvFixture(t, s, pg, tok, h)

	idscanScanMu.Lock() // 模拟另一轮扫描正在进行
	code, body := idScanDo(t, h, tok, http.MethodPost, "/api/idscan/scan", "")
	idscanScanMu.Unlock()
	if code != http.StatusConflict {
		t.Fatalf("扫描进行中应 409: %d %s", code, body)
	}
}
