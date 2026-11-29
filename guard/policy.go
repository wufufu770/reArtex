package guard

// policy.go 是 D-11-W1（0.15.147）落地的【预签名策略包】：动作级预签名边界——
// 一次工具调用在进入审批/裁决管线之前，按策略包的映射表分流到 Tier A（确定性
// 直放）/ Tier B（隔离 adjudicator 裁决）/ Tier C（人工升级）。
//
// ============================================================================
// 分工声明（与既有三个「档位」面的正交关系——卡面硬要求：写清、不互相覆盖）
// ============================================================================
//
//	db/engagement.go（0.15.26）——任务级【授权档位】（authorized_active /
//	    passive_recon / strict_manual），落 tasks 列，由 internal/sod 合并闸的
//	    engagementElevate 在【自动放行出口】消费：它回答「这次自动放行要不要先
//	    敲门」。本文件不读它、不写它。
//	db/run_profiles（0.15.142，D-03）——执行【档位】L1/L2/L3，管「自动化的深度」，
//	    挂点在 server/engine.go 的派发闸与动作闸。本文件不改它的 Gate 语义。
//	agent/tier_judge.go（Tier-0 精确锁）——动作【分层】判定 Tier1/2/3，纯函数。
//	    本文件的 TierFor 是它的【消费者】（Verdict → A/B/C 分流），不是替代；
//	    Tier1/2/3 的语义与全部既有测试保持不动。
//	guard/policy.go（本文件）——动作级【预签名边界】：回答「这次动作要不要独立
//	    裁决面 / 人工」。四者正交：engagement 管任务合同、RunProfile 管执行深度、
//	    tier_judge 管动作分层、本包管动作预签名。
//
// 原卡所称「EngagementPolicy 三 Profile」在本实现里命名为 PolicyPack（strict /
// balanced / aggressive 三 Profile）：命名上刻意避开 db/engagement.go 的任务级
// 授权档位词汇——那是授权合同，本结构是动作边界，同名字会诱导混用（正是卡面
// 要防的「互相覆盖」）。
//
// ============================================================================
// Tier-0 纪律（本文件在 guard/ 前缀内——A-16 例外流程落地，留痕见
// docs/SECURITY-HARDENING.md「Tier-0 例外登记」）
// ============================================================================
//
//   - 本文件【不 import agent】：agent → guard 是既有依赖方向（agent/chat.go 挂
//     guard.Hooks），反向 import 会成导入环。所以 TierFor 的输入是两个稳定标量
//     （层级数字 + 类别字符串），由调用方（server 层，D-11-W2 的 tier_guard.go）
//     从 agent.TierVerdict 转换：v.Tier 与 string(v.Category)。类别字符串与
//     agent.TierCategory 的 String 值一一对应，漂移由 W2 的跨包穷举护栏测试钉住
//     （guard 包内不能 import agent，跨包穷举只能在 agent/server 侧做——见
//     D-11-W0 影响分析 §8.1 R2）。
//   - 本文件不碰 guard.go / shortcircuit.go 的任何既有符号：Guard、短路表、基线
//     预检全部保持原行为；本文件是纯新增（回滚 = 单文件 revert）。
//
// ============================================================================
// fail-closed 三条铁律（卡面 W1 实现要求 ①②）
// ============================================================================
//
//   1. fail_closed 字段读到 false ⇒ 拒绝加载（没有合法的 false 部署——模板里
//      false 即非法，不是「宽松模式开关」）。
//   2. policy_sha256 校验失败 ⇒ 拒绝加载：规范 JSON（见 PolicySHA256 注释）的
//      SHA-256 与文件内声明值不一致即篡改/损坏，内容不可信。
//   3. TierFor 对不在映射表的任何 (层级, 类别) 组合一律归 Tier C（人工）——
//      映射只收紧不放宽：未知组合永不自动放行。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// PolicyTier 是策略层的裁决档。
//
//	A —— 确定性直放：零 LLM、零人工，规则全可确定性验证（只读面 + 白名单条件
//	     的结构化写）。A 档动作仍留审计（W2 接线时落账）。
//	B —— 隔离裁决：交给 adjudicator（D-11-W3，与执行模型分离的 llmpool 成员、
//	     零工具访问、15s 超时、fail-closed）。
//	C —— 人工升级：Engine.Pause + 升级广播 + 原子先响应锁（D-11-W4）；超时未
//	     响应 = deny。
type PolicyTier string

const (
	// TierA / TierB / TierC 是 PolicyTier 的三个合法值。
	TierA PolicyTier = "A"
	TierB PolicyTier = "B"
	TierC PolicyTier = "C"
)

// String 给出裁决档的稳定短名（审计与 UI 直接用）。
func (t PolicyTier) String() string { return string(t) }

