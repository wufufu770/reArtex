package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
)

// 本文件是 finding 落库前的确定性质量门（E-01；XIB-Artex finding_gate.go 的本仓化，
// 0.15.25 基座 + 0.15.169 E-01 卡升级）。
//
// 为什么要这一层：worker 纪律（report_finding 提示词）已写明「没有 PoC 不报、存疑用
// record_fact」，但模型违规时，违规上报会先落库成 pending、再走人工/复核打回——「提出」
// 占了复核带宽，「提出即 pending」还占着探索图节点。预检把三类【注定被复核打回】的
// 上报在工具层当场拒绝（与 severity 归一化同一形态：当场拒 + 给改写方向），让模型
// 立即改道 record_fact，复核层只看真正过了门的候选。
//
// 铁律对齐：「模型只提议，确定性代码裁决」——门是确定性规则，不调 LLM、不进 DB/
// settings 热改面，词表/正则/阈值挂在源码常量上（与 guard/shortcircuit.go 同一纪律）；
// E-08 教义装配引用同一常量，规则与文档不漂移。
//
// E-01 卡两条规则的裁决留档（卡面摘录与本仓现状冲突，按卡面约束 7 报告差异，不推翻
// 0.15.25 的既有裁决）：
//   - 缺 HTTP 交互标记即拒（卡面 no_interaction）：reArtex 明文支持 TCP 等非 HTTP
//     漏洞省略流量绑定（提示词与 traffic_refs 规约两处写死），这条会误伤合法 TCP 上报；
//   - "decompiled" 字面拦截（卡面 source_only）：小程序渗透的合法工作流包含 wxapkg
//     反编译产物中的硬编码凭据泄露上报（key 泄露本身是洞），字面拦会误伤 miniprogram
//     场景。卡面的 exploit_not_proven（硬编码类 + 有 HTTP 交互 + 无利用证据才拒）与
//     该裁决兼容——反编译场景无 HTTP 交互时不触发，本批落地。

// 门规则单源常量：阈值与词表只在这里定义；拒绝提示与教义装配（E-08）引用同一常量。
const (
	// MinFindingEvidenceRunes 证据最短长度（rune 计，中文一字算一字；XIB 用字节 len，
	// 这里改 rune 计，避免中文证据被字节长度误判）。
	MinFindingEvidenceRunes = 20
	// maxFindingNameRunes 漏洞名称长度上限（rune 计）。
	maxFindingNameRunes = 60
)

// FindingGateResult 是门的判定结果；Pass=false 时调用方必须拒绝写回。
type FindingGateResult struct {
	Pass    bool   // 是否通过
	Code    string // 机器可读原因码：""（通过）/ evidence_too_short / self_negation / exploit_not_proven / name_invalid / authority_identity_missing
	Reason  string // 给人看的原因
	Suggest string // 给 agent 的改写建议（下一步做什么，不是空话）
}

