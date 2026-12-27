package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	htmlparse "golang.org/x/net/html"
)

// E-02（0.15.171）程序化验证 oracle：对 RCE / XSS / SSRF 三类提供不依赖 LLM
// 判断的确定性验证——唯一 token 探针 + 机械断言（回显/计时/反射上下文/内容特征）
// 给出 pass / fail / unsupported。与 LLM 复测（retester）互补：前者覆盖广、这里结论硬。
//
// 命名纪律：db.ValidateFinding 已被 finding 验证态占用，本文件入口叫 RunFindingOracle。
// 纪律：探针全部走调用方注入的受守卫 HTTP 客户端（server 侧 retestBaselineClient
// 同款任务身份），oracle 绝不自建直连客户端——nil Client 直接报错（fail-closed）。
// 断言只认本次验证唯一 token 的回显/反射/特征，杜绝「固定输入有效」的假阳性。

// OracleVerdict 只有三种：pass / fail / unsupported（不支持该类别 = 不判通过，
// 交给 retester 人工/LLM 复测——fail-closed）。
type OracleVerdict string

const (
	OraclePass        OracleVerdict = "pass"
	OracleFail        OracleVerdict = "fail"
	OracleUnsupported OracleVerdict = "unsupported"
)

// OracleProbe 是单次确定性探针的输入。TargetURL/Param 来自 finding 的已验证证据
// 与任务范围，不由 LLM 现场编造（防探针打到范围外目标；E-06 写回守卫与 egress
// 守卫同样约束目标）。Client 必填：带任务身份的受守卫客户端。
type OracleProbe struct {
	FindingID int64
	Kind      string // "rce" | "xss" | "ssrf"，由 vulnclass/cwe_id 映射表得出
	TargetURL string
	Param     string
	Token     string // 本次验证唯一 token，空则自动生成
	Client    *http.Client
	Timeout   time.Duration
	// SleepSeconds 计时探针的 sleep 秒数（默认 3；单测可调小——断言阈值按比例缩放）。
	SleepSeconds int
	// OOBBase 可选 OOB 回调接收端域名（如 oob.example.com）：配置后 SSRF 探针额外
	// 尝试 {token}.{OOBBase} 子域形态。本仓无 OOB 接收端服务时留空——留空则只跑
	// 内容特征断言，绝不虚判 pass（卡面「接收端形态需核实」的裁决：无服务不虚构）。
	OOBBase string
	// Headers 可选附加请求头（E-07 对抗性探针的客户端指纹变体用：换 UA 等）。
	// 只改应用层指纹，绝不替换 transport Client——受守卫客户端是策略边界，
	// 换客户端库等于绕过 egress/ActionGate 纪律（E-07 差异留档）。
	Headers map[string]string
	// SortQueryDesc 变体标记（E-07 参数序变体）：探针注入后查询串按字母序**降序**
	// 重建（默认 url.Values.Encode 恒为升序）——靠「固定参数序才成立」的假漏洞
	// 在逆序下现形。
	SortQueryDesc bool
}

// OracleResult 是机械断言的结论。
type OracleResult struct {
	Verdict          OracleVerdict
	Assertion        string // 命中/未命中的断言名：rce_echo_token / rce_timing / xss_reflect_context / csp_blocks / ssrf_content_feature / baseline_effect_pre_existed / oob_callback
	Detail           string
	Token            string // 本次验证实际使用的唯一 token（探针未预置时由 oracle 生成回填——调用方落台账要用它）
	EvidenceMarker   string // 通过时为 "validate:<token>:pass"，失败为空
	EffectPreExisted bool   // baseline 已存在同类效果（不判 pass 的机械标注，与 FindingRetest 同口径）
	ElapsedMs        int64
}

// newOracleToken 生成 16 字节 crypto/rand hex token（与 E-07 对抗性自检共用生成器）。
func newOracleToken() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// OracleEvidenceMarker 是通过时要落证据链的标记（token 与库内 finding_oracle_runs
// 一致；标记不含任何目标敏感信息）。
func OracleEvidenceMarker(token string) string { return fmt.Sprintf("validate:%s:pass", token) }