// DefaultProfileName 是策略包的默认档（模板与加载校验都钉在 strict）。
const DefaultProfileName = "strict"

// policyProfileNames 是三档 Profile 的合法键全集。加载时缺任何一档都拒绝——
// 三档是策略包的完整语义面（卡面「三 Profile」），缺档等于半成品策略。
var policyProfileNames = []string{"strict", "balanced", "aggressive"}

// PolicyProfile 是单档策略：一类动作的预签名边界参数。
type PolicyProfile struct {
	// AllowedHosts 是预签名出网目的地白名单。空 = 无预签名出网 ⇒ 出网动作
	// 全部落 B/C（strict 档的口径）。host 不带 scheme（"example.org"），
	// 精确匹配；通配与 CIDR 不在 W1 语义内（adjudicator 侧按前缀精确比对）。
	AllowedHosts []string `yaml:"allowed_hosts" json:"allowed_hosts"`
	// DeniedPathPatterns 是破坏性/宿主敏感路径特征（正则）。strict 档移植
	// internal/sodpolicy 锁定基线的破坏类别（第二道确认，不是替代——基线
	// 凌驾一切 allow 的语义不变）。加载时逐条编译校验，编不过 = 拒载。
	DeniedPathPatterns []string `yaml:"denied_path_patterns" json:"denied_path_patterns"`
	// MaxActiveProbes 是并发探测上限。
	MaxActiveProbes int `yaml:"max_active_probes" json:"max_active_probes"`
	// AdjudicatorTimeoutS 是 Tier B 裁决超时（秒）。卡面钉死 15——三档一致。
	AdjudicatorTimeoutS int `yaml:"adjudicator_timeout_s" json:"adjudicator_timeout_s"`
}

// PolicyPack 是预签名策略包本体（yaml 文件的根结构）。
type PolicyPack struct {
	// Version 是策略包格式版本（当前 1）。格式演化走新版本号 + 加载器兼容
	// 分支，不在既有字段上改语义。
	Version int `yaml:"version" json:"version"`
	// FailClosed 是 fail-closed 总闸。恒 true：读到 false 拒绝加载（见文件
	// 头铁律 1）——它存在是为了让「关闭 fail-closed」必须以「策略包整体不可
	// 加载」的形式失败，而不是以「宽松模式」的形式成功。
	FailClosed bool `yaml:"fail_closed" json:"fail_closed"`
	// GeneratedAt 是策略包生成时间（RFC3339，人读字段，不参与裁决）。
	GeneratedAt string `yaml:"generated_at" json:"generated_at"`
	// Profiles 是三档 Profile（strict/balanced/aggressive）。键序在规范 JSON
	// 里由 encoding/json 排序，序列化稳定。
	Profiles map[string]PolicyProfile `yaml:"profiles" json:"profiles"`
	// SHA256 是策略包自校验值：对【本字段置空后的】规范 JSON 计算的 SHA-256
	// （十六进制）。见 PolicySHA256 的口径注释。
	SHA256 string `yaml:"policy_sha256" json:"policy_sha256"`
}

