// Package traffic implements the request-recording subsystem (docs §10): an
// embedded go-mitmproxy proxy whose addon writes every target HTTP exchange into
// a human-browsable file tree, with a sidecar SQLite index for paged queries.
// Full capture, plaintext (no redaction), target HTTP only.
package traffic

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/google/uuid"
	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
	_ "modernc.org/sqlite"
)

// egressColumns 是出网治理与意图归属新增的列：流量属于哪个任务/哪个意图、出网判定是什么。
//
// CREATE TABLE IF NOT EXISTS 不会给已存在的表补列，所以旧库必须显式 ALTER。
var egressColumns = []struct {
	name string
	ddl  string
}{
	{"egress_task_id", `ALTER TABLE exchanges ADD COLUMN egress_task_id INTEGER NOT NULL DEFAULT 0`},
	{"egress_decision", `ALTER TABLE exchanges ADD COLUMN egress_decision TEXT NOT NULL DEFAULT ''`},
	{"intent_id", `ALTER TABLE exchanges ADD COLUMN intent_id INTEGER NOT NULL DEFAULT 0`},
}

// 出网判定的取值。
const (
	// egressDecisionAllow 是「在任务范围内放行」。
	egressDecisionAllow = "allow"
	// egressDecisionUnattributed 是「无任务身份的放行」。A-01 翻转后这个值不应
	// 再由正常路径产生（未归属默认拒绝、白名单放行单独记 channel）；新记录里
	// 出现它值得警惕——要么历史数据，要么是绕过闸门的异常路径。
	egressDecisionUnattributed = "unattributed"
	// egressDecisionChannel 是「经平台通道白名单放行」（未归属但命中启动期登记
	// 的平台通道，A-01 的唯一例外面；通道名在判定理由里，主机→通道的对应关系
	// 在启动配置里可对）。
	egressDecisionChannel = "channel"
	// egressDecisionDeny 是「被任务范围拦下」。
	egressDecisionDeny = "deny"
)

const indexSchema = `
CREATE TABLE IF NOT EXISTS exchanges (
  id           TEXT PRIMARY KEY,
  ts           INTEGER,
  host         TEXT,
  method       TEXT,
  url_template TEXT,
  url          TEXT,
  status       INTEGER,
  content_type TEXT,
  req_len      INTEGER,
  resp_len     INTEGER,
  path         TEXT,
  egress_task_id INTEGER NOT NULL DEFAULT 0,
  egress_decision TEXT NOT NULL DEFAULT '',
  intent_id      INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS idx_ex_host ON exchanges(host);
CREATE INDEX IF NOT EXISTS idx_ex_intent ON exchanges(intent_id);
CREATE INDEX IF NOT EXISTS idx_ex_tmpl ON exchanges(host, url_template);
CREATE INDEX IF NOT EXISTS idx_ex_ts   ON exchanges(ts);
CREATE INDEX IF NOT EXISTS idx_ex_status ON exchanges(status);
CREATE INDEX IF NOT EXISTS idx_ex_resp   ON exchanges(resp_len);

CREATE TABLE IF NOT EXISTS exchange_bodies (
  id        TEXT PRIMARY KEY,
  req_head  TEXT NOT NULL DEFAULT '',
  req_body  BLOB,
  req_blob  TEXT,
  resp_head TEXT NOT NULL DEFAULT '',
  resp_body BLOB,
  resp_blob TEXT
);

CREATE TABLE IF NOT EXISTS blob_refs (
  hash        TEXT NOT NULL,
  exchange_id TEXT NOT NULL,
  task_id     INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hash, exchange_id, task_id)
);
CREATE INDEX IF NOT EXISTS idx_blob_refs_ex ON blob_refs(exchange_id);
CREATE INDEX IF NOT EXISTS idx_blob_refs_task ON blob_refs(task_id, hash);
`

// ftsSchema is applied separately from indexSchema: a driver build without FTS5
// must degrade to "no full-text search" rather than take the whole recorder down.
// trigram (not the default unicode61) is required for two reasons this subsystem
// depends on: it matches arbitrary substrings — "ssw0r" finds "P@ssw0rd" — and it
// handles CJK, which unicode61 does not tokenize. Contentless (content=”) keeps
// only the index, since the text itself lives in exchange_bodies; contentless_delete
// lets rows be deleted without replaying the original text back in.
const ftsSchema = `CREATE VIRTUAL TABLE IF NOT EXISTS ex_fts USING fts5(
  content, tokenize='trigram', content='', contentless_delete=1
);`

const (
	// maxInlineBody is the cutoff between a body stored inline (SQLite column) and
	// one spilled to the content-addressed blob store.
	maxInlineBody = 256 * 1024
	// blobPreview is how much of a spilled body stays inline so readers can tell
	// what it is (JSON shape, SQL dump header, ZIP magic) without fetching it.
	blobPreview = 8 * 1024
	// maxIndexBody caps a single body's contribution to the full-text index. Text
	// is indexed in full below this; binary never reaches the index at all.
	maxIndexBody = 4 * 1024 * 1024
	// minTrigram is the shortest term the trigram tokenizer can match; shorter
	// queries fall back to metadata LIKE.
	minTrigram = 3
	// maxBlobRead caps one traffic_blob read so paging through a large body never
	// floods the agent's context.
	maxBlobRead = 8 * 1024
	// autoVacuumIncremental is SQLite's numeric value for auto_vacuum=incremental.
	autoVacuumIncremental = 2
	// reclaimChunkPages bounds how much index space one locked step returns to the
	// filesystem (pages are 4KiB, so ~32MB). Reclamation holds the write lock, and
	// record() runs before go-mitmproxy replies to the client, so an unbounded
	// pass would stall the very requests being recorded.
	reclaimChunkPages = 8192
	// reclaimMergePages bounds the full-text merge done alongside each chunk.
	// Deleting from a contentless_delete index only writes tombstones; merging is
	// what discards them, and left undone the index grows on every deletion.
	reclaimMergePages = 256
	// reclaimMergeSteps bounds how many merges one reclamation performs. fts5
	// offers no way to ask whether an index has settled — its special INSERT
	// registers a row change of its own, so change counting cannot tell a real
	// merge from a no-op — so the budget is simply spent down, and whatever is
	// left over falls to the next deletion.
	reclaimMergeSteps = 16
	// reclaimMaxSteps backstops the loop. Both merging and incremental_vacuum are
	// documented to stop making progress eventually, but a reclamation that cannot
	// converge must give up rather than spin holding the write lock.
	reclaimMaxSteps = 512
	// reclaimBudget caps one background reclamation. Deleting a busy host can free
	// gigabytes, and the next deletion resumes wherever this one stopped.
	reclaimBudget = 5 * time.Minute
)

// TrafficSearchDescription is persisted into the tool catalog for new and
// upgraded installations. Keep it in the traffic package so the runtime tool
// and the catalog migration cannot drift apart.
const TrafficSearchDescription = "查询记录代理已抓取的目标流量（必须指定 host；支持裸主机、主机:端口或完整 URL，可再按 URL 子串或正文关键词过滤）。指定端口时只返回该服务的流量，避免同一 IP 的不同端口串包。body_contains 会在已抓取的请求/响应头与正文中做全文搜索，支持任意子串和中文（至少 3 个字符）。仅返回极轻量索引(id/method/url/status/resp_len)，不含响应内容；结果非空后必须用 traffic_get 逐条核实请求/响应，再把确实支持当前漏洞的 ID 交给 bind_finding_traffic。默认只返回 3 条、每页最多 10 条；结果多时用 page 翻页。"

// ScopeGate 判定「本次工具调用可以读哪些 host 的流量」。
//
// 为什么流量需要范围门：流量库是全局的，按 host 存着目标的真实报文 —— Cookie、
// Authorization、Set-Cookie 全在里面。若任何任务都能读任何 host 的流量，就等于
// 「任何任务都能读别的任务抓到的凭据」，任务边界形同虚设。
//
// 判定由调用方注入：traffic 不能 import agent（agent → evidence → traffic 会成
// 导入环），流量包自己也不认识「任务」这个概念。判定本身复用平台共享的 scope 层
// （db.AssetStore.ScopeFragmentFor，见 db.DB.TrafficScopeHosts）—— 范围只有一份
// 真相源。
type ScopeGate interface {
	// AllowedHosts 返回本次调用可读的 host 集合（域名或 IP，不含端口）。
	// 返回 error 表示调用方没有可用的授权上下文（例如没有任务上下文）—— 必须拒绝。
	AllowedHosts(ctx context.Context) ([]string, error)
}

// TaskScopeGate 是 ScopeGate 的可选扩展：宿主能从 ctx 解析本次调用的任务身份时
// 实现它，traffic_blob 就会在 host 范围门之上再强制 (task_id, blob_hash) 归属
// 校验（任务 1.1 归属收口）。不实现时保留原有 host 范围门，不放宽任何既有拒绝。
type TaskScopeGate interface {
	ScopeGate
	TaskID(ctx context.Context) (int64, error)
}

// scopeGateHolder 装范围门。用指针容器是为了能原子替换（scope 是 atomic.Pointer）。
type scopeGateHolder struct{ gate ScopeGate }

// Traffic runs the recording proxy and owns the file tree + index.
type Traffic struct {
	dir  string
	addr string
	db   *sql.DB
	wmu  sync.Mutex // serializes record() vs DeleteHost (incl. blob GC)
	// scope 是流量的范围门。未注入（nil）时所有读取按拒绝处理 —— 没有范围门就
	// 意味着无法判断调用者有没有权限，那种情况下「放行」就是越权。
	scope atomic.Pointer[scopeGateHolder]
	seq   atomic.Int64
	// proxyMu 保护监听态：Start/StopProxy/Close 并发下不出现 nil 解引用，
	// 关闭后清空监听指针，端口不再被已关闭的实例占用。
	proxyMu      sync.Mutex
	proxyStopped bool
	proxy        *mproxy.Proxy
	// flowSink 是挂在代理上的录制 addon，Close 时一并清空按 flow 索引的归属。
	flowSink *sink
	// fts reports whether the full-text index is available. False on a driver
	// build without FTS5: recording and metadata search still work, body search
	// degrades to unsupported rather than erroring.
	fts bool
	// reaping tracks background reclamation of legacy trees and index space, so
	// shutdown and tests can wait for it instead of racing it.
	reaping sync.WaitGroup
	// incrementalVacuum reports whether the index can return freed pages to the
	// filesystem on its own. False on a database created before this was the
	// default: PRAGMA incremental_vacuum is a silent no-op there, so deletions
	// reclaim nothing until an explicit full compaction converts the file.
	incrementalVacuum bool
	// reclaiming keeps a single background reclamation in flight. Concurrent ones
	// would only contend for wmu, never finish sooner.
	reclaiming atomic.Bool
	// blobProtected 是宿主注入的只读保护回调（与 blobstore.Store.Protected 同形，
	// 卡3）：gcBlobs 的 live 集合只看 traffic 自己的 SQLite blob_refs，看不到
	// 同目录 _blobs 树下只被 PG blobstore_refs 引用的 spill 产物。回调返回
	// (true, _) 或 (false, err) 一律跳过该 hash 不删（fail-closed）。
	blobProtected func(hash string) (bool, error)
	// lastReclaimAt / lastReclaimedPages 是 K-08（0.15.234）的可观测计数：上次
	// 后台回收把多少空闲页还回文件系统、何时完成。原子读写，ReclaimStatus()
	// 不持锁读取。
	lastReclaimAt      atomic.Int64 // unix nanos；0 = 尚未回收过
	lastReclaimedPages atomic.Int64
	// closed is shut by Close so a reclamation abandons its remaining budget
	// instead of holding shutdown open for minutes. Nil on the zero value, which
	// stopping() treats as "not closing".
	closed    chan struct{}
	closeOnce sync.Once
	// pass is the set of hosts whose MITM interception failed for a proxy/protocol
	// reason; connections to them are tunneled transparently (fail-open) so the
	// request still reaches the target — unrecorded — instead of being killed.
	pass sync.Map // hostname(string) -> time.Time（P2-21：10min 过期 + 容量上界）
	// upstream is the global egress proxy every captured request is forwarded
	// through (nil = dial targets through the in-process guarded dialer below).
	// Both the intercepted and the transparent-passthrough paths honor it
	// (go-mitmproxy's getUpstreamConn), so no host escapes it. Hot-swappable at
	// runtime via SetUpstreamProxy.
	upstream atomic.Pointer[url.URL]
	// guardedDial 是 P1-3 的进程内上游拨号守卫：go-mitmproxy 无自定义 Dialer 钩子，
	// 故以其作为上游代理，把真实目标拨号收口到 ResolveOnceDialContext/dialControl。
	guardedDial *egressDialProxy
	// flowObserver 是录制观察者（L-04，0.15.242）：每成功落一条流量回调一次，
	// 供 MITM 项目代理做实时推送。未注入 = nil，零开销、行为不变。
	flowObserver atomic.Pointer[flowObserverHolder]
	// scopeChannel 是动态项目范围通道（L-04，0.15.242）：只由 MITM 项目代理的
	// 宿主接线注入，放行「未归属但落在项目 scope 内」的浏览器流量。全局代理不
	// 装 ⇒ A-01 未归属拒绝基线原样保持（见 egress.go egressDecide）。
	scopeChannel atomic.Pointer[scopeChannelHolder]
	// egress 是出网目的地判定（写侧）。未注入时，带任务身份的请求一律拒绝 ——
	// 判不出范围就没有授权边界，那种情况下「放行」就是越权。
	egress atomic.Pointer[egressScopeHolder]
	// egressPorts 是 CONNECT 端口白名单的追加端口来源（T6，宿主注入：settings
	// egress_allowed_ports 的缓存读取器；nil = 只默认白名单）。判定本体在
	// netguard.CheckConnectPort（netguard/egress.go）。
	egressPorts atomic.Pointer[egressPortsHolder]
	// egressCache 是「任务 → 目的地允许集」的短期缓存，避免每个请求打一次库。
	egressCache egressHostsCache
	// platformChannels 是「未归属」出网的平台通道白名单（A-01，启动期装配，
	// 进程内不再变）。未注入（nil）时按空白名单处理 = 未归属请求全部拒绝。
	platformChannels atomic.Pointer[platformChannelSet]
	// assetIngestor 是 allowlist/非静态过滤命中的流量入图入口（资产图 + 探索图锚定）。
	// 未注入（nil）时只录制证据，不写 PG。
	assetIngestor atomic.Pointer[exchangeAssetIngestorHolder]
	// exchangeAttributor 为无任务令牌的平台通道流量（浏览器）按活动轨迹解析
	// task/intent 归属，只用于交换记录回填与入图，绝不参与出网授权判定。
	exchangeAttributor atomic.Pointer[exchangeAttributorHolder]
}

// hardenBlobTree 对历史 0755/0644 的 _blobs 树做最小 chmod 兼容迁移：
// 只收紧目录到 0700、常规文件到 0600，不跟随符号链接，与 evidence/store.go
// 的留证目录权限口径一致。
func hardenBlobTree(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		switch {
		case d.Type()&os.ModeSymlink != 0:
			// WalkDir 不跟随软链；目录型软链会引向 _blobs 树外，直接报错而非静默跳过。
			return fmt.Errorf("拒绝 _blobs 树内符号链接 %s", path)
		case d.IsDir():
			if info.Mode().Perm() != 0o700 {
				return os.Chmod(path, 0o700)
			}
		case d.Type().IsRegular():
			if info.Mode().Perm() != 0o600 {
				return os.Chmod(path, 0o600)
			}
		}
		return nil
	})
}

// Open initializes the traffic tree, blob store and SQLite index under dir.
func Open(dir, addr string) (*Traffic, error) {
	blobs := filepath.Join(dir, "_blobs")
	for _, d := range []string{dir, filepath.Join(dir, "_index"), blobs, filepath.Join(dir, "_ca")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
		// Chmod/hardenBlobTree 之前先排除预置软链：Chmod 会跟随软链改动外部目录权限。
		if st, err := os.Lstat(d); err == nil && st.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("拒绝符号链接目录 %s", d)
		} else if err != nil {
			return nil, err
		}
		// t.TempDir / 已有目录不受 MkdirAll 的 perm 参数影响，显式收紧。
		if err := os.Chmod(d, 0o700); err != nil {
			return nil, err
		}
	}
	if err := hardenBlobTree(blobs); err != nil {
		return nil, fmt.Errorf("收紧 _blobs 权限: %w", err)
	}
	// busy_timeout is a per-connection setting, so it belongs in the DSN rather
	// than in a one-off Exec: the pool opens connections on demand, and an Exec
	// only configures whichever one happened to serve it — leaving every other
	// connection to fail instantly the moment a writer holds the database.
	// The driver splits the DSN at the first '?', so a data directory containing
	// one would silently name a different file; that path falls back to a bare
	// DSN, where initIndex still applies the pragmas to its own connection.
	index := filepath.Join(dir, "_index", "index.sqlite")
	dsn := index
	if !strings.ContainsRune(index, '?') {
		dsn = "file:" + index + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	t := &Traffic{dir: dir, addr: addr, db: db, closed: make(chan struct{})}
	if err := t.initIndex(); err != nil {
		db.Close()
		return nil, err
	}

	gd, err := newEgressDialProxy()
	if err != nil {
		db.Close()
		return nil, err
	}
	t.guardedDial = gd
	p, err := mproxy.NewProxy(&mproxy.Options{
		Addr:        addr,
		SslInsecure: true,
		CaRootPath:  filepath.Join(dir, "_ca"),
	})
	if err != nil {
		gd.Close()
		db.Close()
		return nil, err
	}
	// Upstream selection. By default (no global egress proxy set) targets are
	// dialed through the in-process guarded dialer (egressDialOnce): this overrides
	// go-mitmproxy's default http.ProxyFromEnvironment (an HTTP_PROXY/HTTPS_PROXY in
	// the environment would otherwise make the dial guard see only the proxy address)
	// and gives egressResolveDialTarget/dialControl control over every upstream dial.
	// When a global egress proxy IS configured (SetUpstreamProxy), every captured
	// request — intercepted AND transparently tunneled — is forwarded through it
	// instead, so no host leaks the real source IP. go-mitmproxy's helper.GetProxyConn
	// dials the external proxy itself (no egressDialOnce on that path), so the
	// callback re-checks both the real target and the proxy's own address with the
	// same resolve-once + ForbiddenIP guard and fails closed on rejection.
	p.SetUpstreamProxy(func(req *http.Request) (*url.URL, error) {
		u := t.upstream.Load()
		if u == nil {
			return gd.URL(), nil
		}
		target := egressDestinationHost(req)
		if target == "" {
			return nil, errors.New("出网上游拨号判不出真实目标主机")
		}
		if _, err := egressResolveDialTarget(req.Context(), target); err != nil {
			return nil, err
		}
		proxyIP, err := egressCheckUpstreamProxyHost(req.Context(), u.Hostname())
		if err != nil {
			return nil, err
		}
		if proxyIP != nil && net.ParseIP(u.Hostname()) == nil {
			// go-mitmproxy 的 helper.GetProxyConn 会再次解析 proxyUrl.Host；
			// 把校验通过的 IP 钉回 host，消除代理自身的 DNS 重绑定窗口。
			pinned := *u
			_, port, splitErr := net.SplitHostPort(u.Host)
			if splitErr == nil {
				pinned.Host = net.JoinHostPort(proxyIP.String(), port)
			} else {
				pinned.Host = proxyIP.String()
			}
			return &pinned, nil
		}
		return u, nil
	})
	// Fail-open: MITM every host by default, EXCEPT ones a prior request proved we
	// can't intercept without breaking (see maybePassthrough). Those are tunneled
	// transparently so the request still reaches the target instead of being killed.
	p.SetShouldInterceptRule(func(req *http.Request) bool {
		exp, tunnel := t.pass.Load(hostOnly(req.Host))
		if tunnel && time.Now().Before(exp.(time.Time)) {
			return false
		}
		if tunnel {
			t.pass.Delete(hostOnly(req.Host))
		}
		return true
	})
	// 出网准入闸：目的地不在任务范围内就不许走（见 egressGate）。
	p.SetAuthProxy(t.egressGate)
	s := &sink{t: t}
	p.AddAddon(s)
	t.proxy = p
	t.flowSink = s
	registerEgressInvalidator(t)
	go t.reapFlowsLoop(s)
	return t, nil
}