// OracleKindForClass 把 vulnclass/cwe 映射到 oracle 探针类别；映射表外的类别返回
// 空串（调用方按 unsupported 处理——fail-closed：不支持=不判通过）。
func OracleKindForClass(vulnclass, name string) string {
	both := strings.ToLower(vulnclass + " " + name)
	switch {
	case strings.Contains(both, "rce"), strings.Contains(both, "命令执行"), strings.Contains(both, "command injection"), strings.Contains(both, "代码执行"):
		return "rce"
	case strings.Contains(both, "xss"), strings.Contains(both, "跨站脚本"), strings.Contains(both, "script injection"):
		return "xss"
	case strings.Contains(both, "ssrf"), strings.Contains(both, "请求伪造"), strings.Contains(both, "server-side request"):
		return "ssrf"
	}
	return ""
}

// RunFindingOracle 按 Kind 分发确定性探针；所有断言都是机械比较，不调 LLM。
func RunFindingOracle(ctx context.Context, p OracleProbe) (OracleResult, error) {
	if p.Client == nil {
		return OracleResult{}, fmt.Errorf("oracle 需要调用方注入受守卫的 HTTP 客户端（带任务身份），禁止自建直连")
	}
	if p.TargetURL == "" || p.Param == "" {
		return OracleResult{}, fmt.Errorf("oracle 需要 TargetURL 与 Param（来自 finding 的已验证证据）")
	}
	if p.Token == "" {
		tok, err := newOracleToken()
		if err != nil {
			return OracleResult{}, err
		}
		p.Token = tok
	}
	if p.Timeout <= 0 {
		p.Timeout = 10 * time.Second
	}
	if p.SleepSeconds <= 0 {
		p.SleepSeconds = 3
	}
	ctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	var res OracleResult
	var err error
	switch p.Kind {
	case "rce":
		res, err = probeRCE(ctx, p)
	case "xss":
		res, err = probeXSS(ctx, p)
	case "ssrf":
		res, err = probeSSRF(ctx, p)
	default:
		return OracleResult{Verdict: OracleUnsupported, Token: p.Token, Detail: "该类别无确定性探针（fail-closed：不判通过，交 retester）"}, nil
	}
	res.Token = p.Token // 回填实际使用的 token（台账与证据标记的数据源）
	return res, err
}

// probeHTTPResponse 是单次探针的原始响应（含响应头：XSS 必须校验 CSP 与内容类型）。
type probeHTTPResponse struct {
	Body    string
	Headers http.Header
	Elapsed time.Duration
	Status  int
}

// probeGet 以 query 参数注入 payload 打一次目标（受守卫客户端 + 超时全由 Probe 承载）。
// 返回响应体全文与耗时。
func probeGet(ctx context.Context, p OracleProbe, payload string) (string, time.Duration, int, error) {
	resp, err := probeGetWithHeaders(ctx, p, payload)
	return resp.Body, resp.Elapsed, resp.Status, err
}

// probeGetWithHeaders 是 probeGet 的响应头透出版：RCE/SSRF 断言只看正文，
// XSS 需要响应头里的 CSP 与 Content-Type 才能做机械判定。
func probeGetWithHeaders(ctx context.Context, p OracleProbe, payload string) (probeHTTPResponse, error) {
	u, err := url.Parse(p.TargetURL)
	if err != nil {
		return probeHTTPResponse{}, fmt.Errorf("TargetURL 不可解析: %w", err)
	}
	q := u.Query()
	if payload == "" {
		q.Del(p.Param) // baseline：去掉攻击载荷
	} else {
		q.Set(p.Param, payload)
	}
	if p.SortQueryDesc {
		u.RawQuery = encodeQueryDesc(q) // 参数序变体：降序重建（Encode 恒升序）
	} else {
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return probeHTTPResponse{}, err
	}
	for k, v := range p.Headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	start := time.Now()
	resp, err := p.Client.Do(req)
	if err != nil {
		return probeHTTPResponse{Elapsed: time.Since(start)}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB 帽子：断言只看正文特征
	return probeHTTPResponse{
		Body:    string(body),
		Headers: resp.Header.Clone(),
		Elapsed: time.Since(start),
		Status:  resp.StatusCode,
	}, err
}

// encodeQueryDesc 查询串按参数名降序重建（url.Values.Encode 恒升序——参数序
// 变体的对照面）。
func encodeQueryDesc(q url.Values) string {
	names := make([]string, 0, len(q))
	for k := range q {
		names = append(names, k)
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names)))
	var pairs []string
	for _, k := range names {
		for _, v := range q[k] {
			pairs = append(pairs, k+"="+url.QueryEscape(v))
		}
	}
	return strings.Join(pairs, "&")
}