// PolicySHA256 计算策略包的规范哈希。
//
// 规范 JSON 的口径（钉死，漂移即校验失配——测试钉住）：
//   - 对 PolicyPack 结构做 encoding/json 紧凑序列化（无缩进无空白）；
//   - 结构体字段按声明序输出（encoding/json 的确定性行为），Profiles 是 map
//     但 encoding/json 对 map 键排序 ⇒ 序列化字节确定；
//   - 序列化前把 SHA256 字段置空（自校验值不参与哈希——否则鸡生蛋）。
//
// 该口径的逆命题也成立：给定 yaml 文件，加载器按同一结构反序列化后再序列化，
// 得到字节唯一的规范形态——「同一份策略内容」永远得到同一个哈希，与文件里的
// 注释/缩进/键序无关。
func PolicySHA256(p *PolicyPack) (string, error) {
	if p == nil {
		return "", fmt.Errorf("策略包为 nil，无法计算哈希")
	}
	stripped := *p
	stripped.SHA256 = ""
	// nil 与空切片在规范形态里等价：yaml 的 `[]` 反序列化产物是空切片、程序内
	// 构造常见 nil——同一份策略内容必须同一哈希，不能因表示形式漂移（否则
	// 「yaml 往返一次」就会让校验失配）。
	origProfiles := stripped.Profiles
	stripped.Profiles = make(map[string]PolicyProfile, len(origProfiles))
	for name, prof := range origProfiles {
		if len(prof.AllowedHosts) == 0 {
			prof.AllowedHosts = []string{}
		}
		if len(prof.DeniedPathPatterns) == 0 {
			prof.DeniedPathPatterns = []string{}
		}
		stripped.Profiles[name] = prof
	}
	b, err := json.Marshal(&stripped)
	if err != nil {
		return "", fmt.Errorf("策略包规范 JSON 序列化失败: %w", err)
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Verify 重算规范哈希并与包内声明值比对。启动期与每次加载都必须调用
// （LoadPolicyPack 已内置；W2 接线时的启动期装载走同一函数）。失配 = 内容被
// 篡改或损坏——返回错误让调用方拒绝启动/拒绝装载（fail-closed，绝不带病运行）。
func (p *PolicyPack) Verify() error {
	if p == nil {
		return fmt.Errorf("策略包为 nil，校验失败")
	}
	want, err := PolicySHA256(p)
	if err != nil {
		return err
	}
	if p.SHA256 == "" {
		return fmt.Errorf("策略包缺少 policy_sha256 自校验值（拒绝加载）")
	}
	if p.SHA256 != want {
		return fmt.Errorf("策略包哈希校验失败：声明 %s ≠ 实算 %s（内容被篡改或损坏，拒绝加载）",
			p.SHA256, want)
	}
	return nil
}

// CompileDeniedPaths 把破坏性路径特征编译成正则表（W2 确定性规则与 adjudicator
// 共用）。编译失败返回错误——坏正则绝不能静默降级成「不匹配」（那等于关掉这道
// 边界），加载期就会因此拒载（fail-closed）。
func (p *PolicyPack) CompileDeniedPaths() (map[string][]*regexp.Regexp, error) {
	if p == nil {
		return nil, fmt.Errorf("策略包为 nil，无法编译路径特征")
	}
	out := make(map[string][]*regexp.Regexp, len(p.Profiles))
	for name, prof := range p.Profiles {
		res := make([]*regexp.Regexp, 0, len(prof.DeniedPathPatterns))
		for _, pat := range prof.DeniedPathPatterns {
			re, err := regexp.Compile(pat)
			if err != nil {
				return nil, fmt.Errorf("档位 %s 的 denied_path_patterns 含非法正则 %q: %w", name, pat, err)
			}
			res = append(res, re)
		}
		out[name] = res
	}
	return out, nil
}

// validate 做加载期结构校验（fail-closed：任何一条不过都拒载）。
func (p *PolicyPack) validate() error {
	if !p.FailClosed {
		// 铁律 1：false 不是「宽松模式」，是非法策略包。
		return fmt.Errorf("策略包 fail_closed=false 被拒绝加载（fail-closed 是结构性要求，无合法的 false 部署）")
	}
	if p.Version != 1 {
		return fmt.Errorf("策略包 version=%d 不受支持（当前仅 version 1）", p.Version)
	}
	if len(p.Profiles) == 0 {
		return fmt.Errorf("策略包 profiles 为空（三档 Profile 是完整语义面，缺档拒载）")
	}
	for _, name := range policyProfileNames {
		prof, ok := p.Profiles[name]
		if !ok {
			return fmt.Errorf("策略包缺少 %s 档 Profile（缺档拒载）", name)
		}
		if prof.AdjudicatorTimeoutS <= 0 {
			return fmt.Errorf("档位 %s 的 adjudicator_timeout_s 必须为正（0/负值会让裁决立即失败或永不满超时，拒载）", name)
		}
		if prof.MaxActiveProbes <= 0 {
			return fmt.Errorf("档位 %s 的 max_active_probes 必须为正（拒载）", name)
		}
	}
	if _, err := p.CompileDeniedPaths(); err != nil {
		return err
	}
	return p.Verify()
}

// ReadPolicyPack 从 yaml 字节解析并全量校验策略包（LoadPolicyPack 的内核，
// 测试可直接喂字节）。任何校验失败都返回错误——调用方必须拒绝装载/启动。
func ReadPolicyPack(data []byte) (*PolicyPack, error) {
	var p PolicyPack
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("策略包 yaml 解析失败: %w", err)
	}
	if err := (&p).validate(); err != nil {
		return nil, err
	}
	return &p, nil
}

// LoadPolicyPack 从文件加载策略包（启动期 + 每次重载的入口）。文件读失败、
// 解析失败、结构校验失败、哈希校验失败都返回错误——加载失败的部署必须拒绝
// 启动（W2 接线侧的 fail-closed 语义：策略包无效 ⇒ 全部动作拒绝，连 Tier B/C
// 也不放）。
func LoadPolicyPack(path string) (*PolicyPack, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("策略包读取失败（%s）: %w", path, err)
	}
	return ReadPolicyPack(data)
}

// ============================================================================
// TierFor：分流唯一入口
// ============================================================================