var (
	// findingGateSelfRefutingRe 匹配 summary 里的自否与自认未验证表述（R2+R3）。
	// 刻意只查 summary 不查 evidence：证据文本里引用上下文（复测记录、目标回复
	// 「此漏洞不存在」等）出现这些词是正常的，查了会误伤。
	findingGateSelfRefutingRe = regexp.MustCompile(
		`(?i)(不是(一个|个)?漏洞|非漏洞|不构成漏洞|不成立|未成立|误报|false\s*positive|not\s*a\s*vuln|false\s*alarm` +
			`|无法复现|未能复现|未复现|未触发|未能触发|未验证|未经验证|未取得\s*poc|无\s*poc|没有\s*poc` +
			`|待验证|存疑)`)

	// evidenceHTTPRe 实际交互特征：HTTP 状态行 / curl 输出 / 状态码 / 响应体标记。
	// 只用于 exploit_not_proven 的 hasHTTP 前置（有 HTTP 交互才要求利用证据）。
	evidenceHTTPRe = regexp.MustCompile(`(?i)(HTTP/[12]\.\d\s*\d{3}|curl\s+[-a-z]|status[_ ]?code|"status"\s*:\s*\d{3}|> (GET|POST|PUT|DELETE)|response body|响应体|状态码)`)

	// exploitEvidenceRe 利用证据特征：密钥被实际使用且被服务端接受的痕迹
	// （伪造请求/签名成功/服务端接受）。密钥存在≠密钥可用；裸 200 状态行不算——
	// 下载配置文件本身也是 200，那只是「存在」证据。
	exploitEvidenceRe = regexp.MustCompile(`(?i)(伪造|forged|crafted|构造).{0,32}(请求|token|jwt|签名|signature|session|cookie)` +
		`|服务端(接受|放行)|签名(成功|通过)|登录成功|接管(成功|账户)|下单成功` +
		`|密钥.{0,24}(可用|有效|验证通过|利用)|key.{0,32}(accepted|works|validated|exploited)` +
		`|使用.{0,20}(密钥|key|凭据|secret|appsecret).{0,32}(成功|登录|接受|伪造|调用|读取|下单|接管)`)

	// hardcodedClassRe 硬编码/凭据类漏洞类别词表（vulnclass+name 命中即属该类）。
	hardcodedClassRe = regexp.MustCompile(`(?i)(硬编码|hard.?code|credential|凭据|密钥|secret|appsecret|api[_-]?key|access[_-]?key|password|passwd|私钥)`)

	// authClassRe 越权类漏洞类别词表（CheckFindingAuthority 的触发面：vulnclass+name）。
	authClassRe = regexp.MustCompile(`(?i)(越权|未授权|idor|broken\s+access|access\s+control|unauthorized|权限绕过|privilege|水平越权|垂直越权)`)

	// authIdentityDeclaredRe 执行身份声明特征（evidence 中出现即视为已声明）。
	authIdentityDeclaredRe = regexp.MustCompile(`(?i)(执行身份|身份声明|身份[:：]|以(普通|低权|测试|另一个|其他|未认证)?用户|使用(普通|低权|测试|另一个|未认证)(用户|账号|身份)|authenticated\s+as|as\s+(a\s+)?(normal|low|test|regular|unprivileged|another)\s+user|登录为|未登录|匿名(用户|访问))`)

	// findingLevelWordRe 等级字样（命名门禁用：标题里自带评级是越权裁决，评级是系统的事）。
	findingLevelWordRe = regexp.MustCompile(`(?i)(critical|high|medium|low|info|严重|高危|中危|低危|危急|严重级别)`)
)

// CheckFindingGate 对 report_finding 入参做硬校验。顺序不可换：
// 证据长度 → 自我否定 → （硬编码类）利用未证明。
//
// 裁决差异（见文件头）：卡面的 source_only / no_interaction 两条不移植——
// 分别误伤小程序反编译工作流与 TCP 非 HTTP 漏洞，0.15.25 已裁决留档。
func CheckFindingGate(evidence, name, summary, vulnclass string) FindingGateResult {
	res := evaluateFindingGate(evidence, name, summary, vulnclass)
	recordFindingGateResult(findingActionGatePass, res)
	return res
}

// evaluateFindingGate 是纯判定（无指标副作用），供 CheckFindingGate 与只读预检共用。
func evaluateFindingGate(evidence, name, summary, vulnclass string) FindingGateResult {
	for _, check := range []FindingGateResult{
		evaluateEvidenceLength(evidence),
		evaluateSelfNegation(summary),
		evaluateExploitProof(evidence, name, vulnclass),
	} {
		if !check.Pass {
			return check
		}
	}
	return FindingGateResult{Pass: true}
}

func evaluateEvidenceLength(evidence string) FindingGateResult {
	ev := strings.TrimSpace(evidence)
	// R1：证据最短长度。Finding 的存在前提是「有可验证证据」，20 rune 是下限
	// （中文一字算一字），空白与一句话摘要都过不了。
	if utf8.RuneCountInString(ev) < MinFindingEvidenceRunes {
		return FindingGateResult{Code: "evidence_too_short", Reason: fmt.Sprintf("证据不足 %d 字符（rune 计）", MinFindingEvidenceRunes),
			Suggest: "先实际触发漏洞拿到请求/响应（或命令输出）再上报；源码级发现请写 fact 而非 finding"}
	}
	return FindingGateResult{Pass: true}
}