// probeRCE：两条机械断言任一命中即 pass。
//  1. 回显：注入 `;echo {token}` 后响应体逐字节含 token（随机 token 不可能预先存在，
//     baseline 仅作连通性检查）；
//  2. 计时：`;sleep N` 探针耗时 ≥ N*0.8，且 baseline（无载荷）耗时 < N*0.5（时钟抖动容差）。
func probeRCE(ctx context.Context, p OracleProbe) (OracleResult, error) {
	marker := OracleEvidenceMarker(p.Token)
	// baseline：连通性 + 计时基准。
	baseBody, baseElapsed, _, err := probeGet(ctx, p, "")
	if err != nil {
		return OracleResult{}, fmt.Errorf("baseline 探测失败（fail-closed）: %w", err)
	}
	// 断言 1：回显（必须有纯 token 对照，避免把原样回显 q 的调试/报错页误判成 RCE）。
	// 纯 token 已被回显 ⇒ 响应包含任意输入，回显断言不可判，fail-closed 转计时断言。
	reflected := false
	if strings.Contains(baseBody, p.Token) {
		reflected = true
	} else {
		controlBody, _, _, cerr := probeGet(ctx, p, p.Token)
		if cerr == nil && strings.Contains(controlBody, p.Token) {
			reflected = true
		}
	}
	if !reflected {
		echoPayload := "; echo " + p.Token + " ;"
		body, _, _, err := probeGet(ctx, p, echoPayload)
		if err != nil {
			return OracleResult{}, fmt.Errorf("回显探针失败: %w", err)
		}
		if strings.Contains(body, p.Token) {
			return OracleResult{Verdict: OraclePass, Assertion: "rce_echo_token",
				Detail:         "命令回显断言命中：响应体包含本次唯一 token（纯 token 对照未回显）",
				EvidenceMarker: marker, ElapsedMs: baseElapsed.Milliseconds()}, nil
		}
	}
	// 断言 2：计时（baseline 远小于 N 才可判——baseline 本身慢则不可判，记 pre-existed 形态的观测）。
	n := time.Duration(p.SleepSeconds) * time.Second
	sleepPayload := fmt.Sprintf("; sleep %d ;", p.SleepSeconds)
	_, elapsed, _, err := probeGet(ctx, p, sleepPayload)
	if err != nil {
		return OracleResult{}, fmt.Errorf("计时探针失败: %w", err)
	}
	res := OracleResult{Assertion: "rce_timing", ElapsedMs: elapsed.Milliseconds()}
	if baseElapsed >= n/2 {
		res.Verdict = OracleFail
		res.EffectPreExisted = true
		res.Detail = fmt.Sprintf("baseline 耗时 %s 已接近 sleep 窗口，计时断言不可判（effect_pre_existed）", baseElapsed.Truncate(time.Millisecond))
		return res, nil
	}
	if elapsed >= n*8/10 {
		res.Verdict = OraclePass
		res.Detail = fmt.Sprintf("计时断言命中：注入 sleep%d 耗时 %s（baseline %s）", p.SleepSeconds, elapsed.Truncate(time.Millisecond), baseElapsed.Truncate(time.Millisecond))
		res.EvidenceMarker = marker
		return res, nil
	}
	res.Verdict = OracleFail
	res.Detail = fmt.Sprintf("回显与计时断言均未命中（探针耗时 %s，阈值 %s）", elapsed.Truncate(time.Millisecond), (n * 8 / 10).Truncate(time.Millisecond))
	return res, nil
}