// initIndex applies the schema on a single pinned connection. Pinning is what
// makes auto_vacuum reliable: it can only be set while the database still holds
// no tables, and only the VACUUM that follows writes it into the file header —
// two steps a pooled *sql.DB is free to route to different connections, which
// would silently drop the setting.
//
// auto_vacuum=incremental is what lets a deletion hand freed pages back to the
// filesystem. Without it SQLite merely chains them onto its freelist, so the
// index file never shrinks no matter how much traffic is deleted — and since
// every body below maxInlineBody lives in that file, plus a trigram index
// roughly twice the size of the text it covers, a capture-heavy install ends up
// holding gigabytes for traffic it no longer has. On a database that already has
// tables the pragma is a documented no-op, so installs created before this keep
// auto_vacuum=0 until a full compaction converts the file; incrementalVacuum
// records that so reclaim can say so instead of pretending to reclaim.
func (t *Traffic) initIndex() error {
	ctx := context.Background()
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	// Re-applied rather than left to the DSN so the bare-DSN fallback in Open is
	// still correct: journal_mode persists in the file header, which is what every
	// later connection reads.
	for _, p := range []string{`PRAGMA journal_mode=WAL`, `PRAGMA busy_timeout=5000`} {
		if _, err := conn.ExecContext(ctx, p); err != nil {
			return err
		}
	}
	var tables int
	if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil {
		return err
	}
	if tables == 0 {
		for _, p := range []string{`PRAGMA auto_vacuum=incremental`, `VACUUM`} {
			if _, err := conn.ExecContext(ctx, p); err != nil {
				return err
			}
		}
	}
	var mode int
	if err := conn.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return err
	}
	t.incrementalVacuum = mode == autoVacuumIncremental
	if !t.incrementalVacuum {
		log.Printf("[traffic] 索引库未启用增量回收（auto_vacuum=%d）：删除流量不会缩小 index.sqlite，需要执行一次存储压缩来转换", mode)
	}
	if _, err := conn.ExecContext(ctx, indexSchema); err != nil {
		return err
	}
	if err := ensureEgressColumns(ctx, conn); err != nil {
		return err
	}
	if err := ensureBlobRefsTaskColumn(ctx, conn); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, ftsSchema); err != nil {
		log.Printf("[traffic] 全文索引不可用，正文搜索将被禁用（元数据搜索不受影响）：%v", err)
		return nil
	}
	t.fts = true
	return nil
}

// hostOnly strips an optional :port, so passthrough keys match whether the host
// arrives as "example.com:443" (CONNECT) or "example.com" (request URL).
func hostOnly(hostport string) string {
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		return h
	}
	return hostport
}