func evaluateSelfNegation(summary string) FindingGateResult {
	// R2+R3：结论自否 / 自认未验证。summary 是模型的结论陈述——它自己都说
	// 「不是漏洞」「未验证」，这条上报注定被复核打回，当场改道 record_fact。
	if findingGateSelfRefutingRe.MatchString(strings.TrimSpace(summary)) {
		return FindingGateResult{Code: "self_negation", Reason: "结论自否/自认未验证（summary 含自否或未验证表述）",
			Suggest: "该发现被你自己标记为未成立/未确认——请写 fact 记录探索结论，不是 finding；复现确证后再上报"}
	}
	return FindingGateResult{Pass: true}
}

func evaluateExploitProof(evidence, name, vulnclass string) FindingGateResult {
	ev := strings.TrimSpace(evidence)
	// R4（E-01 新增）：硬编码/凭据类，有 HTTP 交互证据但只有「密钥存在」、没有
	// 「密钥可用」时拒——侦察级证据不配当 finding。无 HTTP 交互（纯反编译产物
	// 场景）不触发，保住小程序合法工作流（裁决见文件头）。
	if hardcodedClassRe.MatchString(vulnclass+" "+name) && evidenceHTTPRe.MatchString(ev) && !exploitEvidenceRe.MatchString(ev) {
		return FindingGateResult{Code: "exploit_not_proven", Reason: "侦察级证据未证明可利用（密钥存在≠密钥可用）",
			Suggest: "用发现的密钥实际构造一次被服务端接受的伪造请求，并在 evidence 展示服务端接受（200/业务数据返回/签名成功）后再上报"}
	}
	return FindingGateResult{Pass: true}
}

// FindingNameGateBlocking 命名门是否硬拦截。默认 false（只告警）：命名不影响
// 真实性，卡面默认口径即「命名门只告警」。源码常量形态，不进热改面；测试可翻转。
var FindingNameGateBlocking = false

// CheckFindingName 命名门（E-01 新增，借鉴 XIB 扩展门）：三段式
// {系统}-{接口路径/说明}-{漏洞类型}、长度上限、标题禁等级字样。
// 默认只告警（FindingNameGateBlocking=false）——命名建议进工具返回 warning，
// finding 仍入库；硬拦由门配置（该变量）决定，fail-closed 优先于体验。
func CheckFindingName(name string) FindingGateResult {
	res := evaluateFindingName(name)
	recordFindingGateResult(findingActionNamePass, res)
	return res
}

func evaluateFindingName(name string) FindingGateResult {
	n := strings.TrimSpace(name)
	if utf8.RuneCountInString(n) > maxFindingNameRunes {
		return FindingGateResult{Code: "name_invalid", Reason: fmt.Sprintf("名称超过 %d 字符上限", maxFindingNameRunes),
			Suggest: "缩短到「系统-接口-漏洞类型」主干，细节写进 summary"}
	}
	if findingLevelWordRe.MatchString(n) {
		return FindingGateResult{Code: "name_invalid", Reason: "名称含等级字样（critical/high/严重 等）",
			Suggest: "评级是系统按证据裁决的，标题不要自带等级；删除等级字样后重报"}
	}
	dashes := strings.Count(n, "-")
	if dashes < 2 || strings.HasPrefix(n, "-") || strings.HasSuffix(n, "-") || strings.Contains(n, "--") {
		return FindingGateResult{Code: "name_invalid", Reason: "名称不符三段式命名模板",
			Suggest: "按「{系统}-{接口路径或说明}-{漏洞类型}」命名，如「OA系统-/api/user/query-越权查询」"}
	}
	return FindingGateResult{Pass: true}
}

// CheckFindingAuthority 权限门（E-01 新增）：越权类（vulnclass+name 命中词表）
// 必须在 evidence 里声明执行身份——越权结论离不开「谁对谁」，缺身份声明的越权
// 上报无法独立复核。硬拦截（fail-closed 优先于体验，卡面默认口径）。
// 「声明与证据矛盾」的判定不在本门：矛盾识别交由验证态（验证者≠提出者）与人工复核。
func CheckFindingAuthority(vulnclass, name, evidence string) FindingGateResult {
	res := evaluateFindingAuthority(vulnclass, name, evidence)
	recordFindingGateResult(findingActionAuthorityPass, res)
	return res
}