// probeXSS：四条机械断言须同时成立（只收紧不新增放行形态）。
//  1. 唯一标记反射：响应体含 token；
//  2. HTML 上下文：响应允许 HTML 脚本执行，且 DOM 解析后 token 真实落在
//     <script> 元素正文内（HTML 注释/textarea/属性/JSON 字符串里的字面量不算）；
//  3. 响应头 CSP：无会拦截内联脚本的 Content-Security-Policy；
//  4. 正文 CSP meta：无拦截内联脚本的 CSP meta 标签。
func probeXSS(ctx context.Context, p OracleProbe) (OracleResult, error) {
	marker := OracleEvidenceMarker(p.Token)
	payload := `"><script>` + p.Token + `;</script>`
	resp, err := probeGetWithHeaders(ctx, p, payload)
	if err != nil {
		return OracleResult{}, fmt.Errorf("XSS 探针失败: %w", err)
	}
	body := resp.Body
	res := OracleResult{Assertion: "xss_reflect_context", ElapsedMs: resp.Elapsed.Milliseconds()}
	if resp.Status >= 400 {
		res.Verdict = OracleFail
		res.Detail = fmt.Sprintf("探针请求被目标拒绝（HTTP %d）", resp.Status)
		return res, nil
	}
	if !strings.Contains(body, p.Token) {
		res.Verdict = OracleFail
		res.Detail = "唯一标记未反射（token 未出现在响应体）"
		return res, nil
	}
	if !htmlContentTypeAllowsScript(resp.Headers) {
		res.Verdict = OracleFail
		res.Detail = "响应 Content-Type 非 HTML/SVG 可执行上下文（如 JSON/纯文本），不判 pass"
		return res, nil
	}
	if !htmlScriptContextContains(body, p.Token) {
		res.Verdict = OracleFail
		res.Detail = "token 有反射但不在可执行 HTML 上下文（未落入真实 <script> 元素正文：可能被转义、落在注释/属性/文本节点内）"
		return res, nil
	}
	if hasBlockingCSPHeader(resp.Headers) || hasBlockingCSPMeta(body) {
		res.Verdict = OracleFail
		res.Assertion = "csp_blocks"
		res.Detail = "反射在可执行上下文，但响应带拦截内联脚本的 CSP（响应头或 meta script-src）——不判 pass"
		return res, nil
	}
	res.Verdict = OraclePass
	res.Detail = "四断言同时成立：唯一标记反射 + HTML <script> 可执行上下文 + 响应头与 meta 均无拦截 CSP"
	res.EvidenceMarker = marker
	return res, nil
}

// htmlContentTypeAllowsScript 判定响应 Content-Type 是否允许浏览器按 HTML/SVG 解析。
// 未显式声明时交由 DOM 上下文断言裁决（net/http 默认会嗅探填充）。
func htmlContentTypeAllowsScript(h http.Header) bool {
	ct := strings.TrimSpace(h.Get("Content-Type"))
	if ct == "" {
		return true
	}
	media, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	switch strings.ToLower(media) {
	case "text/html", "application/xhtml+xml", "image/svg+xml":
		return true
	default:
		return false
	}
}