// ensureEgressColumns 给旧库补上出网治理与意图归属的列。
//
// SQLite 的 ALTER TABLE ADD COLUMN 没有 IF NOT EXISTS，所以先查列在不在，再决定
// 补不补；新装的库在 indexSchema 里已经带上了这些列，这里是 no-op。
func ensureEgressColumns(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(exchanges)`)
	if err != nil {
		return fmt.Errorf("检查出网治理列: %w", err)
	}
	defer rows.Close()
	existing := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return fmt.Errorf("检查出网治理列: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("检查出网治理列: %w", err)
	}
	for _, c := range egressColumns {
		if existing[c.name] {
			continue
		}
		if _, err := conn.ExecContext(ctx, c.ddl); err != nil {
			return fmt.Errorf("补出网治理列 %s: %w", c.name, err)
		}
	}
	return nil
}

// ensureBlobRefsTaskColumn 给存量 blob_refs 补 task_id 列（SQLite 无 ADD COLUMN
// IF NOT EXISTS，沿用 ensureEgressColumns 的 PRAGMA 口径），并把历史引用按
// exchanges.egress_task_id 回填；同时补齐从 exchange_bodies 反查的漏登记引用。
// task_id=0 表示未归属（例如平台通道放行的流量），读取侧一律fail-closed拒绝。
func ensureBlobRefsTaskColumn(ctx context.Context, conn *sql.Conn) error {
	rows, err := conn.QueryContext(ctx, `PRAGMA table_info(blob_refs)`)
	if err != nil {
		return fmt.Errorf("检查 blob_refs.task_id 列: %w", err)
	}
	existing := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("检查 blob_refs.task_id 列: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if !existing["task_id"] {
		if _, err := conn.ExecContext(ctx, `ALTER TABLE blob_refs ADD COLUMN task_id INTEGER NOT NULL DEFAULT 0`); err != nil {
			return fmt.Errorf("补 blob_refs.task_id 列: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, `UPDATE blob_refs SET task_id=COALESCE(
(SELECT e.egress_task_id FROM exchanges e WHERE e.id=blob_refs.exchange_id), 0)
WHERE task_id=0`); err != nil {
		return fmt.Errorf("回填 blob_refs.task_id: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO blob_refs(hash,exchange_id,task_id)
SELECT b.req_blob, b.id, COALESCE(e.egress_task_id,0) FROM exchange_bodies b JOIN exchanges e ON e.id=b.id
WHERE b.req_blob IS NOT NULL AND b.req_blob<>''
UNION
SELECT b.resp_blob, b.id, COALESCE(e.egress_task_id,0) FROM exchange_bodies b JOIN exchanges e ON e.id=b.id
WHERE b.resp_blob IS NOT NULL AND b.resp_blob<>''`); err != nil {
		return fmt.Errorf("回填历史 blob_refs: %w", err)
	}
	if _, err := conn.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_blob_refs_task ON blob_refs(task_id, hash)`); err != nil {
		return err
	}
	return nil
}

// ProxyAddr returns the address workers should set as HTTP(S)_PROXY. A bare
// ":port" means "bind all interfaces" (legacy default), so map it to loopback.
func (t *Traffic) ProxyAddr() string {
	if strings.HasPrefix(t.addr, ":") {
		return "http://127.0.0.1" + t.addr
	}
	return "http://" + t.addr
}

// SetUpstreamProxy points every captured request at a global egress proxy
// (http/https/socks5, optional user:pass in the URL). An empty raw string clears
// it, restoring direct dialing. The change is atomic and takes effect on the next
// connection — no restart, no proxy rebuild. go-mitmproxy dials all three schemes
// itself, so socks5 works uniformly here regardless of the target tool; the
// upstream-selection callback enforces the resolve-once + ForbiddenIP guard on
// both the real target and the proxy address before handing off the connection.
func (t *Traffic) SetUpstreamProxy(raw string) error {
	if strings.TrimSpace(raw) == "" {
		t.upstream.Store(nil)
		return nil
	}
	u, err := ValidateProxyURL(raw)
	if err != nil {
		return err
	}
	t.upstream.Store(u)
	return nil
}

// ValidateProxyURL parses and checks a proxy URL (http/https/socks5, optional
// user:pass), returning the parsed URL. Exposed so callers can validate a global
// proxy before persisting it even when the traffic proxy itself is disabled.
func ValidateProxyURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("解析代理地址 %q: %w", raw, err)
	}
	switch u.Scheme {
	case "http", "https", "socks5":
	case "":
		return nil, fmt.Errorf("代理 %q 缺少协议(用 http://、https:// 或 socks5://)", raw)
	default:
		return nil, fmt.Errorf("不支持的代理协议 %q(用 http、https 或 socks5)", u.Scheme)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("代理 %q 缺少主机地址", raw)
	}
	return u, nil
}

// CACertPath returns the PEM CA cert clients must trust to verify HTTPS through
// the MITM proxy (go-mitmproxy writes it here on first start).
func (t *Traffic) CACertPath() string {
	return filepath.Join(t.dir, "_ca", "mitmproxy-ca-cert.pem")
}

// Start runs the proxy (blocking); run in a goroutine.
func (t *Traffic) Start() error {
	t.proxyMu.Lock()
	p, stopped := t.proxy, t.proxyStopped
	t.proxyMu.Unlock()
	if stopped || p == nil {
		return errors.New("流量代理监听已停止")
	}
	return p.Start()
}

// Close waits for background tree reclamation to finish before closing the
// index, so shutdown never leaves a goroutine unlinking files out from under a
// removed data directory. Index-space reclamation is signalled to stop first:
// it holds a whole minutes-long budget, and finishing it is never worth delaying
// shutdown for — the next deletion resumes it.
//
// Close 同时幂等停掉代理监听并清空监听态：进程不退时只 Close 不 StopProxy
// 会让端口继续被占用，且连接仍可能在已关闭的索引库上录制并报错。
func (t *Traffic) Close() error {
	unregisterEgressInvalidator(t)
	if t.closed != nil {
		t.closeOnce.Do(func() { close(t.closed) })
	}
	if t.flowSink != nil {
		t.flowSink.clearFlows()
	}
	stopErr := t.StopProxy()
	t.reaping.Wait()
	var dbErr error
	if t.db != nil {
		dbErr = t.db.Close()
	}
	return errors.Join(stopErr, dbErr)
}

// stopping reports whether Close has been called. A nil channel (the zero value)
// is never ready, so this reads as "not closing" without a separate guard.
func (t *Traffic) stopping() bool {
	select {
	case <-t.closed:
		return true
	default:
		return false
	}
}
func (t *Traffic) DB() *sql.DB { return t.db }

// sink is the go-mitmproxy addon that records completed exchanges.
type sink struct {
	mproxy.BaseAddon
	t *Traffic
	// mu 保护下面几张表：请求与响应可能在不同 goroutine 上碰到。
	mu sync.Mutex
	// tasks 记本次请求携带的任务/意图身份（按 flow 索引，响应回来时取用）。
	tasks map[*mproxy.Flow]egressIdentity
	// tunnels 记 CONNECT 隧道的任务/意图身份：隧道建立之后，内层请求不再带身份头，
	// 靠它继承 —— 否则 HTTPS 流量的记录全是「未归属」，等于 HTTPS 流量没有归属。
	// 按连接 id 索引：连接断开时（ClientDisconnected）才拿得到同一个键。
	tunnels map[uuid.UUID]egressIdentity
	// channels/tasksChannels 记平台通道白名单的放行（A-01）：gate 判定通道放行后
	// 把通道名写到请求头（写的就是闸门判过的那个请求对象，通道名不经 agent 之手），
	// Requestheaders 摘下并按 flow/隧道记下，Response 据此把 exchange 记成
	// decision=channel —— 白名单的每一次放行都要能从流量索引里认出来。
	channelsTasks   map[*mproxy.Flow]string
	channelsTunnels map[uuid.UUID]string
	// flowAt 记录按 flow 索引的归属写入时刻，供定期 reaping 兜底回收那些
	// 没能走到终态钩子的 key（含原始请求头/凭据的 *mproxy.Flow 不能永久驻留）。
	flowAt map[*mproxy.Flow]time.Time
}

// P1-8：按 flow 索引的归属兜底回收参数。TTL 远大于正常请求耗时，只兜底
// CONNECT / SSE / ≥5MB 流式响应 / 异常中断等不会触发 Response 的路径，
// 不丢正常录制语义。
var (
	flowAttributionTTL = 5 * time.Minute
	flowReapInterval   = 30 * time.Second
)

// reapFlowsLoop 周期性回收陈旧的 flow key；Close 关闭 closed 后立即清空并退出。
func (t *Traffic) reapFlowsLoop(s *sink) {
	ticker := time.NewTicker(flowReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-t.closed:
			s.clearFlows()
			return
		case <-ticker.C:
			s.reapStaleFlows(flowAttributionTTL)
		}
	}
}

// egressIdentity 是一次出网请求携带的已验签归属（任务 + 意图；意图 0 = 旧令牌/无意图）。
type egressIdentity struct {
	TaskID   int64
	IntentID int64
}

// Requestheaders 在请求进入代理时就解出任务/意图身份，并把身份头摘掉。
//
// 摘头的原因：身份令牌是能力凭据（拿到就能声称那个任务的身份），不能跟着
// 请求转给目标，也不该落进流量抓取里。
func (s *sink) Requestheaders(f *mproxy.Flow) {
	if f == nil || f.Request == nil {
		return
	}
	// 明文 keep-alive 跨主机时强制独立上游连接（CVE-2026-138591 同类修复）。
	if otherUpstream(f) {
		f.UseSeparateClient = true
	}
	raw := f.Request.Raw()
	if raw == nil {
		return
	}
	taskID, intentID, attributed := egressIdentityOf(raw)
	if !attributed {
		// CONNECT 隧道内的请求不带身份头，继承隧道建立时的身份。
		if inherited := s.tunnelTask(f.ConnContext); inherited.TaskID > 0 {
			taskID, intentID, attributed = inherited.TaskID, inherited.IntentID, true
		}
	}
	if attributed {
		s.setFlowTask(f, egressIdentity{TaskID: taskID, IntentID: intentID})
		if raw.Method == http.MethodConnect {
			s.setTunnelTask(f.ConnContext, egressIdentity{TaskID: taskID, IntentID: intentID})
		}
	} else {
		// A-01：平台通道放行的留痕。通道名是 egressGate 判定放行时写在请求上的
		//（Requestheaders 拿到的就是闸门判过的同一个请求对象），未归属请求只有
		// 闸门放行才能走到这里；隧道内请求按连接继承。如实边界：agent 伪造这个
		// 头拿不到任何放行（判定在闸门、只认白名单），至多影响已放行流量的标签。
		ch := s.tunnelChannel(f.ConnContext)
		if ch == "" {
			ch = raw.Header.Get(platformChannelDecidedHeader)
		}
		if ch != "" {
			s.setFlowChannel(f, ch)
			if raw.Method == http.MethodConnect {
				s.setTunnelChannel(f.ConnContext, ch)
			}
		}
	}
	stripEgressIdentity(raw)
}

// ClientDisconnected 丢掉这条连接的隧道归属：连接没了，归属也没了。
func (s *sink) ClientDisconnected(c *mproxy.ClientConn) {
	if c == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tunnels, uuid.UUID(c.Id))
	delete(s.channelsTunnels, uuid.UUID(c.Id))
}

func (s *sink) setFlowTask(f *mproxy.Flow, ident egressIdentity) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks == nil {
		s.tasks = map[*mproxy.Flow]egressIdentity{}
	}
	if s.flowAt == nil {
		s.flowAt = map[*mproxy.Flow]time.Time{}
	}
	s.tasks[f] = ident
	s.flowAt[f] = time.Now()
}

func (s *sink) takeFlowTask(f *mproxy.Flow) egressIdentity {
	s.mu.Lock()
	defer s.mu.Unlock()
	ident := s.tasks[f]
	delete(s.tasks, f)
	delete(s.flowAt, f)
	return ident
}

func (s *sink) setTunnelTask(c *mproxy.ConnContext, ident egressIdentity) {
	if c == nil || c.ClientConn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tunnels == nil {
		s.tunnels = map[uuid.UUID]egressIdentity{}
	}
	// go-mitmproxy 的 ConnContext.Id 是 satori/go.uuid.UUID；两者底层同为 [16]byte，
	// 显式转到统一使用的 google/uuid.UUID，避免本包直接依赖已停更的 satori。
	s.tunnels[uuid.UUID(c.ClientConn.Id)] = ident
}

func (s *sink) tunnelTask(c *mproxy.ConnContext) egressIdentity {
	if c == nil || c.ClientConn == nil {
		return egressIdentity{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tunnels[uuid.UUID(c.ClientConn.Id)]
}

func (s *sink) setFlowChannel(f *mproxy.Flow, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.channelsTasks == nil {
		s.channelsTasks = map[*mproxy.Flow]string{}
	}
	if s.flowAt == nil {
		s.flowAt = map[*mproxy.Flow]time.Time{}
	}
	s.channelsTasks[f] = name
	s.flowAt[f] = time.Now()
}

func (s *sink) takeFlowChannel(f *mproxy.Flow) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	name := s.channelsTasks[f]
	delete(s.channelsTasks, f)
	delete(s.flowAt, f)
	return name
}

// dropFlow 释放一个 flow 的全部按 flow 索引项；终态钩子的兜底清理入口，
// 与 takeFlowTask/takeFlowChannel 重复调用无害。
func (s *sink) dropFlow(f *mproxy.Flow) {
	if f == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tasks, f)
	delete(s.channelsTasks, f)
	delete(s.flowAt, f)
}

// clearFlows 清空全部按 flow 索引的归属（Close / reaper 退出时调用）。
func (s *sink) clearFlows() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tasks = nil
	s.channelsTasks = nil
	s.flowAt = nil
}

// reapStaleFlows 回收超过 maxAge 仍未走到终态的 flow key。
func (s *sink) reapStaleFlows(maxAge time.Duration) {
	cutoff := time.Now().Add(-maxAge)
	s.mu.Lock()
	defer s.mu.Unlock()
	for f, at := range s.flowAt {
		if !at.Before(cutoff) {
			continue
		}
		delete(s.tasks, f)
		delete(s.channelsTasks, f)
		delete(s.flowAt, f)
	}
}

// Responseheaders 兜底释放不会触发 Response 的 CONNECT 隧道 flow：
// 此时归属已由 Requestheaders 转存进按连接索引的 tunnels/channelsTunnels，
// 按 flow 的 key（含原始请求头/凭据）必须在此释放。
// 同时是转发上游响应前的最后一道头过滤：剥除目标伪造的 X-Artex-Egress-*，
// 确保只有平台出网闸签发的拒绝标记能到达客户端。
func (s *sink) Responseheaders(f *mproxy.Flow) {
	if f != nil && f.Response != nil {
		method, rawURL, host := "", "", ""
		if f.Request != nil {
			method = f.Request.Method
			if f.Request.URL != nil {
				rawURL = f.Request.URL.String()
				host = f.Request.URL.Hostname()
			}
		}
		stripForgedEgressHeaders(f.Response.Header, method, rawURL, host)
	}
	if f != nil && f.Request != nil && f.Request.Method == http.MethodConnect {
		s.dropFlow(f)
	}
}

// StreamResponseModifier 兜底释放流式响应（≥5MB 响应、SSE、WebSocket 升级）：
// go-mitmproxy 在 f.Stream 时不会触发 Response，这里覆盖该终态。
func (s *sink) StreamResponseModifier(f *mproxy.Flow, in io.Reader) io.Reader {
	s.dropFlow(f)
	return in
}

func (s *sink) SSEEnd(f *mproxy.Flow)                    { s.dropFlow(f) }
func (s *sink) WebSocketStart(f *mproxy.Flow)            { s.dropFlow(f) }
func (s *sink) WebSocketEnd(f *mproxy.Flow)              { s.dropFlow(f) }
func (s *sink) HTTPConnectError(f *mproxy.Flow, _ error) { s.dropFlow(f) }

func (s *sink) setTunnelChannel(c *mproxy.ConnContext, name string) {
	if c == nil || c.ClientConn == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.channelsTunnels == nil {
		s.channelsTunnels = map[uuid.UUID]string{}
	}
	s.channelsTunnels[uuid.UUID(c.ClientConn.Id)] = name
}

func (s *sink) tunnelChannel(c *mproxy.ConnContext) string {
	if c == nil || c.ClientConn == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channelsTunnels[uuid.UUID(c.ClientConn.Id)]
}

func (s *sink) Response(f *mproxy.Flow) {
	defer s.dropFlow(f)
	if f == nil || f.Request == nil || f.Response == nil {
		return
	}
	ident := s.takeFlowTask(f)
	ch := s.takeFlowChannel(f)
	decision := egressDecisionUnattributed
	if ident.TaskID > 0 {
		decision = egressDecisionAllow
	} else if ch != "" {
		// A-01：白名单通道的放行单独记 channel——未归属出网翻转后，任何「有响应
		// 的无归属 exchange」都必须能从索引里认出是哪条通道放的；decision 仍是
		// unattributed 的话，泄漏和放行就没法区分了。
		decision = egressDecisionChannel
	}
	s.t.recordExchange(f, exchangeMeta{TaskID: ident.TaskID, IntentID: ident.IntentID, Decision: decision})
}

// RequestError fires when a request through an established MITM tunnel fails. If
// the failure looks proxy/protocol-caused (h2 quirks, HEAD-with-body, protocol
// errors) — not a plain target-unreachable error — we flag the host for
// transparent passthrough so future requests to it succeed instead of dying.
// 这也是终态钩子：顺带释放该 flow 的归属，避免异常请求永久占着 key。
func (s *sink) RequestError(f *mproxy.Flow, err error) {
	s.dropFlow(f)
	s.t.maybePassthrough(f, err)
}

// maybePassthrough marks a host to be tunneled transparently on the next
// connection, but only for errors the proxy itself caused — a target that is
// simply down/filtered would fail without us too, and must stay MITM'd+recorded.
func (t *Traffic) maybePassthrough(f *mproxy.Flow, err error) {
	if err == nil || f == nil || f.Request == nil || f.Request.URL == nil || !proxyCausedErr(err) {
		return
	}
	host := f.Request.URL.Hostname()
	if host == "" {
		return
	}
	if _, loaded := t.pass.Load(host); !loaded {
		// 有界：超过上限先清过期项，避免永久透传盲区与无界增长。
		count := 0
		now := time.Now()
		t.pass.Range(func(k, v any) bool {
			if now.After(v.(time.Time)) {
				t.pass.Delete(k)
			} else {
				count++
			}
			return true
		})
		if count >= 1024 {
			return
		}
		t.pass.Store(host, now.Add(10*time.Minute))
		log.Printf("[traffic] 与 %s 的 MITM 出错，10min 内改为透传（该 host 期间直连目标、不再记录，但请求照常）：%v", host, err)
	}
}

// proxyCausedErr reports whether err indicates the interception layer (not the
// target) is at fault — HTTP/2 handling, HEAD-with-body, or a protocol violation.
func proxyCausedErr(err error) bool {
	s := strings.ToLower(err.Error())
	for _, p := range []string{"head request", "http2", "http/2", "protocol error", "protocol_error", "malformed"} {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}

// exchangeMeta 是一次流量记录的出网归属与判定。
type exchangeMeta struct {
	// TaskID 是这条流量所属的任务（0 = 未归属）。
	TaskID int64
	// IntentID 是该流量携带的已验签意图号（0 = 旧令牌/浏览器通道，入图时按活动轨迹回填）。
	IntentID int64
	// Decision 是出网判定（allow / unattributed / deny）。
	Decision string
}

// record persists one exchange entirely in SQLite: metadata, bodies and the
// full-text index. Nothing is written to a per-request directory — only bodies
// above maxInlineBody spill to the content-addressed blob store.
func (t *Traffic) record(f *mproxy.Flow) {
	t.recordExchange(f, exchangeMeta{})
}

// recordExchange 记一条流量，并带上出网归属与判定。

// safeURLForLog 去掉 userinfo/query/fragment，避免 ?api_key= / ?token= 或代理令牌
// 随录制失败日志明文落盘（P2-68）。
func safeURLForLog(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<invalid-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

func (t *Traffic) recordExchange(f *mproxy.Flow, meta exchangeMeta) {
	// The write lock covers blob + index writes, so DeleteHost (and its blob GC)
	// can run under the same lock without racing a concurrent record.
	t.wmu.Lock()
	defer t.wmu.Unlock()
	host := f.Request.URL.Hostname()
	method := f.Request.Method
	tmpl := db.TemplatePath(f.Request.URL.EscapedPath())
	// 全量单调序号（不取模）：同秒超过 10000 条时 %04d+n%10000 会回绕并重名，
	// 配合显式 INSERT 会丢取证正文；保留「时间戳-序号」形态但序号不封顶。
	n := t.seq.Add(1)
	now := time.Now()
	id := fmt.Sprintf("%d-%d", now.Unix(), n)

	ct := f.Response.Header.Get("Content-Type")
	url := f.Request.URL.String()
	safeLogURL := safeURLForLog(url)
	reqHead := fmt.Sprintf("%s %s %s\n%s", method, f.Request.URL.RequestURI(), f.Request.Proto, requestHeaderLines(f.Request))
	respHead := fmt.Sprintf("HTTP %d\n%s", f.Response.StatusCode, headerLines(f.Response.Header))
	// Bodies are spilled before the transaction opens: blob writes are filesystem
	// work and must not sit inside the SQLite write lock.
	reqB := t.spill(f.Request.Body, f.Request.Header.Get("Content-Type"))
	respB := t.spill(f.Response.Body, ct)

	tx, err := t.db.Begin()
	if err != nil {
		log.Printf("[traffic] 记录 %s 失败（开启事务）：%v", safeLogURL, err)
		return
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed

	// path stays empty for db-resident exchanges; a non-empty path marks a legacy
	// row whose bodies still live in the old on-disk tree (see Get).
	// 显式 INSERT：id 冲突必须报错放弃，绝不 REPLACE 覆盖既有取证记录。
	res, err := tx.Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path,egress_task_id,egress_decision,intent_id)
VALUES(?,?,?,?,?,?,?,?,?,?,'',?,?,?)`,
		id, now.Unix(), host, method, tmpl, url, f.Response.StatusCode, ct,
		len(f.Request.Body), len(f.Response.Body), meta.TaskID, meta.Decision, meta.IntentID)
	if err != nil {
		log.Printf("[traffic] 记录 %s 失败（写索引）：%v", safeLogURL, err)
		return
	}
	rowid, err := res.LastInsertId()
	if err != nil {
		log.Printf("[traffic] 记录 %s 失败（取 rowid）：%v", safeLogURL, err)
		return
	}

	if _, err := tx.Exec(`INSERT INTO exchange_bodies(id,req_head,req_body,req_blob,resp_head,resp_body,resp_blob)
VALUES(?,?,?,?,?,?,?)`,
		id, reqHead, reqB.inline, nullIfEmpty(reqB.hash), respHead, respB.inline, nullIfEmpty(respB.hash)); err != nil {
		log.Printf("[traffic] 记录 %s 失败（写正文）：%v", safeLogURL, err)
		return
	}

	for _, h := range []string{reqB.hash, respB.hash} {
		if h == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT OR IGNORE INTO blob_refs(hash,exchange_id,task_id) VALUES(?,?,?)`, h, id, meta.TaskID); err != nil {
			log.Printf("[traffic] 记录 %s 失败（登记 blob 引用）：%v", safeLogURL, err)
			return
		}
	}

	if t.fts {
		// The index is fed from memory, so a body that spilled to _blobs is still
		// fully searchable even though only its preview is stored inline.
		idx := strings.Join([]string{url, reqHead, reqB.index, respHead, respB.index}, "\n")
		if _, err := tx.Exec(`INSERT INTO ex_fts(rowid,content) VALUES(?,?)`, rowid, idx); err != nil {
			log.Printf("[traffic] 记录 %s 失败（写全文索引）：%v", safeLogURL, err)
			return
		}
	}

	if err := tx.Commit(); err != nil {
		log.Printf("[traffic] 记录 %s 失败（提交）：%v", safeLogURL, err)
		return
	}
	// 观察者在提交成功之后叫：只报真落了库的流量，通知与事实一致。在录制写锁内
	// 执行——回调方契约见 SetFlowObserver（纯内存快路径，非阻塞投递）。
	if h := t.flowObserver.Load(); h != nil {
		h.fn(ExchangeMeta{ID: id, TS: now.Unix(), Host: host, Method: method,
			URLTemplate: tmpl, URL: url, Status: f.Response.StatusCode,
			ContentType: ct, RespLen: len(f.Response.Body),
			TaskID: meta.TaskID, IntentID: meta.IntentID})
	}
	// 纯 Go 0 Token 过滤与入图：allowlist + 非静态资源才提取 endpoint/参数写资产图，
	// 静态资源与范围外主机已经完整落证据，这里零影响。
	t.ingestExchangeAsset(f, id, meta)
}

// storedBody is one body after the inline/spill decision: inline is what goes in
// the SQLite column (the whole body, or a preview when spilled), hash names the
// blob when it spilled, and index is the text handed to FTS (empty for binary).
type storedBody struct {
	inline []byte
	hash   string
	index  string
}

// spill decides where one body lives. Small bodies stay inline. Large ones are
// written to the content-addressed store and keep a readable preview inline so a
// reader can identify them without fetching the blob. Either way, text bodies
// are handed to the full-text index in full (up to maxIndexBody) — indexing is
// independent of where the bytes end up.
func (t *Traffic) spill(body []byte, contentType string) storedBody {
	if len(body) == 0 {
		return storedBody{}
	}
	text := !isBinaryBody(contentType, body)
	indexText := func() string {
		if !text {
			return ""
		}
		return string(clipBytes(body, maxIndexBody))
	}
	if len(body) <= maxInlineBody {
		return storedBody{inline: body, index: indexText()}
	}

	sum := sha256.Sum256(body)
	h := hex.EncodeToString(sum[:])
	// One bucket level (256 buckets) is enough to keep any single directory small;
	// the store only ever holds bodies above maxInlineBody, deduplicated by hash.
	blobDir := filepath.Join(t.dir, "_blobs", "sha256", h[:2])
	if err := checkNoSymlinkPath(filepath.Join(t.dir, "_blobs"), blobDir); err != nil {
		log.Printf("[traffic] blob 目录拒绝符号链接：%v", err)
		return storedBody{inline: clipBytes(body, blobPreview), index: indexText()}
	}
	if err := os.MkdirAll(blobDir, 0o700); err != nil {
		log.Printf("[traffic] 创建 blob 目录失败：%v", err)
		return storedBody{inline: clipBytes(body, blobPreview), index: indexText()}
	}
	if err := os.Chmod(blobDir, 0o700); err != nil {
		log.Printf("[traffic] 收紧 blob 目录权限失败：%v", err)
		return storedBody{inline: clipBytes(body, blobPreview), index: indexText()}
	}
	blobPath := filepath.Join(blobDir, h+".bin")
	if info, err := os.Lstat(blobPath); os.IsNotExist(err) {
		f, err := os.OpenFile(blobPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY|openNoFollow, 0o600)
		if err != nil {
			log.Printf("[traffic] 写 blob %s 失败：%v", h, err)
			return storedBody{inline: clipBytes(body, blobPreview), index: indexText()}
		}
		_, werr := f.Write(body)
		cerr := f.Close()
		if werr != nil || cerr != nil {
			log.Printf("[traffic] 写 blob %s 失败：%v / %v", h, werr, cerr)
			return storedBody{inline: clipBytes(body, blobPreview), index: indexText()}
		}
	} else if err == nil && info.Mode().IsRegular() {
		// 归档恢复等旁路可能写入宽松权限；顺手收紧，不改写正文。
		// Lstat 排除符号链接：绝不跟随软链 chmod 到外部目标。
		if info.Mode().Perm() != 0o600 {
			if err := os.Chmod(blobPath, 0o600); err != nil {
				log.Printf("[traffic] 收紧 blob %s 权限失败：%v", h, err)
			}
		}
	} else {
		// 预置叶软链/非常规文件：不跟随、不覆盖，也不得声称已落盘该 hash
		// （读取侧 Lstat 排除软链，落一个读不出的 blob 引用会破坏证据完整性）。
		log.Printf("[traffic] blob %s 预置非常规文件，拒绝跟随：%v", h, err)
		return storedBody{inline: clipBytes(body, blobPreview), index: indexText()}
	}
	sb := storedBody{hash: h, index: indexText()}
	if text {
		sb.inline = []byte(truncateUTF8(body, blobPreview))
	} else {
		sb.inline = []byte(binaryTag(contentType, body))
	}
	return sb
}

// binaryTypes are content-type prefixes whose bodies are never worth indexing or
// previewing as text. Anything not listed is treated as text (with a NUL-byte
// check as backstop), so unusual-but-searchable types like application/sql or a
// bare text/* are not silently dropped from the index.
var binaryTypes = []string{
	"image/", "audio/", "video/", "font/",
	"application/octet-stream", "application/zip", "application/gzip",
	"application/x-gzip", "application/x-tar", "application/x-7z-compressed",
	"application/x-rar", "application/pdf", "application/x-msdownload",
	"application/vnd.android.package-archive", "application/java-archive",
	"application/wasm", "application/x-shockwave-flash",
}

func isBinaryBody(contentType string, body []byte) bool {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	if i := strings.IndexByte(ct, ';'); i >= 0 {
		ct = strings.TrimSpace(ct[:i])
	}
	for _, p := range binaryTypes {
		if strings.HasPrefix(ct, p) {
			return true
		}
	}
	// Backstop for mislabeled or absent content types: real text does not carry
	// NUL bytes, so a NUL in the head of the body means binary regardless.
	return bytes.IndexByte(clipBytes(body, 512), 0) >= 0
}

// binaryTag describes a spilled binary body in one line, including the leading
// magic bytes so a reader can recognize the format without downloading it.
func binaryTag(contentType string, body []byte) string {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		ct = "application/octet-stream"
	}
	magic := hex.EncodeToString(clipBytes(body, 4))
	return fmt.Sprintf("[binary %s, %d bytes, magic=%s]", ct, len(body), magic)
}

func clipBytes(b []byte, n int) []byte {
	if len(b) <= n {
		return b
	}
	return b[:n]
}

// truncateUTF8 cuts b to at most n bytes without splitting a multi-byte rune,
// so a preview never ends in half a CJK character.
func truncateUTF8(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	b = b[:n]
	// A rune is at most 4 bytes, so backing off 3 bytes always finds the boundary
	// (unless the input was already invalid UTF-8, in which case we keep the cut).
	for i := 0; i < utf8.UTFMax-1 && len(b) > 0; i++ {
		if r, size := utf8.DecodeLastRune(b); r != utf8.RuneError || size != 1 {
			break
		}
		b = b[:len(b)-1]
	}
	return string(b)
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func headerLines(h map[string][]string) string {
	var b strings.Builder
	for k, vs := range h {
		for _, v := range vs {
			b.WriteString(k)
			b.WriteString(": ")
			b.WriteString(v)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// requestHeaderLines restores the HTTP Host header, which net/http stores on
// Request.Host rather than in Header. Keeping it in request.http makes the raw
// capture complete and directly replayable.
func requestHeaderLines(req *mproxy.Request) string {
	headers := req.Header.Clone()
	headers.Del("Host")
	host := req.URL.Host
	if raw := req.Raw(); raw != nil && strings.TrimSpace(raw.Host) != "" {
		host = raw.Host
	}
	var b strings.Builder
	if host = strings.TrimSpace(host); host != "" {
		b.WriteString("Host: ")
		b.WriteString(host)
		b.WriteByte('\n')
	}
	b.WriteString(headerLines(headers))
	return b.String()
}

func sanitize(s string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", ":", "_", "?", "_", "*", "_", "\"", "_", "<", "_", ">", "_", "|", "_")
	out := r.Replace(s)
	if out == "" || out == "_" {
		return "root"
	}
	if len(out) > 120 {
		out = out[:120]
	}
	return out
}

var blobHashRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

// blobPath locates a stored blob. Current writes use one bucket level; blobs
// written before that change used two, so both layouts are probed rather than
// migrated.
func (t *Traffic) blobPath(hash string) (string, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	// Validated as pure hex before touching the filesystem, so a crafted hash can
	// never traverse out of the blob directory.
	if !blobHashRe.MatchString(hash) {
		return "", fmt.Errorf("非法的 blob hash")
	}
	for _, p := range []string{
		filepath.Join(t.dir, "_blobs", "sha256", hash[:2], hash+".bin"),
		filepath.Join(t.dir, "_blobs", "sha256", hash[:2], hash[2:4], hash+".bin"),
	} {
		// 逐段 Lstat 排除中间桶/叶软链（与写侧同口径），一旦命中软链直接失败，
		// 不再探测下一种布局。
		if err := checkNoSymlinkPath(filepath.Join(t.dir, "_blobs"), p); err != nil {
			return "", err
		}
		// Lstat 排除符号链接（os.Stat 会跟随预置叶软链读到外部文件）。
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", fmt.Errorf("blob %s 不存在", hash)
}

// Blob opens a spilled body for streaming; the caller must close the file.
// Streaming matters here: the driver exposes no incremental BLOB API, so keeping
// large bodies on disk is what lets them be served without loading them whole.
// BlobOwnedByTask 校验 (task_id, blob_hash) 归属（P2-1）：
// HTTP 下载面必须按任务核对 blob_refs，不能只凭 hash 取物理正文。
func (t *Traffic) BlobOwnedByTask(hash string, taskID int64) (bool, error) {
	if hash == "" || taskID <= 0 {
		return false, nil
	}
	var exists bool
	if err := t.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM blob_refs WHERE hash=? AND task_id=?)`, hash, taskID).Scan(&exists); err != nil {
		return false, err
	}
	return exists, nil
}

