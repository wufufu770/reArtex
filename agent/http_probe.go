package agent

// G-09 http_probe 批量存活检测——把「逐个资产逐次调用」的存活探测合并为一次
// 批量工具调用：单调用内循环 N 个目标、一次返回结构化存活表；单个目标失败
// （超时/拒绝/范围外）只记进该项的 error，不使整批失败。
//
// 出网治理（卡面：仍受 traffic/egress.go 同源管控 + A-01 任务身份绑定）：
//   ① 任务身份：RunInfoFrom(ctx).TaskID<=0 → 整个调用直接拒绝（不是逐项放行）；
//   ② 任务范围：允许集来自平台唯一的范围判定入口 db.DB.TrafficScopeHosts（与
//      traffic/egress.go 的 DBEgressScope 同源同口径），判定失败 fail-closed 拒绝
//      整批——「判不出范围」绝不等于「全放行」；
//   ③ 拨号守卫：netguard.AgentEgress.Transport（IP 段/环回字面规则 + 解析一次按
//      IP 建连——DNS 重绑定挡在拨号期）+ 不跨主机重定向（凭据不跟跳转外泄）。
//      与 server/customtool.go 直连模式同一套接线；
//   ④ 每目标 5s 超时 + 批内有界并发（8）——50 目标最坏 5s 级完成，不会把一次
//      工具调用拖成分钟级；
//   ⑤ 批量上限 50/批，超出在同一调用内自动分批循环（仍一次返回全量结果）；
//      单次调用另有总目标数 ≤200 与总时长 ≤60s 的硬顶，超限即终止并明确报错。
//
// 结果不进 G-05 确定性缓存：存活是实时状态，不是确定性结果——本工具不在
// G-05 白名单里，天然不进缓存，无需额外开关。

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/netguard"
)

// probeBatchLimit 是单次批量上限（卡面：默认 50 个目标/次，超限分批）。
const probeBatchLimit = 50

// probeMaxTargets 是单次工具调用的总目标数上限：超限自动分批若无上限，
// 一次调用可无限循环耗尽出网配额与工具预算，故硬性终止并返回明确错误。
const probeMaxTargets = 200

// probeMaxTotalDuration 是单次工具调用的总时长上限（含分批累计）：
// 单目标 5s 超时只约束每一项，这里约束整次调用的墙钟上限。
const probeMaxTotalDuration = 60 * time.Second

// probeTargetTimeout 是单目标探测超时（与整批并发解耦：慢目标只拖自己那项）。
const probeTargetTimeout = 5 * time.Second

// probeConcurrency 是批内有界并发数——50 目标 × 5s 串行最坏 250s 会把一次工具
// 调用拖死；8 并发下最坏约 35s，仍远低于工具调用的常规预算。
const probeConcurrency = 8

// probeTarget 是单个探测目标（入参）。
type probeTarget struct {
	URL     string `json:"url"`
	AssetID int64  `json:"asset_id,omitempty"`
}

// probeResult 是单个目标的逐项结果（出参）：失败/超时/范围外都记进 error，
// 不影响同批其余项。
type probeResult struct {
	AssetID   int64  `json:"asset_id,omitempty"`
	URL       string `json:"url"`
	Host      string `json:"host,omitempty"`
	Alive     bool   `json:"alive"`
	Status    int    `json:"status,omitempty"`
	LatencyMS int64  `json:"latency_ms"`
	Error     string `json:"error,omitempty"`
}

// probeTransportBase 是批量探测的底层传输。变量是给测试留的替换点：httptest
// 走环回，而 AgentEgress 的环回闸会把测试目标拦死——测试换成直连传输，范围
// 校验（工具代码里的显式判定）不受影响，生产语义不变。
var probeTransportBase = func() *http.Transport {
	return &http.Transport{
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true}, // 存活探测不验证书链：自签/过期证书的服务也是「存活」
		DisableKeepAlives: true,                                  // 一次性探测，不复用连接
	}
}