// TierFor 把现状分层判定（agent.TierVerdict 的两个标量）分流到策略档 A/B/C。
//
// 输入约定（调用方从 agent.TierVerdict 转换，guard 不 import agent——见文件头）：
//
//	tier     —— v.Tier（1/2/3；0 = TierUnknown）
//	category —— string(v.Category)（safe_read / scoped_write / out_of_scope /
//	             adjudication / state_change / egress / egress_in_scope /
//	             scope_expansion / proposal / unlisted）
//
// 映射表（D-11-W0 影响分析 §5.1 的人工确认版——注释与测试各钉一份，改这里必须
// 同步改 TestPolicyTierForFullTable）：
//
//	(1, safe_read)        → A   Tier1 只读工具清单（读面隔离已被
//	                              agent/tier1_scope_gate_test.go 证明）
//	(2, scoped_write)     → A   scope 内结构化写——scope 条件已由 agent 判定器
//	                              fail-closed 前置（不满足即 Tier3），到这里的
//	                              Tier2 结论就是「条件已验证」的结论
//	(2, proposal)         → A   提议级写：隔离态记录，被裁决前不影响任何 agent
//	(2, egress_in_scope)  → B   范围内出网是降档标注不是放行（E1-4 原注释），
//	                              仍需隔离裁决面复核
//	(3, state_change)     → B   非终态状态迁移：中风险，adjudicator 可 escalate
//	(3, egress)           → B   出网 = 数据外带：adjudicator 按 allowed_hosts
//	                              硬边界裁决，越界 escalate 到 C
//	(3, out_of_scope)     → C   写范围外资产
//	(3, adjudication)     → C   裁决写（owner 变更 / verified/fixed/retired/
//	                              active）：分类器不能作为高后果决策唯一防线，
//	                              人工是唯一裁决面
//	(3, scope_expansion)  → C   扩权请求是授权面变更，人工专属
//	(3, unlisted)         → C   不在任何清单——fail-closed 底座
//	其余一切（未知层级、未知类别、错配组合）→ C
//
// 写动作永不入 A：能入 A 的 Tier2 只有「写面落在任务图/回执/信箱的隔离或
// append-only 面」（finding/intent/fact/hint/mailbox/proposal）；Bash/Write/
// Edit/MCP/状态迁移/扩权永不入 A（与 agent.IsTier3ProtectedTool 的保护面一致）。
//
// 「策略包加载失败 ⇒ 全部动作拒绝」不在本函数内：TierFor 是纯映射，加载态由
// W2 的接线宿主（server/tier_guard.go）在调用本函数之前检查——策略无效时根本
// 不会走到这里。
func TierFor(tier int, category string) PolicyTier {
	switch {
	case tier == 1 && category == "safe_read":
		return TierA
	case tier == 2 && category == "scoped_write":
		return TierA
	case tier == 2 && category == "proposal":
		return TierA
	case tier == 2 && category == "egress_in_scope":
		return TierB
	case tier == 3 && category == "state_change":
		return TierB
	case tier == 3 && category == "egress":
		return TierB
	case tier == 3 && category == "out_of_scope":
		return TierC
	case tier == 3 && category == "adjudication":
		return TierC
	case tier == 3 && category == "scope_expansion":
		return TierC
	case tier == 3 && category == "unlisted":
		return TierC
	default:
		// fail-closed 底座：不在映射表的组合一律人工。宁可多审一次，
		// 不给「未知组合自动放行」留一条缝。
		return TierC
	}
}

// TierForVerdict 是带 scope 结论的重载形态：W2 接线侧若要对 Tier2 白名单加
// 「ScopeIn 已盖章」的二次确认，走这里（ScopeIn=false 的 Tier2 落 B 而不是 A）。
//
// 为什么单独一个函数而不是并进 TierFor：agent 判定器对「未锚定资产的 finding」
// 等场景合法地返回 Tier2 且 ScopeIn=false（无 scope 判定可做）——默认映射若强
// 制 ScopeIn=true 会把这类合法动作错误压到 B。所以基础映射保持 TierFor；需要
// 更紧口径的调用方显式选本函数（显式收紧，不隐性放宽）。
func TierForVerdict(tier int, category string, scopeIn bool) PolicyTier {
	if tier == 2 && !scopeIn {
		// Tier2 但 scope 未盖章：不是「证明在范围内」，是「不知道」——
		// fail-closed 落 B（隔离裁决），绝不落 A。
		return TierB
	}
	return TierFor(tier, category)
}

// SanitizeHost 归一化 allowed_hosts 条目（加载期与比对期共用同一口径）：
// 去空白、去 scheme、去结尾斜杠、转小写。返回空串表示条目无效（调用方拒绝）。
func SanitizeHost(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimPrefix(h, "http://")
	h = strings.TrimSuffix(h, "/")
	return h
}
