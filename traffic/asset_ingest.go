package traffic

// 任务 2.2：Allowlist / 非静态资源 0 Token 过滤与结构化提取入图。
//
// 纪律：
//   - 本路径是纯 Go（URL/query/form/JSON 结构解析），绝不调 LLM 分类；
//   - 静态资源（js/css/图片/字体/埋点）只跳过「入图」，不跳过证据录制与 blob 引用；
//   - host 允许集只来自平台唯一 allowlist 源（db.DB.TrafficScopeHosts，经
//     EgressScope / scopeChannel 注入），不在这里另写范围 SQL；
//   - 资产去重靠 assets 表 (url, method) 唯一索引，锚定靠 exploration_anchors 幂等。

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"github.com/Autumn-27/artex/db"
	mproxy "github.com/lqqyt2423/go-mitmproxy/proxy"
)

// staticAssetExts 与 third_party/norma/tool/webfetch.go 的拒抓清单同口径
// （26 个扩展名）；这里语义不同：命中只表示「不建资产」，证据照录。
var staticAssetExts = map[string]bool{
	".js": true, ".mjs": true, ".cjs": true, ".css": true, ".map": true,
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".svg": true,
	".webp": true, ".avif": true, ".ico": true, ".bmp": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".wasm": true, ".mp4": true, ".webm": true, ".mp3": true, ".wav": true, ".ogg": true,
}

// trackingAssetSegments 是常见埋点/遥测落地路径末段；同样是「录证据不建资产」。
var trackingAssetSegments = map[string]bool{
	"beacon": true, "collect": true, "analytics": true, "pixel": true,
	"track": true, "tracking": true, "telemetry": true,
}

// StaticAssetExt 返回静态资源扩展名（含点），否则 ""。忽略 query/fragment，
// 只看路径末段，所以 "/app.js?v=3" 仍被识别。
func StaticAssetExt(rawURL string) string {
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		path = u.Path
	}
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		path = path[i+1:]
	}
	dot := strings.LastIndexByte(path, '.')
	if dot < 0 {
		return ""
	}
	if ext := strings.ToLower(path[dot:]); staticAssetExts[ext] {
		return ext
	}
	return ""
}

// isTrackingAsset 判断是否为埋点/遥测请求（只看 path 末段，忽略 query/fragment）。
func isTrackingAsset(rawURL string) bool {
	path := rawURL
	if u, err := url.Parse(rawURL); err == nil {
		path = u.Path
	}
	if i := strings.LastIndexByte(path, '/'); i >= 0 {
		path = path[i+1:]
	}
	path = strings.ToLower(strings.TrimSuffix(path, "/"))
	return trackingAssetSegments[path]
}

// ExtractedAsset 是一次流量结构化提取的产物（纯 Go，0 Token）。
type ExtractedAsset struct {
	URL    string
	Method string
	Host   string
	Params []map[string]any
}

// ExchangeAsset 是交给入图器的完整归属与提取结果。
type ExchangeAsset struct {
	ExchangeID  string
	TaskID      int64
	IntentID    int64
	URL         string
	Method      string
	Params      []map[string]any
	Status      int
	ContentType string
}

// ExchangeAssetIngestor 把过滤命中的流量写入资产图并锚定探索图。
// 返回 (assetID, resolvedIntentID, error)；resolvedIntentID 是经归属校验/回填后的
// 意图节点 id，供 exchanges.intent_id 回写。
type ExchangeAssetIngestor interface {
	IngestExchangeAsset(ctx context.Context, ex ExchangeAsset) (int64, int64, error)
}

// DBAssetIngestor 是平台接线用的实现：资产去重与探索图锚定都走 db.DB 的既有入口。
type DBAssetIngestor struct{ PG *db.DB }