// ExchangeTaskID 读取一条 exchange 的归属任务（供 HTTP 详情面回传下载授权锚点）。
func (t *Traffic) ExchangeTaskID(id string) (int64, error) {
	var taskID int64
	if err := t.db.QueryRow(`SELECT COALESCE(egress_task_id,0) FROM exchanges WHERE id=?`, id).Scan(&taskID); err != nil {
		return 0, err
	}
	return taskID, nil
}

func (t *Traffic) Blob(hash string) (*os.File, int64, error) {
	p, err := t.blobPath(hash)
	if err != nil {
		return nil, 0, err
	}
	// O_NOFOLLOW 兜住 Lstat 与 Open 之间的叶软链替换窗口。
	f, err := os.OpenFile(p, os.O_RDONLY|openNoFollow, 0)
	if err != nil {
		return nil, 0, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		if err != nil {
			return nil, 0, err
		}
		return nil, 0, fmt.Errorf("blob %s 非常规文件", hash)
	}
	return f, st.Size(), nil
}

// BlobRange reads at most length bytes of a blob from offset, and reports the
// blob's total size. Used by the agent tool to page through a large body without
// pulling all of it into the model's context.
func (t *Traffic) BlobRange(hash string, offset, length int64) (data []byte, total int64, err error) {
	f, size, err := t.Blob(hash)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	if offset < 0 {
		offset = 0
	}
	if offset >= size {
		return nil, size, nil
	}
	if length <= 0 || offset+length > size {
		length = size - offset
	}
	buf := make([]byte, length)
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, size, err
	}
	return buf[:n], size, nil
}

// ExchangeMeta is one row of the index (returned by Search).
type ExchangeMeta struct {
	ID          string `json:"id"`
	TS          int64  `json:"ts"`
	Host        string `json:"host"`
	Method      string `json:"method"`
	URLTemplate string `json:"url_template"`
	URL         string `json:"url"`
	Status      int    `json:"status"`
	ContentType string `json:"content_type"`
	RespLen     int    `json:"resp_len"`
	Path        string `json:"path"`
	TaskID      int64  `json:"task_id,omitempty"`
	IntentID    int64  `json:"intent_id,omitempty"`
}

