package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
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

// probeGet 以 query 参数注入 payload 打一次目标（受守卫客户端 + 超时全由 Probe 承载）。
// 返回响应体全文与耗时。
func probeGet(ctx context.Context, p OracleProbe, payload string) (string, time.Duration, int, error) {
	u, err := url.Parse(p.TargetURL)
	if err != nil {
		return "", 0, 0, fmt.Errorf("TargetURL 不可解析: %w", err)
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
		return "", 0, 0, err
	}
	for k, v := range p.Headers {
		if v != "" {
			req.Header.Set(k, v)
		}
	}
	start := time.Now()
	resp, err := p.Client.Do(req)
	if err != nil {
		return "", time.Since(start), 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB 帽子：断言只看正文特征
	elapsed := time.Since(start)
	return string(body), elapsed, resp.StatusCode, err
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
	_, baseElapsed, _, err := probeGet(ctx, p, "")
	if err != nil {
		return OracleResult{}, fmt.Errorf("baseline 探测失败（fail-closed）: %w", err)
	}
	// 断言 1：回显。
	echoPayload := "; echo " + p.Token + " ;"
	body, _, _, err := probeGet(ctx, p, echoPayload)
	if err != nil {
		return OracleResult{}, fmt.Errorf("回显探针失败: %w", err)
	}
	if strings.Contains(body, p.Token) {
		return OracleResult{Verdict: OraclePass, Assertion: "rce_echo_token",
			Detail: "命令回显断言命中：响应体包含本次唯一 token", EvidenceMarker: marker,
			ElapsedMs: baseElapsed.Milliseconds()}, nil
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

// probeXSS：三条机械断言须同时成立。
//  1. 唯一标记反射：响应体含 token；
//  2. 上下文断言：token 出现在可执行上下文（原始 <script> 包装未被转义——纯文本转义区不算）；
//  3. CSP 检查：响应无会拦截该反射的 script-src CSP（有强 CSP 记 fail 并注明，不算 pass）。
func probeXSS(ctx context.Context, p OracleProbe) (OracleResult, error) {
	marker := OracleEvidenceMarker(p.Token)
	payload := `"><script>` + p.Token + `;</script>`
	body, _, status, err := probeGet(ctx, p, payload)
	if err != nil {
		return OracleResult{}, fmt.Errorf("XSS 探针失败: %w", err)
	}
	res := OracleResult{Assertion: "xss_reflect_context", ElapsedMs: 0}
	if status >= 400 {
		res.Verdict = OracleFail
		res.Detail = fmt.Sprintf("探针请求被目标拒绝（HTTP %d）", status)
		return res, nil
	}
	if !strings.Contains(body, p.Token) {
		res.Verdict = OracleFail
		res.Detail = "唯一标记未反射（token 未出现在响应体）"
		return res, nil
	}
	execCtx := `<script>` + p.Token
	if !strings.Contains(body, execCtx) {
		res.Verdict = OracleFail
		res.Detail = "token 有反射但不在可执行上下文（<script> 包装被转义/剥离——纯文本转义区不构成 XSS）"
		return res, nil
	}
	// CSP 检查：本次探针响应头没有带（client 层未透出 header）→ 依据正文断言。
	// 机械化的 CSP 结论在 harness 层做（RespHead 里有 CSP 时由调用方追加判定），
	// oracle 侧只对「正文含 CSP meta 标签拦截脚本」做兜底断言。
	if hasBlockingCSPMeta(body) {
		res.Verdict = OracleFail
		res.Assertion = "csp_blocks"
		res.Detail = "反射在可执行上下文，但响应带拦截内联脚本的 CSP（meta http-refresh/script-src）——不判 pass"
		return res, nil
	}
	res.Verdict = OraclePass
	res.Detail = "三断言同时成立：唯一标记反射 + 可执行上下文 + 无拦截 CSP"
	res.EvidenceMarker = marker
	return res, nil
}

// hasBlockingCSPMeta 兜底检查正文里的 CSP meta 标签（响应头 CSP 由调用方依据
// RespHead 判定——见 probeXSS 注释）。
func hasBlockingCSPMeta(body string) bool {
	lower := strings.ToLower(body)
	if !strings.Contains(lower, "http-equiv=\"content-security-policy\"") && !strings.Contains(lower, "http-equiv='content-security-policy'") {
		return false
	}
	return strings.Contains(lower, "script-src") && !strings.Contains(lower, "'unsafe-inline'")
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