// htmlScriptContextContains 用真实 HTML 解析器确认 token 落在 <script> 元素正文内，
// 而非注释、属性值、textarea/title 等 RCDATA 文本或 JSON 字符串中的字面量。
func htmlScriptContextContains(body, token string) bool {
	doc, err := htmlparse.Parse(strings.NewReader(body))
	if err != nil {
		return false
	}
	found := false
	var walk func(*htmlparse.Node)
	walk = func(n *htmlparse.Node) {
		if found || n == nil {
			return
		}
		if n.Type == htmlparse.ElementNode && strings.EqualFold(n.Data, "script") {
			// 只认可执行脚本类型；application/json、text/plain 等非执行块不得判 XSS。
			executable := true
			for _, a := range n.Attr {
				if strings.EqualFold(a.Key, "type") {
					t := strings.ToLower(strings.TrimSpace(a.Val))
					switch t {
					case "", "text/javascript", "application/javascript", "application/ecmascript",
						"text/ecmascript", "module", "text/jscript", "text/livescript":
					default:
						executable = false
					}
				}
			}
			if executable {
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if c.Type == htmlparse.TextNode && strings.Contains(c.Data, token) {
						found = true
						return
					}
				}
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return found
}

// cspBlocksInlineScript 判断一条 CSP 策略的 script-src-elem / script-src
// （缺省回退 default-src）是否拦截本次注入的无 nonce/hash 内联脚本。
func cspBlocksInlineScript(policy string) bool {
	directives := map[string]string{}
	for _, part := range strings.Split(strings.ToLower(policy), ";") {
		fields := strings.Fields(part)
		if len(fields) > 0 {
			directives[fields[0]] = strings.Join(fields[1:], " ")
		}
	}
	src, ok := directives["script-src-elem"]
	if !ok {
		src, ok = directives["script-src"]
	}
	if !ok {
		src = directives["default-src"]
	}
	if src == "" {
		return false
	}
	// 现代 CSP 中 nonce/hash 会使 'unsafe-inline' 失效；本次注入无 nonce/hash，
	// 因此带 nonce/hash 的策略同样拦截内联脚本。
	if strings.Contains(src, "'nonce-") || strings.Contains(src, "'sha256-") ||
		strings.Contains(src, "'sha384-") || strings.Contains(src, "'sha512-") {
		return true
	}
	if strings.Contains(src, "'unsafe-inline'") {
		return false
	}
	return true
}

// hasBlockingCSPHeader 检查响应头 CSP（不含 Report-Only：报告模式不拦截执行）。
func hasBlockingCSPHeader(h http.Header) bool {
	if h == nil {
		return false
	}
	for _, name := range []string{"Content-Security-Policy", "X-Content-Security-Policy"} {
		for _, v := range h.Values(name) {
			if cspBlocksInlineScript(v) {
				return true
			}
		}
	}
	return false
}

// hasBlockingCSPMeta 兜底检查正文里的 CSP meta 标签（按 HTML 解析 content 后走
// 与响应头同一套 cspBlocksInlineScript，default-src 回退/大小写/引号形态均覆盖）。
func hasBlockingCSPMeta(body string) bool {
	doc, err := htmlparse.Parse(strings.NewReader(body))
	if err != nil {
		return false
	}
	blocked := false
	var walk func(*htmlparse.Node)
	walk = func(n *htmlparse.Node) {
		if blocked || n == nil {
			return
		}
		if n.Type == htmlparse.ElementNode && strings.EqualFold(n.Data, "meta") {
			var httpEquiv, content string
			for _, a := range n.Attr {
				if strings.EqualFold(a.Key, "http-equiv") {
					httpEquiv = strings.ToLower(strings.TrimSpace(a.Val))
				} else if strings.EqualFold(a.Key, "content") {
					content = a.Val
				}
			}
			if httpEquiv == "content-security-policy" && cspBlocksInlineScript(content) {
				blocked = true
				return
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return blocked
}

// probeSSRF：内容特征断言（本仓无 OOB 接收端时的裁决形态）。
//  1. baseline 先行：目标在无载荷时已含特征 → effect_pre_existed，不判 pass；
//  2. 元数据/文件读取特征：响应含云元数据字段或 /etc/passwd 特征行才算命中（只读到错误页不算）；
//  3. OOB 回调（可选）：配置了 OOBBase 才跑——探针载荷换成唯一 token 子域，
//     回调核验由接收端离线完成，oracle 侧只记录已发起（不虚判 pass）。
func probeSSRF(ctx context.Context, p OracleProbe) (OracleResult, error) {
	marker := OracleEvidenceMarker(p.Token)
	res := OracleResult{Assertion: "ssrf_content_feature"}
	baseBody, _, _, err := probeGet(ctx, p, "")
	if err != nil {
		return OracleResult{}, fmt.Errorf("baseline 探测失败（fail-closed）: %w", err)
	}
	if ssrfFeatureHit(baseBody) {
		res.Verdict = OracleFail
		res.EffectPreExisted = true
		res.Detail = "baseline（无载荷）已含同类特征内容——effect_pre_existed，不判 pass"
		return res, nil
	}
	// 主探针：参数值改为内网/元数据 URL（经典 SSRF 形态）。
	payload := "http://169.254.169.254/latest/meta-data/"
	body, _, _, err := probeGet(ctx, p, payload)
	if err != nil {
		// 直连被拒也可能目标只支持特定内网形态——换文件读取特征形态再试一次。
		body, _, _, err = probeGet(ctx, p, "file:///etc/passwd")
		if err != nil {
			return OracleResult{}, fmt.Errorf("SSRF 探针失败: %w", err)
		}
	}
	if ssrfFeatureHit(body) {
		res.Verdict = OraclePass
		res.Detail = "内容特征断言命中：响应含云元数据字段或 /etc/passwd 特征行（baseline 无此特征）"
		res.EvidenceMarker = marker
	} else {
		res.Verdict = OracleFail
		res.Detail = "内容特征断言未命中（只读到错误页/原样回显不算 SSRF）"
	}
	if p.OOBBase != "" {
		// OOB 形态只发起不判过：回调核验由接收端离线完成（token 唯一）。
		oobPayload := "http://" + p.Token + "." + p.OOBBase + "/"
		_, _, _, oerr := probeGet(ctx, p, oobPayload)
		if oerr == nil {
			res.Assertion = "ssrf_content_feature+oob_callback"
			res.Detail += "；OOB 回调探针已发起（token=" + p.Token + "，结论以接收端核验为准）"
		}
	}
	return res, nil
}

// ssrfFeatureHit 机械特征判定：云元数据字段名或 /etc/passwd 特征行。
// 只认「错误页不可能出现」的强特征。
func ssrfFeatureHit(body string) bool {
	for _, feat := range []string{
		"ami-id", "instance-id", "iam/security-credentials", "reservation-id",
		"root:x:0:0:0:0:", "root:*:0:0:", "daemon:*:1:1:",
	} {
		if strings.Contains(body, feat) {
			return true
		}
	}
	return false
}