// newProbeClient 组装单次批量调用的 HTTP client：拨号守卫（字面段规则 + 解析
// 一次按 IP 建连）+ 不跨主机重定向（与 server/customtool.go 直连模式同一套接
// 线）。AllowHostFunc 挂上任务范围钩子（供 netguard.CheckHost 显式判定路径用）
// ——注意拨号路径本身只跑字面段规则，任务范围的权威判定在 runHTTPProbe/probeOne
// 的逐项预检里（fail-closed，范围外不花拨号代价）。
func newProbeClient(scopeHosts []string, timeout time.Duration) *http.Client {
	policy := netguard.AgentEgress
	policy.Name = "http_probe 出网"
	policy.AllowHostFunc = func(_ context.Context, host string) error {
		if !probeHostAllowed(scopeHosts, host) {
			return fmt.Errorf("目标 %q 不在本任务范围内", host)
		}
		return nil
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     policy.Transport(probeTransportBase()),
		CheckRedirect: policy.CheckRedirect,
	}
}

// probeHostAllowed 与 traffic.hostAllowed 同口径（去空格、大小写不敏感的精确
// 匹配）——traffic 包的那份不导出，判定源同为 db.DB.TrafficScopeHosts，这里按
// 同一语义重写，不另起一套模糊匹配（前缀/子串匹配会把 evil-example.com 放进
// example.com 的范围里）。
func probeHostAllowed(hosts []string, host string) bool {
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

// httpProbeTool 组装 http_probe 工具（worker 工具面，G-09 起注册）。
func (t *ToolSet) httpProbeTool() actool.CoreTool {
	schema := obj(map[string]any{
		"targets": map[string]any{
			"type":        "array",
			"description": "目标列表，每项 {url, asset_id?}；每批 50 个，自动分批；单次调用总目标 ≤200 且总时长 ≤60s，超限直接报错终止",
			"items": obj(map[string]any{
				"url":      str("完整 URL（含 scheme，如 https://api.example.com/v1/health）"),
				"asset_id": idp("可选：对应资产 id，结果逐项带回便于对账"),
			}, "url"),
		},
	}, "targets")
	return t.writeExpTool("http_probe",
		"(批量存活检测)一次调用探测多个 URL 是否存活：逐项返回 alive/status/latency_ms/error；单项目标失败（超时/拒绝/不在任务范围内）只记进该项，不影响其余项。每批 50 个自动分批；单次调用总目标不超过 200 个、总时长不超过 60 秒，超限即终止并报错。目标主机必须在当前任务范围内，未带任务身份直接拒绝。",
		schema, t.runHTTPProbe)
}

// runHTTPProbe 是 http_probe 的执行体：先判身份与范围（fail-closed），再批内
// 有界并发逐项探测。
func (t *ToolSet) runHTTPProbe(ctx context.Context, in json.RawMessage) (actool.Result, error) {
	// ① 任务身份（A-01：未带任务身份的出网直接拒绝）。
	ri := RunInfoFrom(ctx)
	if ri.TaskID <= 0 {
		return actool.Errorf("http_probe 需要任务身份：当前调用未绑定任务（A-01 fail-closed，无身份不出网）"), nil
	}
	// ② 任务范围（平台唯一判定入口，判定失败整批拒绝）。
	pg := t.ts.DB()
	if pg == nil {
		return actool.Errorf("http_probe 取不到平台库：无法判定任务范围（fail-closed 拒绝）"), nil
	}
	hosts, err := pg.TrafficScopeHosts(ri.TaskID)
	if err != nil {
		return actool.Errorf("http_probe 任务范围判定失败（fail-closed 拒绝）: " + err.Error()), nil
	}
	// ③ 参数解析。
	var body struct {
		Targets []probeTarget `json:"targets"`
	}
	if err := json.Unmarshal(in, &body); err != nil {
		return actool.Errorf("参数解析失败: " + err.Error()), nil
	}
	if len(body.Targets) == 0 {
		return actool.Errorf("targets 为空：至少给一个目标"), nil
	}
	if len(body.Targets) > probeMaxTargets {
		return actool.Errorf(fmt.Sprintf("http_probe 目标总数 %d 超过单次上限 %d：请分批调用", len(body.Targets), probeMaxTargets)), nil
	}
	// 总时长硬顶：覆盖全部分批的墙钟耗时，超时即终止，不返回半截结果。
	runCtx, cancel := context.WithTimeout(ctx, probeMaxTotalDuration)
	defer cancel()
	client := newProbeClient(hosts, probeTargetTimeout)
	results := make([]probeResult, len(body.Targets))
	// ④ 超限自动分批：同一调用内按 50/批循环——一次工具调用、一次结构化返回。
	batches := 0
	for start := 0; start < len(body.Targets); start += probeBatchLimit {
		if err := runCtx.Err(); err != nil {
			return actool.Errorf(fmt.Sprintf("http_probe 超过单次总时长上限 %s，已终止（共 %d 个目标，未完成全部）: %v", probeMaxTotalDuration, len(body.Targets), err)), nil
		}
		end := start + probeBatchLimit
		if end > len(body.Targets) {
			end = len(body.Targets)
		}
		batch := body.Targets[start:end]
		batches++
		// 批内有界并发（信号量 8）：逐项独立，一项慢/失败不拖不炸其余项。
		sem := make(chan struct{}, probeConcurrency)
		done := make(chan struct{}, len(batch))
		for i, tg := range batch {
			sem <- struct{}{}
			go func(idx int, target probeTarget) {
				defer func() { <-sem; done <- struct{}{} }()
				results[start+idx] = probeOne(runCtx, client, hosts, target)
			}(i, tg)
		}
		for range batch {
			<-done
		}
	}
	if err := runCtx.Err(); err != nil {
		return actool.Errorf(fmt.Sprintf("http_probe 超过单次总时长上限 %s，已终止（共 %d 个目标，未完成全部）: %v", probeMaxTotalDuration, len(body.Targets), err)), nil
	}
	out, _ := json.Marshal(map[string]any{
		"total":   len(results),
		"batches": batches,
		"results": results,
	})
	return actool.Text(string(out)), nil
}

// probeOne 探测单个目标：任何 HTTP 响应（含 4xx/5xx）都算存活——存活检测回答
// 「端口通了、有服务在答」，不是可用性检测；网络层失败（超时/拒绝/范围拦截/
// 重定向被拒）记进该项 error，不 alive。
func probeOne(ctx context.Context, client *http.Client, scopeHosts []string, tg probeTarget) probeResult {
	res := probeResult{AssetID: tg.AssetID, URL: strings.TrimSpace(tg.URL)}
	u, err := url.Parse(res.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		res.Error = "URL 无效（需 http/https 且带主机名）"
		return res
	}
	res.Host = u.Hostname()
	// 任务范围逐项预检（拨号前的权威判定）：netguard.Transport 的拨号守卫只管
	// 字面段规则（黑面/环回/私网），AllowHostFunc 不在拨号路径上——范围校验必须
	// 在这里显式做，范围外目标立即拒绝，不花一次拨号超时的代价。
	if !probeHostAllowed(scopeHosts, res.Host) {
		res.Error = fmt.Sprintf("目标 %q 不在本任务范围内", res.Host)
		return res
	}
	// 每目标独立 5s 预算（client.Timeout 与 ctx 双保险）。
	tctx, cancel := context.WithTimeout(ctx, probeTargetTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(tctx, http.MethodGet, u.String(), nil)
	if err != nil {
		res.Error = "请求构造失败: " + err.Error()
		return res
	}
	req.Header.Set("User-Agent", "artex-probe/1.0")
	start := time.Now()
	resp, err := client.Do(req)
	res.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10)) // 只取响应头判活，正文丢弃（不喂模型、不落盘）
	res.Status = resp.StatusCode
	res.Alive = true
	return res
}