// Search returns paged exchange metadata (never bodies).
func (t *Traffic) Search(host string, page, size int) ([]ExchangeMeta, error) {
	if size <= 0 || size > 500 {
		size = 100
	}
	q := `SELECT id,ts,host,method,url_template,url,status,content_type,resp_len,path FROM exchanges`
	args := []any{}
	if host != "" {
		q += ` WHERE host=?`
		args = append(args, host)
	}
	q += ` ORDER BY ts DESC LIMIT ? OFFSET ?`
	args = append(args, size, page*size)
	rows, err := t.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExchangeMeta
	for rows.Next() {
		var m ExchangeMeta
		if err := rows.Scan(&m.ID, &m.TS, &m.Host, &m.Method, &m.URLTemplate, &m.URL, &m.Status, &m.ContentType, &m.RespLen, &m.Path); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ftsFilter builds the SQL condition restricting rows to those whose indexed
// text matches term. ok is false when full-text search cannot serve the term —
// no FTS index on this build, or fewer than three characters, which the trigram
// tokenizer cannot match — leaving callers to fall back to metadata matching.
func (t *Traffic) ftsFilter(term string) (cond string, arg any, ok bool) {
	term = strings.TrimSpace(term)
	if !t.fts || utf8.RuneCountInString(term) < minTrigram {
		return "", nil, false
	}
	// Qualify rowid with ex_fts: callers either join ex_fts or select from it,
	// and a bare rowid is ambiguous in a join with exchanges.
	return `ex_fts.rowid IN (SELECT rowid FROM ex_fts WHERE ex_fts MATCH ?)`, ftsQuote(term), true
}

// ftsQuote wraps a term as an FTS5 string literal so that punctuation and query
// operators inside it (quotes, AND/OR/NEAR, *, ^) are matched literally instead
// of being parsed as query syntax.
func ftsQuote(s string) string {
	return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
}

// TaskScope narrows exchanges to those belonging to one task on the operator
// traffic page. ExactTaskID > 0 uses exchanges.egress_task_id (exact attribution
// from the egress gate); otherwise the fallback restricts to Hosts within the
// [TSMin, TSMax] activity window (Unix seconds, 0 = unbounded). A zero-value
// scope means "no task filter", leaving queries byte-for-byte as before.
//
// This is an operator-side view filter only: agent tool reads still go through
// ScopeGate and db.TrafficScopeHosts — see server/finding_workflow.go.
type TaskScope struct {
	Active      bool // false = no task filter (legacy behavior)
	ExactTaskID int64
	Hosts       []string
	TSMin       int64
	TSMax       int64
}

// taskCond builds the shared WHERE fragment for Page and StatusCounts so the
// status distribution is always aggregated over the exact same task slice as
// the paged list. When no exact attribution exists, a task with no scope hosts
// owns no traffic (never widen to every host in the window).
func taskCond(sc TaskScope) (string, []any) {
	if !sc.Active {
		return "", nil
	}
	if sc.ExactTaskID > 0 {
		return "egress_task_id=?", []any{sc.ExactTaskID}
	}
	if len(sc.Hosts) == 0 {
		return "1=0", nil
	}
	ph := make([]string, len(sc.Hosts))
	args := make([]any, 0, len(sc.Hosts)+2)
	for i, h := range sc.Hosts {
		ph[i] = "?"
		args = append(args, strings.ToLower(strings.TrimSpace(h)))
	}
	conds := []string{"lower(host) IN (" + strings.Join(ph, ",") + ")"}
	if sc.TSMin > 0 {
		conds = append(conds, "ts>=?")
		args = append(args, sc.TSMin)
	}
	if sc.TSMax > 0 {
		conds = append(conds, "ts<=?")
		args = append(args, sc.TSMax)
	}
	return strings.Join(conds, " AND "), args
}

// ResolveTaskScope prefers exact egress_task_id attribution (any exchange
// recorded under taskID) and falls back to the task's asset hosts + activity
// window when historical traffic has no task id stamped on it.
func (t *Traffic) ResolveTaskScope(taskID int64, hosts []string, tsMin, tsMax int64) TaskScope {
	if taskID > 0 {
		var one int
		if err := t.db.QueryRow(`SELECT 1 FROM exchanges WHERE egress_task_id=? LIMIT 1`, taskID).Scan(&one); err == nil {
			return TaskScope{Active: true, ExactTaskID: taskID}
		}
	}
	return TaskScope{Active: true, Hosts: hosts, TSMin: tsMin, TSMax: tsMax}
}

// PageQuery bundles the optional filters and sort order for Page. Every filter
// is combined with AND; an empty string skips that filter, and RespMin/RespMax
// of -1 skip the response-size bounds. An empty Sort/Order defaults to
// newest-first by timestamp.
type PageQuery struct {
	Host    string    // host substring
	Method  string    // exact method (case-insensitive)
	Query   string    // broad search box: metadata columns OR captured text
	Body    string    // content box: captured request/response text only (full-text)
	Path    string    // url_template substring — the vulnerability's path
	Status  string    // exact code ("404") or class bucket ("4xx")
	RespMin int64     // minimum resp_len, or -1 when unset
	RespMax int64     // maximum resp_len, or -1 when unset
	Sort    string    // ts | status | resp_len (default ts)
	Order   string    // asc | desc (default desc)
	Task    TaskScope // optional task attribution (exact id or host+window fallback)
}

// sortColumns whitelists the columns Page may order by, so the caller-supplied
// Sort can never reach the SQL as anything but one of these fixed names.
var sortColumns = map[string]string{"ts": "ts", "status": "status", "resp_len": "resp_len"}

// statusFilter turns a status token into a SQL condition: an exact code ("404")
// matches that status, an "Nxx" class ("4xx") matches the whole hundreds band.
// ok is false for an empty or unrecognized token.
func statusFilter(s string) (cond string, args []any, ok bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "", nil, false
	}
	if len(s) == 3 && s[0] >= '1' && s[0] <= '5' && s[1] == 'x' && s[2] == 'x' {
		base := int(s[0]-'0') * 100
		return "status>=? AND status<?", []any{base, base + 100}, true
	}
	if n, err := strconv.Atoi(s); err == nil {
		return "status=?", []any{n}, true
	}
	return "", nil, false
}

// Page returns one page of exchange metadata for the traffic list, filtered by
// the criteria in f (all optional, combined with AND) and ordered by the
// requested column. Query is the broad search box (metadata columns OR, when the
// term is long enough for the trigram index, captured request/response text);
// Body narrows to exchanges whose captured text matches, via that same index.
// Also returns the total number of rows matching the filter (for the UI's
// pagination). Bodies are never included in the rows.
func (t *Traffic) Page(f PageQuery, page, size int) (rows []ExchangeMeta, total int, err error) {
	if size <= 0 || size > 500 {
		size = 100
	}
	if page < 0 {
		page = 0
	}
	where := ""
	ftsJoin := ""
	var args []any
	add := func(cond string, vs ...any) {
		if where == "" {
			where = " WHERE "
		} else {
			where += " AND "
		}
		where += cond
		args = append(args, vs...)
	}
	if cond, sargs := taskCond(f.Task); cond != "" {
		add(cond, sargs...)
	}
	if h := strings.TrimSpace(f.Host); h != "" {
		add("host LIKE ?", "%"+h+"%")
	}
	if m := strings.TrimSpace(f.Method); m != "" {
		add("method=?", strings.ToUpper(m))
	}
	if p := strings.TrimSpace(f.Path); p != "" {
		add("url_template LIKE ?", "%"+p+"%")
	}
	if cond, sargs, ok := statusFilter(f.Status); ok {
		add(cond, sargs...)
	}
	if f.RespMin >= 0 {
		add("resp_len>=?", f.RespMin)
	}
	if f.RespMax >= 0 {
		add("resp_len<=?", f.RespMax)
	}
	if s := strings.TrimSpace(f.Query); s != "" {
		like := "%" + s + "%"
		const meta = "host LIKE ? OR url LIKE ? OR url_template LIKE ? OR method LIKE ? OR content_type LIKE ? OR CAST(status AS TEXT) LIKE ?"
		// Metadata match OR full-text match: one search box, widest recall. Terms
		// too short for trigram silently fall back to metadata only.
		if cond, arg, ok := t.ftsFilter(s); ok {
			ftsJoin = ` JOIN ex_fts ON ex_fts.rowid = exchanges.rowid`
			add("(("+meta+") OR "+cond+")", like, like, like, like, like, like, arg)
		} else {
			add("("+meta+")", like, like, like, like, like, like)
		}
	}
	// Body is the dedicated content box: it only searches captured request/response
	// text, so it goes straight to the full-text index with no metadata fallback. A
	// term too short for the trigram tokenizer cannot be served and is skipped
	// rather than guessed at — the UI hints at the three-character minimum.
	if b := strings.TrimSpace(f.Body); b != "" {
		if cond, arg, ok := t.ftsFilter(b); ok {
			ftsJoin = ` JOIN ex_fts ON ex_fts.rowid = exchanges.rowid`
			add(cond, arg)
		}
	}
	if err = t.db.QueryRow(`SELECT COUNT(*) FROM exchanges`+ftsJoin+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	col := sortColumns[strings.ToLower(strings.TrimSpace(f.Sort))]
	if col == "" {
		col = "ts"
	}
	dir := "DESC"
	if strings.EqualFold(strings.TrimSpace(f.Order), "asc") {
		dir = "ASC"
	}
	// id embeds capture timestamp + sequence, so a trailing id DESC makes the order
	// total and pagination stable even when the sort column has many ties.
	sel := `SELECT id,ts,host,method,url_template,url,status,content_type,resp_len,path FROM exchanges` +
		ftsJoin + where + ` ORDER BY ` + col + ` ` + dir + `, id DESC LIMIT ? OFFSET ?`
	qargs := append(append([]any{}, args...), size, page*size)
	rs, err := t.db.Query(sel, qargs...)
	if err != nil {
		return nil, 0, err
	}
	defer rs.Close()
	for rs.Next() {
		var m ExchangeMeta
		if err := rs.Scan(&m.ID, &m.TS, &m.Host, &m.Method, &m.URLTemplate, &m.URL, &m.Status, &m.ContentType, &m.RespLen, &m.Path); err != nil {
			return nil, 0, err
		}
		rows = append(rows, m)
	}
	return rows, total, rs.Err()
}

// StatusCounts returns exchange counts grouped by status-code class (2/3/4/5 =
// 2xx/3xx/4xx/5xx) over the WHOLE store — not a single page — optionally scoped
// to one task via the same TaskScope condition Page uses. An empty scope gives
// the global distribution; a task scope gives that task's true distribution.
func (t *Traffic) StatusCounts(sc TaskScope) (map[int]int, error) {
	cond, args := taskCond(sc)
	where := ""
	if cond != "" {
		where = " WHERE " + cond
	}
	rows, err := t.db.Query(`SELECT COALESCE(status,0)/100 AS bucket, COUNT(*) FROM exchanges`+where+` GROUP BY bucket`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int]int{}
	for rows.Next() {
		var b, n int
		if err := rows.Scan(&b, &n); err != nil {
			return nil, err
		}
		out[b] = n
	}
	return out, rows.Err()
}

// MetaByIDs returns lightweight metadata for the requested exchange ids without
// touching any body column. Used by GET /api/traffic/meta?id= so a deep link can
// open an exchange that is not on the current traffic page.
func (t *Traffic) MetaByIDs(ids []string) ([]ExchangeMeta, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		ph[i] = "?"
		args[i] = id
	}
	rows, err := t.db.Query(`SELECT id,ts,host,method,url_template,url,status,content_type,resp_len,path FROM exchanges WHERE id IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExchangeMeta
	for rows.Next() {
		var m ExchangeMeta
		if err := rows.Scan(&m.ID, &m.TS, &m.Host, &m.Method, &m.URLTemplate, &m.URL, &m.Status, &m.ContentType, &m.RespLen, &m.Path); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Snippet excerpt bounds. A capped window keeps one search-feedback row compact
// even when a captured body is megabytes long; the \x01/\x02 markers wrap the
// exact hit so the UI can render <mark> without HTML injection.
const (
	snippetContext = 60
	snippetMaxLen  = 160
)

// BodyMatchSnippets returns id → highlighted excerpt for exchanges whose
// captured request/response text contains keyword, showing WHERE the broad or
// content search hit. Contentless ex_fts is only an index (never a source of
// text): FTS5 shortlists the candidate ids, and the excerpt is read from
// exchange_bodies. Empty map when keyword is shorter than the 3-rune trigram
// minimum, FTS is unavailable, or no body literal match exists.
func (t *Traffic) BodyMatchSnippets(ids []string, keyword string) (map[string]string, error) {
	out := map[string]string{}
	kw := strings.TrimSpace(keyword)
	if len(ids) == 0 || utf8.RuneCountInString(kw) < minTrigram {
		return out, nil
	}
	candidates := ids
	if t.fts {
		ph := make([]string, len(ids))
		args := make([]any, 0, len(ids)+1)
		args = append(args, ftsQuote(kw))
		for i, id := range ids {
			ph[i] = "?"
			args = append(args, id)
		}
		rows, err := t.db.Query(`SELECT e.id FROM ex_fts JOIN exchanges e ON e.rowid = ex_fts.rowid
WHERE ex_fts MATCH ? AND e.id IN (`+strings.Join(ph, ",")+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("正文片段 FTS 查询失败: %w", err)
		}
		candidates = nil
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("扫描 FTS 候选失败: %w", err)
			}
			candidates = append(candidates, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("遍历 FTS 候选失败: %w", err)
		}
		if len(candidates) == 0 {
			return out, nil
		}
	}
	ph := make([]string, len(candidates))
	args := make([]any, len(candidates))
	for i, id := range candidates {
		ph[i] = "?"
		args[i] = id
	}
	rows, err := t.db.Query(`SELECT b.id,b.req_head,b.req_body,b.req_blob,b.resp_head,b.resp_body,b.resp_blob,e.req_len,e.resp_len
FROM exchange_bodies b JOIN exchanges e ON e.id=b.id WHERE b.id IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("正文片段读取失败: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, reqHead, respHead string
		var reqBody, respBody []byte
		var reqBlob, respBlob sql.NullString
		var reqLen, respLen int
		if err := rows.Scan(&id, &reqHead, &reqBody, &reqBlob, &respHead, &respBody, &respBlob, &reqLen, &respLen); err != nil {
			return nil, fmt.Errorf("扫描正文片段失败: %w", err)
		}
		snip := snippetWithMark(assembleRaw(reqHead, reqBody, reqBlob, reqLen), kw)
		if snip == "" {
			snip = snippetWithMark(assembleRaw(respHead, respBody, respBlob, respLen), kw)
		}
		if snip != "" {
			out[id] = snip
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历正文片段失败: %w", err)
	}
	return out, nil
}

// snippetWithMark extracts a single-line, length-capped window around the first
// case-insensitive literal occurrence of kw, bracketing the hit with \x01/\x02.
// Matching on lowercased runes keeps byte/rune offsets aligned for CJK and
// Unicode case folding.
func snippetWithMark(text, kw string) string {
	lower := []rune(strings.ToLower(text))
	needle := []rune(strings.ToLower(kw))
	hit := -1
	for i := 0; i+len(needle) <= len(lower); i++ {
		ok := true
		for j, r := range needle {
			if lower[i+j] != r {
				ok = false
				break
			}
		}
		if ok {
			hit = i
			break
		}
	}
	rs := []rune(text)
	if hit < 0 || hit+len(needle) > len(rs) {
		return ""
	}
	start := hit - snippetContext
	if start < 0 {
		start = 0
	}
	end := hit + len(needle) + snippetContext
	if end > len(rs) {
		end = len(rs)
	}
	if end-start > snippetMaxLen {
		end = start + snippetMaxLen
		if end > len(rs) {
			end = len(rs)
			start = end - snippetMaxLen
			if start < 0 {
				start = 0
			}
		}
	}
	clean := func(rs []rune) string {
		return strings.Map(func(r rune) rune {
			if r < 0x20 || r == 0x7f {
				return ' '
			}
			return r
		}, string(rs))
	}
	var b strings.Builder
	if start > 0 {
		b.WriteString("…")
	}
	b.WriteString(clean(rs[start:hit]))
	b.WriteString("\x01")
	b.WriteString(clean(rs[hit : hit+len(needle)]))
	b.WriteString("\x02")
	b.WriteString(clean(rs[hit+len(needle) : end]))
	if end < len(rs) {
		b.WriteString("…")
	}
	return b.String()
}

// Get returns the full request/response text of one exchange. Bodies come from
// the database; rows recorded before bodies moved into SQLite carry a non-empty
// path and are read from the legacy on-disk tree instead, so history stays
// readable without being migrated.
func (t *Traffic) Get(id string) (req, resp string, err error) {
	var reqHead, respHead string
	var reqBody, respBody []byte
	var reqBlob, respBlob sql.NullString
	var reqLen, respLen int
	err = t.db.QueryRow(`SELECT b.req_head,b.req_body,b.req_blob,b.resp_head,b.resp_body,b.resp_blob,e.req_len,e.resp_len
FROM exchange_bodies b JOIN exchanges e ON e.id=b.id WHERE b.id=?`, id).
		Scan(&reqHead, &reqBody, &reqBlob, &respHead, &respBody, &respBlob, &reqLen, &respLen)
	if err == nil {
		return assembleRaw(reqHead, reqBody, reqBlob, reqLen), assembleRaw(respHead, respBody, respBlob, respLen), nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", "", err
	}

	var rel string
	if err = t.db.QueryRow(`SELECT path FROM exchanges WHERE id=?`, id).Scan(&rel); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(rel) == "" {
		return "", "", fmt.Errorf("exchange %s 无正文记录", id)
	}
	rb, _ := os.ReadFile(filepath.Join(t.dir, rel, "request.http"))
	pb, _ := os.ReadFile(filepath.Join(t.dir, rel, "response.http"))
	return string(rb), string(pb), nil
}

// assembleRaw rebuilds one side's raw HTTP text: head, blank line, body. A body
// that spilled to the blob store shows its inline preview followed by the blob
// pointer, so the reader can see what it is and fetch the rest by hash.
func assembleRaw(head string, body []byte, blob sql.NullString, total int) string {
	var b strings.Builder
	b.WriteString(head)
	b.WriteByte('\n')
	b.Write(body)
	if blob.Valid && blob.String != "" {
		fmt.Fprintf(&b, "\n…[truncated] @blob sha256:%s (len=%d)", blob.String, total)
	}
	return b.String()
}

// HostCount is one distinct recorded host plus its exchange count.
type HostCount struct {
	Host  string `json:"host"`
	Count int    `json:"count"`
}

// Hosts returns distinct recorded hosts with exchange counts, most recent
// activity first — powers the page's target picker.
func (t *Traffic) Hosts() ([]HostCount, error) {
	rows, err := t.db.Query(`SELECT host, COUNT(*) AS n, MAX(ts) AS last FROM exchanges GROUP BY host ORDER BY last DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []HostCount
	for rows.Next() {
		var h HostCount
		var last int64
		if err := rows.Scan(&h.Host, &h.Count, &last); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// Count returns total recorded exchanges.
func (t *Traffic) Count() (int, error) {
	var n int
	err := t.db.QueryRow(`SELECT COUNT(*) FROM exchanges`).Scan(&n)
	return n, err
}

// DeleteHost removes every recorded exchange whose host contains the given
// substring — mirroring the UI's host filter, so what you filtered is what gets
// deleted. Everything lives in SQLite, so the deletion is one transaction across
// the index, bodies, full-text index and blob references. Content-addressed
// blobs are shared across hosts and so are garbage-collected afterwards rather
// than deleted by host. Returns rows deleted.
func (t *Traffic) DeleteHost(host string) (int64, error) {
	// instr(host, ?) > 0 是字面子串匹配：host 形如 "%" 或 "_" 时不会被当成
	// LIKE 通配符删光全库，与 UI 的包含筛选语义一致。
	// P2-36：与列表面 LIKE（不区分大小写）同口径，避免「筛得到却删不掉」。
	const match = `instr(lower(host), lower(?)) > 0`
	t.wmu.Lock()
	defer t.wmu.Unlock()
	// Resolved before the rows go away: with a substring match, the index is the
	// only record of which host directories the filter actually hit.
	legacy, err := t.hostTrees(match, host)
	if err != nil {
		return 0, err
	}
	tx, err := t.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed
	n, err := t.deleteWhere(tx, match, host)
	if err != nil {
		return 0, err
	}
	// Staged before the commit so a filesystem failure can still abort the whole
	// deletion, and before gcBlobs so reference collection sees the correct live
	// set — a staged tree is invisible to it.
	stageDir, moves, err := t.stageTrees(legacy)
	if err != nil {
		return 0, errors.Join(err, restoreTrees(stageDir, moves))
	}
	if err := tx.Commit(); err != nil {
		return 0, errors.Join(fmt.Errorf("提交流量索引删除: %w", err), restoreTrees(stageDir, moves))
	}
	t.reapStage(stageDir)
	if n > 0 {
		t.reclaim()
		if err := t.gcBlobs(); err != nil {
			return n, err
		}
	}
	return n, nil
}

// DeleteAll removes every recorded exchange — the page's clear-everything
// action. It differs from the host-scoped deletions in two ways. It sweeps host
// directories without consulting the index, because "clear everything" should
// leave nothing behind and a directory whose rows are already gone would
// otherwise survive. And it ends with a full compaction: VACUUM costs what it
// keeps, so an emptied index is the one moment it is free, and it is also the
// only way to switch on auto_vacuum for a database created without it.
//
// Evidence already bound to a finding is untouched. Those bodies were copied
// into the evidence store when they were bound, precisely so that disposable
// traffic could be cleared without taking proof with it.
//
// Returns the number of exchanges deleted and how many bytes of index the
// compaction handed back.
func (t *Traffic) DeleteAll() (deleted int64, reclaimed int64, err error) {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	before := t.indexBytes()
	trees, err := t.allHostTrees()
	if err != nil {
		return 0, 0, err
	}
	tx, err := t.db.Begin()
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op once committed
	if deleted, err = t.deleteWhere(tx, `1=1`); err != nil {
		return 0, 0, err
	}
	// Staged before the commit so a filesystem failure can still abort the whole
	// deletion, exactly as in DeleteHost.
	stageDir, moves, err := t.stageTrees(trees)
	if err != nil {
		return 0, 0, errors.Join(err, restoreTrees(stageDir, moves))
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, errors.Join(fmt.Errorf("提交流量索引删除: %w", err), restoreTrees(stageDir, moves))
	}
	t.reapStage(stageDir)
	if err := t.gcBlobs(); err != nil {
		return deleted, 0, err
	}
	if err := t.compactIndex(); err != nil {
		// The deletion is already durable; compaction is disk space, not
		// correctness, so it must not turn a completed purge into a failed one.
		log.Printf("[traffic] 压实索引失败：%v", err)
		return deleted, 0, nil
	}
	return deleted, before - t.indexBytes(), nil
}

// allHostTrees lists every host directory left by the pre-SQLite layout. Unlike
// hostTrees it does not go through the index, so it also finds directories whose
// rows are already gone. Underscore-prefixed entries are the store's own
// (_index, _blobs, _ca, _delete_staging) and are never hosts.
func (t *Traffic) allHostTrees() ([]string, error) {
	entries, err := os.ReadDir(t.dir)
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() && !strings.HasPrefix(e.Name(), "_") {
			dirs = append(dirs, filepath.Join(t.dir, e.Name()))
		}
	}
	return dirs, nil
}

// compactIndex rewrites the index into a fresh file, which is what actually
// returns its pages to the filesystem. VACUUM's runtime and temporary space
// scale with the content it keeps, so this is only reached right after DeleteAll
// has emptied the index — never as a routine step. It doubles as the conversion
// path for a database created before auto_vacuum=incremental: that pragma only
// takes effect through the VACUUM that follows it, and both must run on the same
// connection. Callers must hold wmu.
func (t *Traffic) compactIndex() error {
	ctx := context.Background()
	conn, err := t.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if t.fts {
		// A full merge, not the bounded one reclaim uses: with the index emptied
		// there is nothing left to merge, so this only discards the tombstones.
		if _, err := conn.ExecContext(ctx, `INSERT INTO ex_fts(ex_fts) VALUES('optimize')`); err != nil {
			return fmt.Errorf("合并全文索引: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum=incremental`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("压实索引: %w", err)
	}
	var mode int
	if err := conn.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return err
	}
	// A legacy database has just been converted, so later deletions can reclaim
	// space on their own instead of waiting for another purge.
	t.incrementalVacuum = mode == autoVacuumIncremental
	if _, err := conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("截断 WAL: %w", err)
	}
	return nil
}

// deleteWhere removes every trace of the exchanges matching the condition:
// full-text index rows, bodies, blob references, and finally the index rows.
// Order matters — each sub-select reads exchanges, so that table is emptied last.
func (t *Traffic) deleteWhere(tx *sql.Tx, where string, args ...any) (int64, error) {
	if t.fts {
		// ex_fts is contentless and addressed by rowid, hence the rowid sub-select.
		if _, err := tx.Exec(`DELETE FROM ex_fts WHERE rowid IN (SELECT rowid FROM exchanges WHERE `+where+`)`, args...); err != nil {
			return 0, fmt.Errorf("删除全文索引: %w", err)
		}
	}
	if _, err := tx.Exec(`DELETE FROM exchange_bodies WHERE id IN (SELECT id FROM exchanges WHERE `+where+`)`, args...); err != nil {
		return 0, fmt.Errorf("删除正文: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM blob_refs WHERE exchange_id IN (SELECT id FROM exchanges WHERE `+where+`)`, args...); err != nil {
		return 0, fmt.Errorf("删除 blob 引用: %w", err)
	}
	res, err := tx.Exec(`DELETE FROM exchanges WHERE `+where, args...)
	if err != nil {
		return 0, fmt.Errorf("删除索引行: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// hostTrees returns the on-disk directory of every host matching the condition.
// Exchanges recorded since bodies moved into SQLite have no directory at all, so
// most of these paths simply will not exist — staging skips those. The lookup is
// deliberately not restricted to rows with a path: a host whose index rows are
// already gone can still have an orphaned directory, and deleting the host should
// take that with it.
func (t *Traffic) hostTrees(where string, args ...any) ([]string, error) {
	rows, err := t.db.Query(`SELECT DISTINCT host FROM exchanges WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dirs []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, err
		}
		dirs = append(dirs, filepath.Join(t.dir, sanitize(h)))
	}
	return dirs, rows.Err()
}

type stagedTrafficPath struct {
	source string
	staged string
}

type hostDeleteStageJournal struct {
	Version   int                   `json:"version"`
	ArchiveID int64                 `json:"archive_id,omitempty"`
	TaskID    int64                 `json:"task_id,omitempty"`
	Hosts     []string              `json:"hosts,omitempty"`
	Moves     []hostDeleteStageMove `json:"moves"`
}

type hostDeleteStageMove struct {
	Source string `json:"source"`
	Staged string `json:"staged"`
}

const hostDeleteStageJournalName = "journal.json"

// stageTrees moves host directories aside onto the same filesystem. The rename is
// atomic and instant, which buys two things the unlink cannot: the deletion stays
// reversible until the transaction commits, and the tree stops being visible to
// blob reference collection right away (legacyBlobRefs skips underscore-prefixed
// directories, so anything under _delete_staging is already out of the live set).
// An empty stageDir is returned when there was nothing to stage.
func (t *Traffic) stageTrees(dirs []string) (stageDir string, moves []stagedTrafficPath, err error) {
	return t.stageTreesForArchive(dirs, nil, 0, 0)
}

func (t *Traffic) stageTreesForArchive(dirs, hosts []string, archiveID, taskID int64) (stageDir string, moves []stagedTrafficPath, err error) {
	seen := make(map[string]struct{}, len(dirs))
	planned := make([]stagedTrafficPath, 0, len(dirs))
	for _, source := range dirs {
		if _, dup := seen[source]; dup {
			continue
		}
		seen[source] = struct{}{}
		if _, err := os.Lstat(source); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return stageDir, moves, fmt.Errorf("检查历史流量目录 %s: %w", source, err)
		}
		planned = append(planned, stagedTrafficPath{source: source})
	}
	// 归档路径即使一个历史 host 目录都没有(新装机的流量只落在 SQLite + _blobs)
	// 也必须留下 journal：崩溃点若落在 PostgreSQL 提交与 SQLite 提交之间，重启后
	// SQLite 事务被回滚，只有这份 journal 能让恢复流程补做 host 行的删除。少了它，
	// 已转冷任务的独占流量会永久留在热库里。
	uniqueHosts := uniqueArchiveHosts(hosts)
	if len(planned) == 0 && len(uniqueHosts) == 0 {
		return "", nil, nil
	}
	parent := filepath.Join(t.dir, "_delete_staging")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", nil, fmt.Errorf("创建流量暂存目录: %w", err)
	}
	if stageDir, err = os.MkdirTemp(parent, "hosts-"); err != nil {
		return "", nil, fmt.Errorf("创建流量暂存目录: %w", err)
	}
	journal := hostDeleteStageJournal{Version: 1, ArchiveID: archiveID, TaskID: taskID, Hosts: uniqueHosts}
	for i := range planned {
		planned[i].staged = filepath.Join(stageDir, fmt.Sprintf("%d-%s", i, filepath.Base(planned[i].source)))
		journal.Moves = append(journal.Moves, hostDeleteStageMove{Source: planned[i].source, Staged: planned[i].staged})
	}
	if err := writeHostDeleteStageJournal(filepath.Join(stageDir, hostDeleteStageJournalName), journal); err != nil {
		_ = os.RemoveAll(stageDir)
		return "", nil, err
	}
	for _, move := range planned {
		source, staged := move.source, move.staged
		if err := os.Rename(source, staged); err != nil {
			return stageDir, moves, fmt.Errorf("移出历史流量目录 %s: %w", source, err)
		}
		moves = append(moves, stagedTrafficPath{source: source, staged: staged})
	}
	return stageDir, moves, nil
}

func writeHostDeleteStageJournal(path string, journal hostDeleteStageJournal) error {
	raw, err := json.Marshal(journal)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := file.Write(raw); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

// restoreTrees puts staged directories back where they came from, newest move
// first, and drops the staging directory once everything is home.
func restoreTrees(stageDir string, moves []stagedTrafficPath) error {
	var errs []error
	for i := len(moves) - 1; i >= 0; i-- {
		move := moves[i]
		if _, err := os.Lstat(move.source); err == nil {
			errs = append(errs, fmt.Errorf("restore destination already exists: %s", move.source))
			continue
		} else if !os.IsNotExist(err) {
			errs = append(errs, fmt.Errorf("inspect restore destination %s: %w", move.source, err))
			continue
		}
		if err := os.Rename(move.staged, move.source); err != nil {
			errs = append(errs, fmt.Errorf("restore %s: %w", move.source, err))
		}
	}
	if len(errs) == 0 && stageDir != "" {
		if err := os.RemoveAll(stageDir); err != nil {
			errs = append(errs, fmt.Errorf("remove traffic stage: %w", err))
		}
	}
	return errors.Join(errs...)
}

// reapStage unlinks a committed staging directory in the background. This is the
// step that used to stall the recorder: a legacy tree mirrors the URL path per
// request and can hold hundreds of thousands of small files, and the whole unlink
// ran while the write lock was held. The rows are already gone by now, so losing
// this to a shutdown leaves garbage under _delete_staging, never inconsistent
// state.
func (t *Traffic) reapStage(stageDir string) {
	if stageDir == "" {
		return
	}
	t.reaping.Go(func() {
		if err := os.RemoveAll(stageDir); err != nil {
			log.Printf("[traffic] 清理历史流量目录 %s 失败：%v", stageDir, err)
		}
	})
}

// DeleteHostsExact removes recorded exchanges for a set of EXACT hosts (the
// batch path for the page's multi-select delete): index rows + each host's file
// tree, then one blob-GC pass. Exact match — unlike DeleteHost's substring —
// so picking "api.example.com" never sweeps "api.example.com.cn". Returns rows
// deleted. Duplicate hosts are harmless (idempotent deletes, single tree pass).
func (t *Traffic) DeleteHostsExact(hosts []string) (int64, error) {
	stage, err := t.StageDeleteHostsExact(hosts)
	if err != nil {
		return 0, err
	}
	deleted := stage.Deleted()
	if err := stage.Commit(); err != nil {
		return deleted, err
	}
	return deleted, nil
}

// HostDeleteStage keeps the SQLite delete transaction open so a task deletion
// can be coordinated with PostgreSQL: the traffic side is staged here and only
// committed once the caller's own transaction has succeeded. The Traffic write
// lock is held until Commit or Rollback, so no recorder can add rows or a blob
// reference for a host that is mid-deletion. Rolling back is just a transaction
// rollback now that nothing is moved on disk.
type HostDeleteStage struct {
	traffic  *Traffic
	tx       *sql.Tx
	stageDir string
	moves    []stagedTrafficPath
	deleted  int64
	done     bool
}

// Deleted reports the number of exchange rows selected by this stage.
func (s *HostDeleteStage) Deleted() int64 {
	if s == nil {
		return 0
	}
	return s.deleted
}

// StageDeleteHostsExact prepares a reversible exact-host deletion. Callers must
// finish every successful stage with Commit or Rollback.
func (t *Traffic) StageDeleteHostsExact(hosts []string) (*HostDeleteStage, error) {
	return t.stageDeleteHostsExact(hosts, 0, 0)
}

// StageDeleteHostsExactForArchive ties the reversible traffic deletion to a
// persistent task archive. Startup recovery uses archiveCommitted to decide
// whether an interrupted stage must be completed or rolled back.
func (t *Traffic) StageDeleteHostsExactForArchive(hosts []string, archiveID, taskID int64) (*HostDeleteStage, error) {
	if archiveID <= 0 || taskID <= 0 {
		return nil, errors.New("archive and task ids must be positive")
	}
	return t.stageDeleteHostsExact(hosts, archiveID, taskID)
}

func (t *Traffic) stageDeleteHostsExact(hosts []string, archiveID, taskID int64) (*HostDeleteStage, error) {
	t.wmu.Lock()
	stage := &HostDeleteStage{traffic: t}
	fail := func(cause error) (*HostDeleteStage, error) {
		if rollbackErr := stage.rollbackLocked(); rollbackErr != nil {
			return nil, errors.Join(cause, fmt.Errorf("回滚流量删除: %w", rollbackErr))
		}
		return nil, cause
	}
	abort := func(cause error) (*HostDeleteStage, error) {
		t.wmu.Unlock()
		stage.done = true
		return nil, cause
	}

	unique := make([]string, 0, len(hosts))
	seen := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		if _, ok := seen[host]; ok {
			continue
		}
		seen[host] = struct{}{}
		unique = append(unique, host)
	}

	// Exact hosts are known up front, so their directories are derived directly
	// rather than looked up: a host whose index rows are already gone can still
	// own an orphaned directory that this deletion should take with it.
	legacy := make([]string, 0, len(unique))
	for _, h := range unique {
		legacy = append(legacy, filepath.Join(t.dir, sanitize(h)))
	}

	tx, err := t.db.Begin()
	if err != nil {
		return abort(err)
	}
	stage.tx = tx
	for _, h := range unique {
		n, err := t.deleteWhere(tx, `host=?`, h)
		if err != nil {
			return fail(err)
		}
		stage.deleted += n
	}

	stage.stageDir, stage.moves, err = t.stageTreesForArchive(legacy, unique, archiveID, taskID)
	if err != nil {
		return fail(err)
	}
	return stage, nil
}

// RecoverHostDeleteStages resolves filesystem moves left by a process exit.
// SQLite rolls open transactions back on restart, while the supplied callback
// identifies task archives whose PostgreSQL compaction already committed.
func (t *Traffic) RecoverHostDeleteStages(archiveCommitted func(int64, int64) (bool, error)) error {
	if t == nil {
		return nil
	}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	parent := filepath.Join(t.dir, "_delete_staging")
	entries, err := os.ReadDir(parent)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	needsGC := false
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		stageDir := filepath.Join(parent, entry.Name())
		raw, err := os.ReadFile(filepath.Join(stageDir, hostDeleteStageJournalName))
		if os.IsNotExist(err) {
			// Older versions did not persist enough information for lossless
			// recovery. Keep the directory for manual inspection.
			continue
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		var journal hostDeleteStageJournal
		if err := json.Unmarshal(raw, &journal); err != nil {
			errs = append(errs, fmt.Errorf("读取流量暂存日志 %s: %w", stageDir, err))
			continue
		}
		if journal.Version != 1 {
			errs = append(errs, fmt.Errorf("流量暂存日志 %s 的版本 %d 不受支持", stageDir, journal.Version))
			continue
		}
		moves := make([]stagedTrafficPath, 0, len(journal.Moves))
		for _, move := range journal.Moves {
			if !pathWithin(t.dir, move.Source) || !pathWithin(stageDir, move.Staged) {
				errs = append(errs, fmt.Errorf("流量暂存日志包含越界路径: %s", stageDir))
				moves = nil
				break
			}
			if _, err := os.Lstat(move.Staged); err == nil {
				moves = append(moves, stagedTrafficPath{source: move.Source, staged: move.Staged})
			} else if !os.IsNotExist(err) {
				errs = append(errs, err)
				moves = nil
				break
			}
		}
		if moves == nil {
			continue
		}
		committed := false
		if journal.ArchiveID > 0 {
			if archiveCommitted == nil {
				errs = append(errs, fmt.Errorf("流量归档 %d 无状态解析器", journal.ArchiveID))
				continue
			}
			committed, err = archiveCommitted(journal.ArchiveID, journal.TaskID)
			if err != nil {
				errs = append(errs, err)
				continue
			}
		} else if len(journal.Hosts) > 0 {
			committed, err = t.hostsHaveNoExchanges(journal.Hosts)
			if err != nil {
				errs = append(errs, err)
				continue
			}
		}
		if !committed {
			if err := restoreTrees(stageDir, moves); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if err := t.deleteArchivedHosts(journal.Hosts); err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.RemoveAll(stageDir); err != nil {
			errs = append(errs, err)
			continue
		}
		needsGC = true
	}
	if needsGC {
		t.reclaim()
		if err := t.gcBlobs(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (t *Traffic) hostsHaveNoExchanges(hosts []string) (bool, error) {
	for _, host := range hosts {
		var count int
		if err := t.db.QueryRow(`SELECT count(*) FROM exchanges WHERE host=?`, host).Scan(&count); err != nil {
			return false, err
		}
		if count > 0 {
			return false, nil
		}
	}
	return true, nil
}

func (t *Traffic) deleteArchivedHosts(hosts []string) error {
	tx, err := t.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, host := range hosts {
		if _, err := t.deleteWhere(tx, `host=?`, host); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func pathWithin(root, candidate string) bool {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return false
	}
	candidateAbs, err := filepath.Abs(candidate)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(rootAbs, candidateAbs)
	return err == nil && relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

// Rollback discards the staged deletion, leaving the traffic store untouched.
func (s *HostDeleteStage) Rollback() error {
	if s == nil || s.done {
		return nil
	}
	return s.rollbackLocked()
}

func (s *HostDeleteStage) rollbackLocked() error {
	if s == nil || s.done {
		return nil
	}
	var errs []error
	if s.tx != nil {
		if err := s.tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
			errs = append(errs, fmt.Errorf("回滚流量索引: %w", err))
		}
	}
	if err := restoreTrees(s.stageDir, s.moves); err != nil {
		errs = append(errs, err)
	}
	s.done = true
	s.traffic.wmu.Unlock()
	return errors.Join(errs...)
}

// Commit makes the staged deletion permanent. SQLite is committed only after
// the caller has committed its PostgreSQL task deletion.
func (s *HostDeleteStage) Commit() error {
	if s == nil || s.done {
		return nil
	}
	if err := s.tx.Commit(); err != nil {
		// A failed SQLite commit normally rolls the transaction back. Restore the
		// trees so the traffic store remains internally consistent and recoverable.
		restoreErr := restoreTrees(s.stageDir, s.moves)
		s.done = true
		s.traffic.wmu.Unlock()
		return errors.Join(fmt.Errorf("提交流量索引删除: %w", err), restoreErr)
	}
	// Unlinking the staged trees is what used to hold the write lock for hours;
	// it now runs in the background, while collection below only needs them to be
	// out of the live tree — which the staging rename already guaranteed.
	s.traffic.reapStage(s.stageDir)
	s.traffic.reclaim()
	var errs []error
	if err := s.traffic.gcBlobs(); err != nil {
		errs = append(errs, fmt.Errorf("回收流量 blob: %w", err))
	}
	s.done = true
	s.traffic.wmu.Unlock()
	return errors.Join(errs...)
}

// indexBytes is the index's real footprint on disk: the database plus its
// write-ahead log and shared-memory file, since those are what an operator sees
// the data directory holding.
func (t *Traffic) indexBytes() int64 {
	base := filepath.Join(t.dir, "_index", "index.sqlite")
	var total int64
	for _, p := range []string{base, base + "-wal", base + "-shm"} {
		if st, err := os.Stat(p); err == nil {
			total += st.Size()
		}
	}
	return total
}

// ReclaimStatus 是流量索引库的空间回收状态（K-08，0.15.234）：删除后释放的页
// 是否还回了文件（auto_vacuum/incremental_vacuum）、还剩多少待回收
// （freelist_pages）、文件现在多大、上次后台回收干了多少活。只读查询——
// PRAGMA 读取不持写锁，与录制/回收并发安全（freelist/auto_vacuum 是库级属性，
// 从连接池任一连接读都一致）。
type ReclaimStatus struct {
	AutoVacuum         int   `json:"auto_vacuum"` // 0=none 1=full 2=incremental
	IncrementalVacuum  bool  `json:"incremental_vacuum"`
	FreelistPages      int   `json:"freelist_pages"`
	IndexFileBytes     int64 `json:"index_file_bytes"`          // db+wal+shm 总占用（indexBytes 同口径）
	LastReclaimAt      int64 `json:"last_reclaim_at,omitempty"` // unix nanos；0 = 尚未回收过
	LastReclaimedPages int   `json:"last_reclaimed_pages"`
}

// ReclaimStatus 汇总索引库回收状态（K-08 可观测性缺口）。
func (t *Traffic) ReclaimStatus() (ReclaimStatus, error) {
	st := ReclaimStatus{
		IncrementalVacuum:  t.incrementalVacuum,
		IndexFileBytes:     t.indexBytes(),
		LastReclaimAt:      t.lastReclaimAt.Load(),
		LastReclaimedPages: int(t.lastReclaimedPages.Load()),
	}
	var mode, free int
	if err := t.db.QueryRow(`PRAGMA auto_vacuum`).Scan(&mode); err != nil {
		return st, err
	}
	st.AutoVacuum = mode
	st.IncrementalVacuum = mode == autoVacuumIncremental
	if err := t.db.QueryRow(`PRAGMA freelist_count`).Scan(&free); err != nil {
		return st, err
	}
	st.FreelistPages = free
	return st, nil
}

// CompactIndex 是人工压实入口（K-08 缺口二）：老库（建库时 auto_vacuum=0）的
// 一次性转换路径——此前只有 DeleteAll 清空后才会走到 compactIndex，存量旧库
// 只要不清空就永远无法启用增量回收。复用 compactIndex()（FTS optimize +
// auto_vacuum=incremental + VACUUM + WAL 截断）；wmu 写锁与 record()/reclaim()
// 互斥——压实期间新录制排队等待（不丢数据），互斥本身也保证不会有第二个压实
// 并发执行。
func (t *Traffic) CompactIndex() error {
	t.wmu.Lock()
	defer t.wmu.Unlock()
	return t.compactIndex()
}

// reclaim hands space freed by a deletion back to the filesystem. Deleting rows
// only makes them invisible: SQLite chains their pages onto a freelist, and
// deleting from the contentless_delete full-text index writes tombstones rather
// than removing the postings they hide. Neither shrinks a single byte on disk,
// and since bodies below maxInlineBody live in that same file, an install that
// captures heavily ends up holding far more than the traffic it still has.
//
// The work is done in the background, in bounded steps that drop the write lock
// between them, because it is proportional to what was deleted — freeing several
// gigabytes under one lock would stall record(), which go-mitmproxy calls before
// it replies to the client, and so would stall the requests being recorded.
// Safe to call with wmu held: the background pass simply waits for it.
//
// Best-effort throughout. Failing to reclaim costs disk space, never
// correctness, so errors are logged and the next deletion resumes the work.
func (t *Traffic) reclaim() {
	if !t.reclaiming.CompareAndSwap(false, true) {
		return // one pass at a time; a second would only contend for the lock
	}
	t.reaping.Go(func() {
		defer t.reclaiming.Store(false)
		// One pinned connection for the whole pass: a long reclamation issues
		// hundreds of statements, and letting the pool hand each one a different
		// connection would both churn connections and split the freelist readings
		// that decide when to stop away from the vacuum they measure.
		ctx := context.Background()
		conn, err := t.db.Conn(ctx)
		if err != nil {
			log.Printf("[traffic] 回收索引空间失败（获取连接）：%v", err)
			return
		}
		defer conn.Close()
		deadline := time.Now().Add(reclaimBudget)
		merges := reclaimMergeSteps
		for step := 0; ; step++ {
			t.wmu.Lock()
			progressed, freed, err := t.reclaimChunk(ctx, conn, &merges)
			t.wmu.Unlock()
			if err != nil {
				log.Printf("[traffic] 回收索引空间失败：%v", err)
				return
			}
			// K-08 可观测性：本步把多少空闲页还给了文件系统——ReclaimStatus
			// 读的就是这两个计数（原子写，读取方不持锁）。
			if freed > 0 {
				t.lastReclaimedPages.Add(int64(freed))
				t.lastReclaimAt.Store(time.Now().UnixNano())
			}
			if !progressed {
				break
			}
			if t.stopping() {
				return // shutdown must not wait out the remaining budget
			}
			if step+1 >= reclaimMaxSteps {
				log.Printf("[traffic] 索引空间回收未做完（已用满 %d 步上限），下次删除时继续", reclaimMaxSteps)
				return
			}
			if time.Now().After(deadline) {
				log.Printf("[traffic] 索引空间回收未做完（已用满 %s 预算），下次删除时继续", reclaimBudget)
				return
			}
		}
		// Truncating the log is what makes the reclamation visible on disk: in WAL
		// mode the freed pages are recorded there first, and a PASSIVE checkpoint
		// would leave the log itself sitting at its high-water mark.
		t.wmu.Lock()
		defer t.wmu.Unlock()
		if _, err := conn.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
			log.Printf("[traffic] 截断 WAL 失败：%v", err)
		}
	})
}

// reclaimChunk does one bounded step and reports whether it made progress, which
// is what the caller loops on, plus how many freelist pages the step handed back
// to the filesystem (the K-08 observability counters). merges carries the
// remaining full-text merge budget and is spent down here. Callers must hold wmu.
func (t *Traffic) reclaimChunk(ctx context.Context, conn *sql.Conn, merges *int) (bool, int, error) {
	progressed := false
	freed := 0
	if t.fts && *merges > 0 {
		// A negative rank is fts5's page budget for one incremental merge.
		if _, err := conn.ExecContext(ctx, `INSERT INTO ex_fts(ex_fts, rank) VALUES('merge', ?)`, -reclaimMergePages); err != nil {
			return false, 0, fmt.Errorf("合并全文索引: %w", err)
		}
		*merges--
		progressed = true
	}
	if !t.incrementalVacuum {
		// incremental_vacuum is a silent no-op on a database created with
		// auto_vacuum=0; only a full compaction can convert one. Merging the
		// full-text index above still pays off, so stop here rather than earlier.
		return progressed, 0, nil
	}
	var before, after int
	if err := conn.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&before); err != nil {
		return false, 0, err
	}
	if before == 0 {
		return progressed, 0, nil
	}
	// The budget is a constant and PRAGMA arguments cannot be bound as parameters.
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, reclaimChunkPages)); err != nil {
		return false, 0, fmt.Errorf("回收索引空闲页: %w", err)
	}
	if err := conn.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&after); err != nil {
		return false, 0, err
	}
	// Progress, not an empty freelist, is the right stopping condition:
	// incremental_vacuum can only release pages it manages to move to the end of
	// the file, so a residual freelist it cannot shrink is a normal outcome.
	if after < before {
		freed = before - after
	}
	return progressed || after < before, freed, nil
}

// gcBlobs removes blobs that no remaining exchange references. Live references
// come from blob_refs, so collection is one query plus a sweep of the blob
// directory — no exchange body is ever read. Emptied bucket directories are
// removed as well; the previous file-scanning collector deleted only files and
// left the buckets behind permanently. Best-effort: walk errors only skip the
// affected entries. Callers must hold wmu so this never races a concurrent
// record() writing a fresh blob + reference.
func (t *Traffic) gcBlobs() error {
	refs := make(map[string]struct{})
	rows, err := t.db.Query(`SELECT DISTINCT hash FROM blob_refs`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return err
		}
		refs[h] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if err := t.legacyBlobRefs(refs); err != nil {
		return err
	}

	root := filepath.Join(t.dir, "_blobs", "sha256")
	var buckets []string
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil
		}
		if d.IsDir() {
			if p != root {
				buckets = append(buckets, p)
			}
			return nil
		}
		h := strings.TrimSuffix(d.Name(), ".bin")
		if _, ok := refs[h]; !ok {
			// 卡3：删前先问宿主只读保护回调（PG blobstore_refs）；判真或读错
			// 一律跳过不删，避免 traffic GC 误删只被 PG 引用的 spill 产物。
			if t.blobProtected != nil {
				protected, perr := t.blobProtected(h)
				if perr != nil || protected {
					log.Printf("[traffic] GC 跳过受保护/判定失败的 blob hash=%s protected=%v err=%v（fail-closed）", h, protected, perr)
					return nil
				}
			}
			os.Remove(p)
		}
		return nil
	}); err != nil {
		return err
	}
	// Deepest first, so a two-level bucket left by the old layout collapses fully.
	// Remove fails harmlessly on a non-empty directory — exactly the guard needed
	// to avoid deleting a bucket that still holds live blobs.
	sort.Slice(buckets, func(i, j int) bool { return len(buckets[i]) > len(buckets[j]) })
	for _, b := range buckets {
		os.Remove(b)
	}
	return nil
}

// legacyBlobRefs adds hashes referenced by pre-SQLite exchanges, whose bodies are
// still .http files on disk holding "@blob sha256:<hex>" pointers. Without this
// the first collection after the upgrade would delete blobs that history still
// points at. Skipped entirely once no legacy rows remain — the steady state — so
// the tree walk is transitional rather than a permanent cost.
func (t *Traffic) legacyBlobRefs(refs map[string]struct{}) error {
	var n int
	if err := t.db.QueryRow(`SELECT COUNT(*) FROM exchanges WHERE path<>''`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	blobRe := regexp.MustCompile(`@blob sha256:([0-9a-f]{64})`)
	return filepath.WalkDir(t.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d == nil {
			return nil // skip unreadable entries
		}
		if d.IsDir() {
			// _blobs/_index/_ca never contain references; skip their subtrees.
			if p != t.dir && strings.HasPrefix(d.Name(), "_") {
				return filepath.SkipDir
			}
			return nil
		}
		if nm := d.Name(); nm != "request.http" && nm != "response.http" {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		for _, m := range blobRe.FindAllSubmatch(b, -1) {
			refs[string(m[1])] = struct{}{}
		}
		return nil
	})
}

// query returns one page of exchange metadata filtered by host and/or a url
// substring. Default page size is intentionally small (3) to keep tool results
// lightweight and capped at 10; page is 0-based (page*limit offset).
func (t *Traffic) query(host, contains, bodyContains string, page, limit int) ([]ExchangeMeta, error) {
	if limit <= 0 {
		limit = 3
	}
	if limit > 10 {
		limit = 10
	}
	if page < 0 {
		page = 0
	}
	var bodyCond string
	var bodyArg any
	if b := strings.TrimSpace(bodyContains); b != "" {
		cond, arg, ok := t.ftsFilter(b)
		if !ok {
			if !t.fts {
				return nil, fmt.Errorf("当前实例未启用全文索引，无法按正文搜索")
			}
			return nil, fmt.Errorf("正文搜索关键词至少需要 %d 个字符（当前 %d 个）", minTrigram, utf8.RuneCountInString(b))
		}
		bodyCond, bodyArg = cond, arg
	}
	join := ""
	if bodyCond != "" {
		join = ` JOIN ex_fts ON ex_fts.rowid = exchanges.rowid`
	}
	q := `SELECT id,ts,host,method,url_template,url,status,content_type,resp_len,path FROM exchanges` + join + ` WHERE 1=1`
	args := []any{}
	if host != "" {
		hostName, port, err := normalizeSearchHost(host)
		if err != nil {
			return nil, err
		}
		q += ` AND host=?`
		args = append(args, hostName)
		if port != "" {
			// Recorded rows historically store URL.Hostname() (without the port),
			// so constrain the original URL authority as a compatibility fallback.
			// New and old captures therefore share the same search contract.
			authority := net.JoinHostPort(hostName, port)
			q += ` AND (url LIKE ? OR url LIKE ? OR url LIKE ?)`
			args = append(args,
				"%://"+authority+"/%",
				"%://"+authority+"?%",
				"%://"+authority,
			)
		}
	}
	if contains != "" {
		q += ` AND (url LIKE ? OR url_template LIKE ?)`
		args = append(args, "%"+contains+"%", "%"+contains+"%")
	}
	if bodyCond != "" {
		q += ` AND ` + bodyCond
		args = append(args, bodyArg)
	}
	q += ` ORDER BY ts DESC LIMIT ? OFFSET ?`
	args = append(args, limit, page*limit)
	rows, err := t.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExchangeMeta
	for rows.Next() {
		var m ExchangeMeta
		if err := rows.Scan(&m.ID, &m.TS, &m.Host, &m.Method, &m.URLTemplate, &m.URL, &m.Status, &m.ContentType, &m.RespLen, &m.Path); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// normalizeSearchHost accepts the forms agents commonly have at hand while
// keeping the stored host (URL.Hostname()) as the canonical host key. A port,
// when supplied, is applied to the URL authority so captures from different
// services on the same IP cannot be mixed.
func normalizeSearchHost(raw string) (host, port string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", errors.New("host 为必填参数")
	}
	if strings.Contains(raw, "://") {
		u, parseErr := url.Parse(raw)
		if parseErr != nil || u.Host == "" {
			return "", "", fmt.Errorf("无法解析 host：%q", raw)
		}
		host, port = u.Hostname(), u.Port()
	} else if h, p, splitErr := net.SplitHostPort(raw); splitErr == nil {
		host, port = h, p
	} else if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		host = strings.TrimSuffix(strings.TrimPrefix(raw, "["), "]")
	} else {
		host = raw
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	if host == "" {
		return "", "", fmt.Errorf("无法解析 host：%q", raw)
	}
	if port != "" {
		p, parseErr := strconv.Atoi(port)
		if parseErr != nil || p < 1 || p > 65535 {
			return "", "", fmt.Errorf("端口无效：%q", port)
		}
		port = strconv.Itoa(p)
	}
	return strings.ToLower(host), port, nil
}

// SetBlobProtected 注入宿主只读 blob 保护回调（卡3，与 blobstore.Store.Protected
// 反向对称）。生产在 NewManager 装配 traffic 后调用，须在 GC 启动前设置；nil 表示
// 无额外保护，保持既有 traffic SQLite blob_refs 回收语义。
func (t *Traffic) SetBlobProtected(fn func(hash string) (bool, error)) {
	t.blobProtected = fn
}

// SetScopeGate 注入流量的范围门。门缺失时读取按拒绝处理（fail-closed）。
func (t *Traffic) SetScopeGate(gate ScopeGate) {
	t.scope.Store(&scopeGateHolder{gate: gate})
}

// flowObserverHolder 装录制观察者。指针容器为了原子替换（同 scope）。
type flowObserverHolder struct{ fn func(ExchangeMeta) }

// scopeChannelHolder 装动态范围通道：通道名 + 每次判定现查的 host 允许集。
type scopeChannelHolder struct {
	name  string
	hosts func() ([]string, error)
}

// SetFlowObserver 注入录制观察者（L-04 MITM 项目代理，0.15.242）：每成功落一条
// 流量回调一次，参数是刚写入索引的元数据。回调在录制写锁内执行，必须是纯内存
// 快路径（实时推送自己用非阻塞队列，慢订阅不得反压录制）；回调抛 panic 不被
// 捕获——观察者是宿主自己接的线，写错了应该在宿主测试里炸出来。未注入 = 行为
// 与注入前完全一致。
func (t *Traffic) SetFlowObserver(fn func(ExchangeMeta)) {
	if fn == nil {
		t.flowObserver.Store(nil)
		return
	}
	t.flowObserver.Store(&flowObserverHolder{fn: fn})
}

// SetScopeChannel 给本实例装一条动态范围通道（L-04 MITM 项目代理，0.15.242）：
// 未归属请求（操作者浏览器的人工渗透流量）允许打到 hosts() 现查出的项目范围
// host，放行走平台通道同一条 decision=channel 留痕口径（egressDecide）。
// hosts() 出错或返回空 ⇒ 该次未归属判定全拒（fail-closed：范围判定坏掉只会
// 更严）。全局代理不装 ⇒ A-01「未归属默认拒绝」基线原样保持。
func (t *Traffic) SetScopeChannel(name string, hosts func() ([]string, error)) {
	if name == "" || hosts == nil {
		t.scopeChannel.Store(nil)
		return
	}
	t.scopeChannel.Store(&scopeChannelHolder{name: name, hosts: hosts})
}

// StopProxy 关闭代理监听（L-04 MITM 项目代理，0.15.242）：进程不退、录制索引
// 与已落流量原样保留，只是不再接受新连接——项目代理「停止」语义。底层是
// http.Server.Close（监听器+活动连接一起收），Start 的 goroutine 随之返回。
// 未启动过代理的实例是空操作。
func (t *Traffic) StopProxy() error {
	if t == nil {
		return nil
	}
	t.proxyMu.Lock()
	t.proxyStopped = true
	p := t.proxy
	t.proxy = nil
	gd := t.guardedDial
	t.guardedDial = nil
	t.proxyMu.Unlock()
	if gd != nil {
		_ = gd.Close()
	}
	if p == nil {
		return nil
	}
	return p.Close()
}

// errTrafficScopeUnavailable 是「范围门没装」时的拒绝文案。
var errTrafficScopeUnavailable = errors.New("流量读取范围未配置：无法校验本次调用是否有权读取该目标")

// errTrafficOutOfScope 是范围外目标的统一拒绝文案。
//
// 不解释目标是否存在、不带出范围外目标的任何细节 —— 拒绝本身不该变成一个
// 存在性探测器。「目标不存在」与「目标不在范围内」共用同一句文案。
var errTrafficOutOfScope = errors.New("该目标不在本任务范围内")

// hostInScope 判定 host 是否在本次调用的可读范围内。
func (t *Traffic) hostInScope(ctx context.Context, host string) (bool, error) {
	hosts, err := t.allowedHosts(ctx)
	if err != nil {
		return false, err
	}
	return hostAllowed(hosts, host), nil
}

// allowedHosts 解析本次调用可读的 host 集合。
//
// 每次调用解析一次：traffic_blob 可能有多个引用 host，重复解析会重复打库。
func (t *Traffic) allowedHosts(ctx context.Context) ([]string, error) {
	holder := t.scope.Load()
	if holder == nil || holder.gate == nil {
		return nil, errTrafficScopeUnavailable
	}
	return holder.gate.AllowedHosts(ctx)
}

// hostAllowed 报告 host 是否在可读集合里（去空格、大小写不敏感）。
func hostAllowed(hosts []string, host string) bool {
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	for _, h := range hosts {
		if strings.EqualFold(strings.TrimSpace(h), host) {
			return true
		}
	}
	return false
}

// exchangeHost 返回一条流量所属的 host。找不到时返回 sql.ErrNoRows。
func (t *Traffic) exchangeHost(id string) (string, error) {
	var host string
	if err := t.db.QueryRow(`SELECT host FROM exchanges WHERE id=?`, id).Scan(&host); err != nil {
		return "", err
	}
	return host, nil
}

// blobHosts 返回引用某个 blob 的流量所属的 host 集合。
//
// blob 是内容寻址的：同一个 hash 在任何 host 上都是同一份字节，所以只要有一份
// 落在调用者范围内就够了。blob_refs 覆盖不了历史数据（正文里记着 blob hash 但
// 没有引用行），所以再从 exchange_bodies 反查一次。
func (t *Traffic) blobHosts(hash string) ([]string, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	rows, err := t.db.Query(`SELECT DISTINCT e.host FROM blob_refs b JOIN exchanges e ON e.id=b.exchange_id WHERE b.hash=?
UNION SELECT DISTINCT e.host FROM exchange_bodies b JOIN exchanges e ON e.id=b.id WHERE b.req_blob=? OR b.resp_blob=?`, hash, hash, hash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hosts := []string{}
	for rows.Next() {
		var host string
		if err := rows.Scan(&host); err != nil {
			return nil, err
		}
		hosts = append(hosts, host)
	}
	return hosts, rows.Err()
}

// callerTaskID 解析范围门的任务身份；门未实现 TaskScopeGate 时 fail-closed
// 返回 errTrafficScopeUnavailable，禁止退回仅 host 范围判定绕过 (task_id, blob_hash) 归属。
func (t *Traffic) callerTaskID(ctx context.Context) (int64, bool, error) {
	holder := t.scope.Load()
	if holder == nil || holder.gate == nil {
		return 0, false, errTrafficScopeUnavailable
	}
	tg, ok := holder.gate.(TaskScopeGate)
	if !ok {
		return 0, false, errTrafficScopeUnavailable
	}
	id, err := tg.TaskID(ctx)
	if err != nil {
		return 0, true, err
	}
	if id <= 0 {
		return 0, true, errTrafficScopeUnavailable
	}
	return id, true, nil
}

// blobOwnedByTask 判定 (task_id, blob_hash) 归属记录是否存在，且 task_id>0。
// 同内容不同任务的 blob 只有各自登记过的任务可读；未归属（task_id=0）一律拒绝。
func (t *Traffic) blobOwnedByTask(hash string, taskID int64) (bool, error) {
	if taskID <= 0 || !blobHashRe.MatchString(strings.ToLower(strings.TrimSpace(hash))) {
		return false, nil
	}
	var n int
	if err := t.db.QueryRow(`SELECT count(*) FROM blob_refs WHERE hash=? AND task_id=?`,
		strings.ToLower(strings.TrimSpace(hash)), taskID).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// Tools exposes traffic lookup to work agents so they query already-captured
// traffic instead of re-curling the same resource (token + dedup win).
func (t *Traffic) Tools() []actool.CoreTool {
	allow := func(context.Context, json.RawMessage, permission.Context) permission.Decision {
		return permission.Allowed()
	}
	ro := func(json.RawMessage) bool { return true }

	search := actool.Build(actool.Spec{
		Name:        "traffic_search",
		Description: TrafficSearchDescription,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"host":          map[string]any{"type": "string", "description": "按主机过滤（必填；如 '107.172.96.177'、'107.172.96.177:8082' 或 'http://107.172.96.177:8082/path'）"},
				"contains":      map[string]any{"type": "string", "description": "URL 子串过滤（可选，如 'api' / 'login'）"},
				"body_contains": map[string]any{"type": "string", "description": "正文全文搜索（可选，至少 3 个字符），匹配请求/响应的头与正文，如 'password' / 'root:x:0' / '内网测试'"},
				"limit":         map[string]any{"type": "integer", "description": "每页条数，默认 3，最大 10"},
				"page":          map[string]any{"type": "integer", "description": "页码，从 0 开始，默认 0（按 ts 倒序分页）"},
			},
			"required": []any{"host"},
		},
		ReadOnly:    ro,
		Permissions: allow,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				Host, Contains string
				BodyContains   string `json:"body_contains"`
				Limit          int
				Page           int
			}
			_ = json.Unmarshal(in, &a)
			if strings.TrimSpace(a.Host) == "" {
				return actool.Errorf("host 为必填参数：请指定裸主机、主机:端口或完整 URL，避免全库扫描。"), nil
			}
			// 范围门：流量是全局库，能读到哪些 host 就等于能读到那个 host 上抓到的
			// 全部凭据。范围外的 host 一律拒绝，且不解释该 host 是否存在。
			hostName, _, err := normalizeSearchHost(a.Host)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			allowed, err := t.hostInScope(ctx, hostName)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if !allowed {
				return actool.Errorf(fmt.Sprintf("host %q %s", hostName, errTrafficOutOfScope.Error())), nil
			}
			rows, err := t.query(a.Host, a.Contains, a.BodyContains, a.Page, a.Limit)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if len(rows) == 0 {
				return actool.Text("无匹配流量。"), nil
			}
			// 精简为最小索引：仅保留定位所需字段 + 响应码/长度，不带任何响应内容。
			type liteRow struct {
				ID      string `json:"id"`
				Method  string `json:"method"`
				URL     string `json:"url"`
				Status  int    `json:"status"`
				RespLen int    `json:"resp_len"`
			}
			lite := make([]liteRow, 0, len(rows))
			for _, r := range rows {
				lite = append(lite, liteRow{ID: r.ID, Method: r.Method, URL: r.URL, Status: r.Status, RespLen: r.RespLen})
			}
			b, _ := json.Marshal(lite)
			return actool.Text(string(b)), nil
		},
	})

	get := actool.Build(actool.Spec{
		Name:        "traffic_get",
		Description: "按 id 取一条已抓流量的请求/响应原文（过大会截断）。配合 traffic_search 用，避免重复 curl。",
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"id": map[string]any{"type": "string", "description": "traffic_search 返回的 id"}},
			"required":   []any{"id"},
		},
		ReadOnly:    ro,
		Permissions: allow,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct{ ID string }
			_ = json.Unmarshal(in, &a)
			// 范围门：先取这条流量属于哪个 host，再判它是否在本次调用的范围内。
			// 查不到行时同样只回「不在范围内」—— 不给存在性探测器留口子。
			host, err := t.exchangeHost(a.ID)
			if errors.Is(err, sql.ErrNoRows) {
				return actool.Errorf(errTrafficOutOfScope.Error()), nil
			}
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			allowed, err := t.hostInScope(ctx, host)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if !allowed {
				return actool.Errorf(errTrafficOutOfScope.Error()), nil
			}
			req, resp, err := t.Get(a.ID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			return actool.Text("=== REQUEST ===\n" + clip(req, 2500) + "\n\n=== RESPONSE ===\n" + clip(resp, 4000)), nil
		},
	})

	blob := actool.Build(actool.Spec{
		Name:        "traffic_blob",
		Description: "分段读取超大请求/响应体的原文。traffic_get 里显示为 '…[truncated] @blob sha256:<hash>' 的部分即存放于此，把该 hash 传进来即可取完整内容。单次最多返回 8KB，用 offset 继续往后读（返回结果会给出总长度）。适合翻阅备份文件、源码泄露、大 JSON 导出等超过内联阈值的响应。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"hash":   map[string]any{"type": "string", "description": "traffic_get 中 @blob sha256: 后面的 64 位十六进制值"},
				"offset": map[string]any{"type": "integer", "description": "起始字节偏移，默认 0"},
				"length": map[string]any{"type": "integer", "description": "本次读取字节数，默认且最大 8192"},
			},
			"required": []any{"hash"},
		},
		ReadOnly:    ro,
		Permissions: allow,
		Run: func(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
			var a struct {
				Hash   string
				Offset int64
				Length int64
			}
			_ = json.Unmarshal(in, &a)
			// 归属门（任务 1.1）：具备任务身份时先按 (task_id, blob_hash) 校验
			// 归属；同一份内容寻址文件可被多任务引用，但只有登记过归属的任务可读。
			// 拒绝文案与范围外统一，不提供 blob 存在性探测器。
			taskID, hasTask, err := t.callerTaskID(ctx)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if !hasTask {
				return actool.Errorf(errTrafficScopeUnavailable.Error()), nil
			}
			owned, err := t.blobOwnedByTask(a.Hash, taskID)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if !owned {
				return actool.Errorf(errTrafficOutOfScope.Error()), nil
			}
			// 范围门：blob 由内容寻址，落在范围内的引用即可读（字节完全相同）。
			blobHosts, err := t.blobHosts(a.Hash)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if len(blobHosts) == 0 {
				return actool.Errorf(errTrafficOutOfScope.Error()), nil
			}
			allowed, err := t.allowedHosts(ctx)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			readable := false
			for _, host := range blobHosts {
				if hostAllowed(allowed, host) {
					readable = true
					break
				}
			}
			if !readable {
				return actool.Errorf(errTrafficOutOfScope.Error()), nil
			}
			if a.Length <= 0 || a.Length > maxBlobRead {
				a.Length = maxBlobRead
			}
			data, total, err := t.BlobRange(a.Hash, a.Offset, a.Length)
			if err != nil {
				return actool.Errorf(err.Error()), nil
			}
			if len(data) == 0 {
				return actool.Text(fmt.Sprintf("偏移 %d 已超出内容长度（总长 %d 字节）。", a.Offset, total)), nil
			}
			head := fmt.Sprintf("[offset=%d 本次=%d 总长=%d]\n", a.Offset, len(data), total)
			if isBinaryBody("", data) {
				return actool.Text(head + "二进制内容，以十六进制展示前 512 字节：\n" + hex.EncodeToString(clipBytes(data, 512))), nil
			}
			return actool.Text(head + truncateUTF8(data, len(data))), nil
		},
	})

	return []actool.CoreTool{search, get, blob}
}

// SeedToolMetas returns the traffic tools built on a ZERO receiver, for seeding the
// tools catalog (metadata only — Name/Description/InputSchema). The handlers close
// over the nil receiver but are never invoked on this instance, so it is safe.
func SeedToolMetas() []actool.CoreTool { return (&Traffic{}).Tools() }

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + fmt.Sprintf("\n... [截断，共 %d 字节；完整在流量文件树] ...", len(s))
}

// ── REPRO-TOKEN-1 / RC-5：有界预览 ─────────────────────────────────────────
// 有界常量不按模型名区分：任何调用方/任何模型都走同一收敛上限。

const (
	// StepResponsePreviewMaxBytes 是单步 response 预览上限（字节），保留首段证明片段。
	StepResponsePreviewMaxBytes = 2000
	// TranscriptMaxBytes 是整份复现 transcript 的总预算（字节）。
	TranscriptMaxBytes = 22000
)

// BoundedPreview 把任意文本收敛到 ≤maxBytes 字节；超限时保留首段证明片段
// （HTTP 状态行与首段响应体），不保留尾段，并附确定性截断标记。
// 纯函数、零 IO、零 LLM。
func BoundedPreview(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 {
		return "", len(s) > 0
	}
	if len(s) <= maxBytes {
		return s, false
	}
	suffix := "…[截断，保留首段证明片段]…"
	if len(suffix) > maxBytes {
		suffix = "…"
	}
	if len(suffix) == maxBytes {
		return suffix, true
	}
	head := truncateUTF8([]byte(s), maxBytes-len(suffix))
	return head + suffix, true
}

// ── TF-5：只读候选 exchange 建议（P3 备选）─────────────────────────────────
// 借鉴 AntiFox ResolveSteps 的时间窗 / 顺序游标 / FTS 渐进收敛思想，但严格只读：
//   - 只返回 {exchange_id, reason, score} top-N（纯元数据，不含任何正文）；
//   - 得分不足或 top-2 落在歧义带内 → abstain（返回 nil，不猜测）；
//   - 仅执行 SELECT，严禁调用 evidence.Store.Bind，不进入 finding_gate，
//     绝不写 finding_traffic_bindings 或任何状态/证据态。

const (
	suggestMaxCandidates  = 200
	suggestDefaultLimit   = 5
	suggestMaxLimit       = 10
	suggestMinScore       = 60.0
	suggestAmbiguityGap   = 5.0
	suggestMaxReasonBytes = 160
	suggestMaxTerms       = 6
	suggestTermMaxRunes   = 64
)

// StepSuggestion 是一条只读候选建议；字段刻意限定为位置/理由/分值三项元数据。
type StepSuggestion struct {
	ExchangeID string  `json:"exchange_id"`
	Reason     string  `json:"reason"`
	Score      float64 `json:"score"`
}

var (
	suggestMethodRe = regexp.MustCompile(`^[A-Za-z]+$`)
	suggestVarSegRe = regexp.MustCompile(`^(?:\d+|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[A-Za-z0-9_-]{22,})$`)
)

type suggestTarget struct {
	Index  int // 1 基步骤号
	Method string
	Path   string
	Query  string
	Status int
	Terms  []string // FTS 渐进收敛关键词（≥3 runes）
}

func suggestNormalizePath(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for i, seg := range segs {
		if suggestVarSegRe.MatchString(seg) {
			segs[i] = "{var}"
		}
	}
	return strings.Join(segs, "/")
}

func suggestQuerySig(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := append([]string(nil), vals[k]...)
		sort.Strings(v)
		parts = append(parts, k+"="+strings.Join(v, ","))
	}
	return strings.Join(parts, "&")
}

func suggestTerms(path, query, expected, proves string) []string {
	seen := map[string]bool{}
	var terms []string
	add := func(s string) {
		if len(terms) >= suggestMaxTerms {
			return
		}
		s = strings.Trim(strings.ToLower(s), ":,;\"'<>[]{}()/=?!&|。，；：")
		n := utf8.RuneCountInString(s)
		if n < minTrigram || n > suggestTermMaxRunes || seen[s] || suggestVarSegRe.MatchString(s) {
			return
		}
		seen[s] = true
		terms = append(terms, s)
	}
	for _, seg := range strings.Split(path, "/") {
		add(seg)
	}
	if vals, err := url.ParseQuery(query); err == nil {
		keys := make([]string, 0, len(vals))
		for k := range vals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			add(k)
			for _, v := range vals[k] {
				add(v)
			}
		}
	}
	for _, s := range strings.Fields(expected + " " + proves) {
		add(s)
	}
	return terms
}

// suggestParseHTTPRequest 只认标准 HTTP 请求行（METHOD target HTTP/x.y）；
// curl/残缺行判非 HTTP，与 REPRO-VERIFY-1 口径一致，不猜测。
func suggestParseHTTPRequest(raw string) (method, path, query string, ok bool) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue // 与 parseReproHTTPRequest 一致：跳过前置空行
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.HasPrefix(strings.ToUpper(fields[2]), "HTTP/") {
			return "", "", "", false
		}
		m := strings.ToUpper(fields[0])
		if !suggestMethodRe.MatchString(m) || fields[1] == "" || strings.HasPrefix(fields[1], "*") {
			return "", "", "", false
		}
		target := fields[1]
		var u *url.URL
		var err error
		if strings.Contains(target, "://") {
			u, err = url.Parse(target)
		} else {
			u, err = url.ParseRequestURI(target)
		}
		if err == nil && u != nil && (u.Path != "" || u.RawQuery != "") {
			return m, u.Path, u.RawQuery, true
		}
		parts := strings.SplitN(strings.SplitN(target, "#", 2)[0], "?", 2)
		if strings.HasPrefix(parts[0], "/") {
			path = parts[0]
			if len(parts) == 2 {
				query = parts[1]
			}
			return m, path, query, true
		}
		return "", "", "", false
	}
	return "", "", "", false
}

// parseSuggestTargets 从结构化 reproduction 确定性提取可评分的 HTTP 步骤。
// 纯函数；缺省/非法/无 HTTP 步骤 → nil（abstain）。
func parseSuggestTargets(repro json.RawMessage) []suggestTarget {
	trimmed := bytes.TrimSpace(repro)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	var r db.Reproduction
	if err := json.Unmarshal(trimmed, &r); err != nil {
		return nil
	}
	out := make([]suggestTarget, 0, len(r.Steps))
	for i, step := range r.Steps {
		method, path, query, ok := suggestParseHTTPRequest(step.Request)
		if !ok {
			continue
		}
		t := suggestTarget{Index: i + 1, Method: method, Path: path, Query: query}
		// 预期状态码只是弱加分，绝不单独触发建议。
		for _, txt := range []string{step.Expected, step.Proves} {
			for _, f := range strings.Fields(txt) {
				clean := strings.Trim(f, ":,;()[]{}。")
				if len(clean) == 3 && clean[0] >= '1' && clean[0] <= '5' && clean[1] == 'x' && clean[2] == 'x' {
					t.Status = int(clean[0]-'0') * 100
				} else if n, err := strconv.Atoi(clean); err == nil && n >= 100 && n <= 599 {
					t.Status = n
				}
			}
		}
		t.Terms = suggestTerms(path, query, step.Expected, step.Proves)
		out = append(out, t)
	}
	return out
}

func suggestMetaTarget(m ExchangeMeta) (path, query string) {
	if u, err := url.Parse(m.URL); err == nil && (u.Path != "" || u.RawQuery != "") {
		return u.Path, u.RawQuery
	}
	return m.Path, ""
}

func suggestScore(st suggestTarget, m ExchangeMeta, ftsHit, cursorOK bool) (float64, string) {
	score := 0.0
	reasons := []string{}
	mp, mq := suggestMetaTarget(m)
	if strings.EqualFold(st.Method, m.Method) {
		score += 35
		reasons = append(reasons, "方法一致")
	}
	if st.Path != "" && mp != "" && suggestNormalizePath(st.Path) == suggestNormalizePath(mp) {
		score += 40
		reasons = append(reasons, "路径模式一致")
	} else if st.Path != "" && (strings.Contains(m.URLTemplate, st.Path) || strings.Contains(m.URL, st.Path)) {
		score += 15
		reasons = append(reasons, "URL 含路径片段")
	}
	if st.Query != "" && suggestQuerySig(st.Query) == suggestQuerySig(mq) {
		score += 15
		reasons = append(reasons, "query 一致")
	}
	if ftsHit {
		score += 10
		reasons = append(reasons, "正文关键词命中")
	}
	if cursorOK {
		score += 5
		reasons = append(reasons, "顺序游标一致")
	}
	if st.Status > 0 && st.Status == m.Status {
		score += 5
		reasons = append(reasons, "状态码与预期一致")
	}
	reason, _ := BoundedPreview(fmt.Sprintf("步骤 %d：%s", st.Index, strings.Join(reasons, "/")), suggestMaxReasonBytes)
	return score, reason
}

// selectStepSuggestions 是时间窗 + 顺序游标 + 渐进收敛后的纯评分/abstain 裁决。
// 纯函数：零 IO、零写、零模型调用。
func selectStepSuggestions(targets []suggestTarget, metas []ExchangeMeta, fts map[int]map[string]bool, limit int) []StepSuggestion {
	if len(targets) == 0 || len(metas) == 0 || limit <= 0 {
		return nil
	}
	if limit > suggestMaxLimit {
		limit = suggestMaxLimit
	}
	sorted := append([]ExchangeMeta(nil), metas...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].TS != sorted[j].TS {
			return sorted[i].TS < sorted[j].TS
		}
		return sorted[i].ID < sorted[j].ID
	})
	minTS, maxTS := sorted[0].TS, sorted[len(sorted)-1].TS
	byID := make(map[string]ExchangeMeta, len(sorted))
	for _, m := range sorted {
		byID[m.ID] = m
	}

	type cand struct {
		id, reason string
		score      float64
	}
	var cursor int64 // 顺序游标：上一被接受步骤的时间戳（单调不回退）
	best := map[string]StepSuggestion{}
	for i, st := range targets {
		// 时间窗随步骤序号渐进推进，保证步骤与捕获时序同向收敛。
		windowEnd := maxTS
		if maxTS > minTS {
			windowEnd = minTS + (maxTS-minTS)*int64(i+2)/int64(len(targets)+1)
		}
		var cands []cand
		for _, m := range sorted {
			if m.TS < cursor || m.TS > windowEnd {
				continue
			}
			s, reason := suggestScore(st, m, fts[i][m.ID], cursor > 0)
			if s >= suggestMinScore {
				cands = append(cands, cand{m.ID, reason, s})
			}
		}
		if len(cands) == 0 {
			continue // 本步 abstain，游标不动
		}
		sort.Slice(cands, func(a, b int) bool {
			if cands[a].score != cands[b].score {
				return cands[a].score > cands[b].score
			}
			return cands[a].id < cands[b].id
		})
		if len(cands) > 1 && cands[0].score-cands[1].score <= suggestAmbiguityGap {
			continue // 歧义 abstain：不输出、不推进游标
		}
		winner := cands[0]
		cursor = byID[winner.id].TS
		if prev, ok := best[winner.id]; !ok || winner.score > prev.Score {
			best[winner.id] = StepSuggestion{ExchangeID: winner.id, Reason: winner.reason, Score: winner.score}
		}
	}
	if len(best) == 0 {
		return nil
	}
	out := make([]StepSuggestion, 0, len(best))
	for _, s := range best {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].ExchangeID < out[j].ExchangeID
	})
	// 最终 top-2 落在歧义带内时整体 abstain：宁可不建议，也不猜测绑定。
	if len(out) > 1 && out[0].Score-out[1].Score <= suggestAmbiguityGap {
		return nil
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// ftsHitsForTerm 只查 contentless FTS5 索引的 rowid 与 exchanges.id，不读正文。
// 查询/扫描失败向上传播，绝不静默当作「零命中」。
func (t *Traffic) ftsHitsForTerm(ids []string, term string) (map[string]bool, error) {
	if t == nil || t.db == nil || len(ids) == 0 {
		return nil, nil
	}
	cond, arg, ok := t.ftsFilter(term)
	if !ok {
		return nil, nil
	}
	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	args = append(args, arg)
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	rows, err := t.db.Query(`SELECT e.id FROM ex_fts JOIN exchanges e ON e.rowid=ex_fts.rowid WHERE `+cond+` AND e.id IN (`+strings.Join(ph, ",")+`)`, args...)
	if err != nil {
		log.Printf("[traffic] FTS 候选查询失败（term=%q）：%v", term, err)
		return nil, fmt.Errorf("FTS 候选查询失败: %w", err)
	}
	defer rows.Close()
	hits := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("FTS 候选扫描失败: %w", err)
		}
		hits[id] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("FTS 候选迭代失败: %w", err)
	}
	return hits, nil
}

// progressiveFTSHits 对每个结构化步骤按「路径段 → 参数 → 说明词」的顺序渐进缩小
// 候选集：命中即交集收窄，未命中则跳到下一个词，绝不把未命中当作证据。
func (t *Traffic) progressiveFTSHits(ids []string, targets []suggestTarget) (map[int]map[string]bool, error) {
	out := map[int]map[string]bool{}
	if t == nil || !t.fts {
		return out, nil
	}
	for i, st := range targets {
		shortlist := ids
		for _, term := range st.Terms {
			if len(shortlist) <= 1 {
				break
			}
			hits, err := t.ftsHitsForTerm(shortlist, term)
			if err != nil {
				return nil, err
			}
			if len(hits) == 0 {
				continue
			}
			next := make([]string, 0, len(hits))
			for _, id := range shortlist {
				if hits[id] {
					if out[i] == nil {
						out[i] = map[string]bool{}
					}
					out[i][id] = true
					next = append(next, id)
				}
			}
			shortlist = next
		}
	}
	return out, nil
}

// SuggestSteps 返回结构化 reproduction 对应的只读候选 exchange（top-N）。
// 输入 ids 为已通过范围门筛选的候选 exchange ID；返回项只有元数据，不含正文。
// 缺省/非法 reproduction 或空候选一律 abstain；无任何写路径。
func (t *Traffic) SuggestSteps(ids []string, repro json.RawMessage, limit int) ([]StepSuggestion, error) {
	targets := parseSuggestTargets(repro)
	if len(targets) == 0 || len(ids) == 0 {
		return nil, nil
	}
	if t == nil || t.db == nil {
		return nil, nil
	}
	if limit <= 0 {
		limit = suggestDefaultLimit
	}
	if limit > suggestMaxLimit {
		limit = suggestMaxLimit
	}
	seen := make(map[string]bool, len(ids))
	clean := make([]string, 0, min(len(ids), suggestMaxCandidates))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		clean = append(clean, id)
		if len(clean) >= suggestMaxCandidates {
			break
		}
	}
	metas, err := t.MetaByIDs(clean) // 只读索引元数据
	if err != nil {
		return nil, err
	}
	fts, err := t.progressiveFTSHits(clean, targets) // 只读 FTS 索引
	if err != nil {
		return nil, err
	}
	return selectStepSuggestions(targets, metas, fts, limit), nil
}