func evaluateFindingAuthority(vulnclass, name, evidence string) FindingGateResult {
	if !authClassRe.MatchString(vulnclass+" "+name) || authIdentityDeclaredRe.MatchString(strings.TrimSpace(evidence)) {
		return FindingGateResult{Pass: true}
	}
	return FindingGateResult{Code: "authority_identity_missing", Reason: "越权类上报未声明执行身份",
		Suggest: "在 evidence 首行声明执行身份（如「执行身份：普通用户 user_b（任务测试账号）」），说明用谁的身份验证了越权，再重报"}
}

// ApplyRetestVerdict 把独立复测结论落到 finding 状态与探索节点验证态（E-01 §4，
// E-05 队列的回写原语）。与 db/finding_validation.go 的「验证者≠提出者」纪律一致
// （verifier 取 db.FindingRetestAgentKey="retester"）。
//
// 结论映射（与仓库既有裁决对齐，差异见各分支注释）：
//   - reproduced → findings.status=confirmed（带通知状态机）+ 节点验证态 confirmed；
//   - fixed      → findings.status=fixed（仓库既有语义：已修复≠误报，FinishFindingRetest
//     同口径；卡面「记 false_positive」不采纳——把真实但已修复的漏洞标成误报会污染
//     统计）+ 节点验证态 dismissed（理由=复测判定已修复）；
//   - inconclusive → 幂等 no-op（仓库裁决：没法确认既不是复现也不是修复，保持
//     pending 交人工；卡面「记 false_positive」不采纳——自动把不确定标成误报
//     违反 fail-conservative）。
//
// 节点已结案（state≠pending，人工先行裁决）时跳过验证态写入——重放不得覆盖
// 人工裁决（与 FinishFindingRetest 的「重放不覆盖后到的人工 triage」同一纪律）；
// 状态面仍幂等对齐（confirmed/fixed 状态没变就不登记，SetFindingStatusTx 内处理）。
func ApplyRetestVerdict(d *db.DB, findingID, nodeID int64, verdict string) error {
	switch verdict {
	case "reproduced", "fixed", "inconclusive":
	default:
		return fmt.Errorf("verdict 必须为 reproduced / fixed / inconclusive，收到 %q", verdict)
	}
	if verdict == "inconclusive" {
		return nil
	}
	status := db.FindingConfirmed
	nodeVerdict := db.FindingValidationConfirmed
	nodeReason := ""
	if verdict == "fixed" {
		status = db.FindingFixed
		nodeVerdict = db.FindingValidationDismissed
		nodeReason = "复测判定已修复（retester verdict=fixed）"
	}
	// 状态面：与人工在详情页改状态共用同一套带通知语义（没变就不登记）。
	tx, err := d.Begin()
	if err != nil {
		return fmt.Errorf("开事务: %w", err)
	}
	if _, _, _, _, err := db.SetFindingStatusTx(context.Background(), tx, findingID, status); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("落 finding 状态 %s: %w", status, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交 finding 状态: %w", err)
	}
	// 验证态：仅 pending 节点可裁决（ValidateFinding 自身也断言，这里先查避免把
	// 「已结案」当错误抛出——重放幂等）。
	var expID int64
	var state string
	err = d.QueryRow(`SELECT exploration_id, state FROM exploration_nodes WHERE id=$1`, nodeID).Scan(&expID, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // 节点已不存在（探索被清理）：状态面已落，验证态无处可落。
	}
	if err != nil {
		return fmt.Errorf("查 finding 节点: %w", err)
	}
	if state != "pending" {
		return nil // 人工已先行裁决，重放不覆盖。
	}
	return d.ValidateFinding(db.FindingValidationInput{
		ExplorationID: expID, NodeID: nodeID, Verdict: nodeVerdict,
		Verifier: db.FindingRetestAgentKey, Reason: nodeReason,
	})
}