func (g DBAssetIngestor) IngestExchangeAsset(ctx context.Context, ex ExchangeAsset) (int64, int64, error) {
	if g.PG == nil {
		return 0, 0, nil
	}
	return g.PG.RecordTrafficEndpoint(ctx, db.TrafficEndpointReq{
		TaskID:   ex.TaskID,
		IntentID: ex.IntentID,
		URL:      ex.URL,
		Method:   ex.Method,
		Params:   ex.Params,
	})
}

type exchangeAssetIngestorHolder struct{ ing ExchangeAssetIngestor }
type exchangeAttributorHolder struct {
	fn func(context.Context) (int64, int64)
}

// SetExchangeAssetIngestor 注入流量入图器。未注入时录制行为完全不变。
func (t *Traffic) SetExchangeAssetIngestor(ing ExchangeAssetIngestor) {
	if ing == nil {
		t.assetIngestor.Store(nil)
		return
	}
	t.assetIngestor.Store(&exchangeAssetIngestorHolder{ing: ing})
}

// SetExchangeAttributor 注入「无任务令牌的通道流量」的活动归属解析器。
// 它只用于交换记录回填与资产入图，不参与 egressGate 授权判定。
func (t *Traffic) SetExchangeAttributor(fn func(context.Context) (int64, int64)) {
	if fn == nil {
		t.exchangeAttributor.Store(nil)
		return
	}
	t.exchangeAttributor.Store(&exchangeAttributorHolder{fn: fn})
}

const (
	maxExtractBody   = 64 * 1024
	maxExtractParams = 64
)

// ExtractAssetEndpoint 纯 Go 从请求结构提取 endpoint 与参数。
// ok=false 表示不入图（静态资源/埋点/非法 URL），reason 是机器码供日志排查。
func ExtractAssetEndpoint(rawURL, method string, reqHeader http.Header, reqBody []byte) (ExtractedAsset, bool, string) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ExtractedAsset{}, false, "invalid_url"
	}
	if ext := StaticAssetExt(rawURL); ext != "" {
		return ExtractedAsset{}, false, "static_asset"
	}
	if isTrackingAsset(rawURL) {
		return ExtractedAsset{}, false, "tracking_asset"
	}
	if method == "" {
		method = http.MethodGet
	}
	tmpl := db.TemplatePath(u.EscapedPath())
	// 丢弃 userinfo / query / fragment，只保留 scheme + host + 模板路径。
	endpointURL := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host) + tmpl
	params := extractParams(u, reqHeader, reqBody)
	return ExtractedAsset{
		URL: endpointURL, Method: strings.ToUpper(method),
		Host: strings.ToLower(u.Hostname()), Params: params,
	}, true, ""
}

func extractParams(u *url.URL, reqHeader http.Header, reqBody []byte) []map[string]any {
	seen := map[string]bool{}
	out := make([]map[string]any, 0, 8)
	add := func(location, name string) {
		if name == "" || len(out) >= maxExtractParams {
			return
		}
		key := location + "\x00" + name
		if seen[key] {
			return
		}
		seen[key] = true
		// 只提取参数名与位置，不把参数值写进全局资产图，避免把 token/凭据带进资产库。
		out = append(out, map[string]any{"location": location, "name": name})
	}
	// query：url.ParseQuery（与 traffic/traffic.go 其余解析点同口径）。
	if u.RawQuery != "" {
		if q, err := url.ParseQuery(u.RawQuery); err == nil {
			keys := make([]string, 0, len(q))
			for k := range q {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				add("query", k)
			}
		}
	}
	// path：TemplatePath 折叠出来的高基数段名作为路径参数。
	segs := strings.Split(u.EscapedPath(), "/")
	tmplSegs := strings.Split(db.TemplatePath(u.EscapedPath()), "/")
	for i := range segs {
		if i < len(tmplSegs) && strings.HasPrefix(tmplSegs[i], "{") && strings.HasSuffix(tmplSegs[i], "}") {
			add("path", tmplSegs[i])
		}
	}
	// body：仅纯 Go 解析小体积表单与 JSON 对象顶层键；不猜测、不调用模型。
	if len(reqBody) > 0 && len(reqBody) <= maxExtractBody {
		ct := strings.ToLower(reqHeader.Get("Content-Type"))
		switch {
		case strings.Contains(ct, "application/x-www-form-urlencoded"):
			if form, err := url.ParseQuery(string(reqBody)); err == nil {
				keys := make([]string, 0, len(form))
				for k := range form {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					add("body", k)
				}
			}
		case strings.Contains(ct, "application/json"):
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(reqBody, &obj); err == nil {
				keys := make([]string, 0, len(obj))
				for k := range obj {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					add("body", k)
				}
			}
		}
	}
	return out
}

// ingestExchangeAsset 在证据落库之后执行：allowlist + 非静态过滤 → 提取 → 入图/锚定。
// 任何一步失败只记日志，绝不影响证据录制本身。
//
// P2-51 口径确认：仅在 f.Response != nil（收到响应或 tunnel 建立）时入图；
// 连接失败与未建立响应的 CONNECT 隧道只保留录制与流量记录，不作为「已发现资产」
// 入图，避免把不可达/被拒目的地污染资产拓扑。
func (t *Traffic) ingestExchangeAsset(f *mproxy.Flow, id string, meta exchangeMeta) {
	h := t.assetIngestor.Load()
	if h == nil || f == nil || f.Request == nil || f.Request.URL == nil || f.Response == nil {
		return
	}
	rawURL := f.Request.URL.String()
	asset, ok, reason := ExtractAssetEndpoint(rawURL, f.Request.Method, f.Request.Header, f.Request.Body)
	if !ok {
		if reason != "static_asset" && reason != "tracking_asset" && reason != "invalid_url" {
			log.Printf("[traffic] 入图提取跳过 %s: %s", rawURL, reason)
		}
		return
	}
	// allowlist 现查平台唯一源：带任务令牌查该任务的 TrafficScopeHosts；
	// 平台通道流量查 scopeChannel 的项目范围并集。查不到/判定失败一律不入图。
	var hosts []string
	if meta.TaskID > 0 {
		scope := t.egressScope()
		if scope == nil {
			return
		}
		var err error
		hosts, err = scope.EgressHosts(context.Background(), meta.TaskID)
		if err != nil {
			return
		}
	} else if ch := t.scopeChannel.Load(); ch != nil {
		var err error
		hosts, err = ch.hosts()
		if err != nil {
			return
		}
	}
	if !hostInScope(asset.Host, hosts) {
		return
	}

	taskID, intentID := meta.TaskID, meta.IntentID
	if taskID <= 0 {
		if attr := t.exchangeAttributor.Load(); attr != nil {
			taskID, intentID = attr.fn(context.Background())
		}
	}
	if taskID <= 0 {
		return // 没有任务上下文就不能写全局资产图（fail-closed）
	}
	_, resolvedIntent, err := h.ing.IngestExchangeAsset(context.Background(), ExchangeAsset{
		ExchangeID: id, TaskID: taskID, IntentID: intentID,
		URL: asset.URL, Method: asset.Method, Params: asset.Params,
		Status: f.Response.StatusCode, ContentType: f.Response.Header.Get("Content-Type"),
	})
	if err != nil {
		log.Printf("[traffic] 入图 %s 失败: %v", asset.URL, err)
		return
	}
	if resolvedIntent > 0 && meta.IntentID == 0 {
		// 活动轨迹回填的 intent_id 同步落回 exchanges（只填空，不覆盖已验签身份）。
		if _, err := t.db.Exec(`UPDATE exchanges SET intent_id=? WHERE id=? AND intent_id=0`, resolvedIntent, id); err != nil {
			log.Printf("[traffic] 回填 exchanges.intent_id 失败: %v", err)
		}
	}
}

func hostInScope(host string, allowed []string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	for _, h := range allowed {
		if strings.ToLower(strings.TrimSpace(hostOnly(h))) == host {
			return true
		}
	}
	return false
}
