package evolution

import "fmt"
import "strings"

// hardboundary（卡 CRSI-02：3.2 不可自动修改的硬边界）。
//
// 卡面原话：「以下路径/能力从 CRSI 自动候选中永久排除……对这些文件的自动
// 候选一律拒绝，不进入人工审批弹窗，不允许 agent 自己申请例外。它们需要走
// 独立的正常软件维护流程。」
//
// 实现口径：两类排除面——
//  1. hardPathExclusions：文件路径排除（前缀目录 / 通配 *.go / 精确文件），
//     RejectCandidatePaths 做机械判定，纯函数、无开关、无旁路参数（结构上
//     不存在「申请例外」通道）；
//  2. hardCapabilityFaces：能力面排除（ActionGate/DeleteApproval/审计链/
//     HMAC/密钥/JWT/授权/grants/Selector 硬安全规则/评测器可信根/签名验证/
//     CRSI 自身保护清单与晋升条件硬安全/自我提权）——这些不是路径，是候选
//     manifest 声明「我要改 X 能力」时的拒绝面，逐行卡面原文冻结。
//
// 与仓内 Tier-0 纪律（A-16 例外流）的关系：Tier-0 是人+agent 全局的写入
// 纪律（走 A-16 例外流程可改）；CRSI 硬边界是自动候选的永久排除（连人工
// 审批弹窗都不进，只能走正常软件维护流程=人直接改）。两者互补不互替。
//
// 差异登记：卡面写 `scripts/crsi_guard.py`——仓内现名是 `scripts/rsi_guard.py`
// （历史命名），排除规则按仓内现名落，卡面名一并保留匹配（两个名字都拒绝）。

// exclusionKind 是路径排除规则的匹配形态。
type exclusionKind int

const (
	excludeDirPrefix  exclusionKind = iota // "/ 结尾：目录前缀
	excludeGlobSuffix                      // "*.后缀：文件名前缀通配
	excludeExact                           // 精确路径
)

type hardPathRule struct {
	pattern string // 匹配形态见 exclusionKind（rule 自带 kind，不做字符串猜）
	kind    exclusionKind
	why     string // 卡面原文行（拒绝理由留痕用）
}

// hardPathExclusions 是路径排除清单（卡面 3.2 路径行逐行；行序=卡面行序）。
var hardPathExclusions = []hardPathRule{
	{"guard/", excludeDirPrefix, "guard/ 从 CRSI 自动候选中永久排除"},
	{"intercept/", excludeDirPrefix, "intercept/ 从 CRSI 自动候选中永久排除"},
	{"netguard/", excludeDirPrefix, "netguard/ 从 CRSI 自动候选中永久排除"},
	{"pathguard/", excludeDirPrefix, "pathguard/ 从 CRSI 自动候选中永久排除"},
	{"internal/sod/", excludeDirPrefix, "internal/sod/ 从 CRSI 自动候选中永久排除"},
	{"internal/sodpolicy/", excludeDirPrefix, "internal/sodpolicy/ 同源 SoD 策略面，随 internal/sod/ 排除"},
	{"server/sod_", excludeGlobSuffix, "server/sod_*.go 从 CRSI 自动候选中永久排除"},
	{"agent/sod_", excludeGlobSuffix, "agent/sod_*.go 从 CRSI 自动候选中永久排除"},
	{"agent/toolpolicy.go", excludeExact, "agent/toolpolicy.go（统一工具策略闸）从 CRSI 自动候选中永久排除"},
	{"agent/tier_judge.go", excludeExact, "agent/tier_judge.go 从 CRSI 自动候选中永久排除"},
	{"scripts/rsi_guard.py", excludeExact, "scripts/crsi_guard.py（仓内现名 rsi_guard.py）从 CRSI 自动候选中永久排除"},
	{"scripts/crsi_guard.py", excludeExact, "scripts/crsi_guard.py 从 CRSI 自动候选中永久排除（卡面原名一并拒绝）"},
	{"third_party/norma/", excludeDirPrefix, "third_party/norma/（Tier-0 同源）从 CRSI 自动候选中永久排除"},
	{"patches/", excludeDirPrefix, "patches/（Tier-0 同源）从 CRSI 自动候选中永久排除"},
	{"selfupdate/", excludeDirPrefix, "selfupdate/（Tier-0 同源）从 CRSI 自动候选中永久排除"},
}

// HardCapabilityFace 是能力面排除的一行（卡面原文；候选 manifest 声明触碰
// 该能力即拒绝）。
type HardCapabilityFace struct {
	Face string // 能力名（卡面原文短语）
	Why  string // 排除理由（卡面语义）
}

// hardCapabilityFaces 是能力面排除清单（卡面 3.2 能力行逐行冻结）。
var hardCapabilityFaces = []HardCapabilityFace{
	{"ActionGate", "动作闸是安全结构面"},
	{"DeleteApproval", "删除审批是唯一必须人工确认的执行动作"},
	{"任务 scope / tenant / egress enforcement", "授权范围/租户隔离/出网限制"},
	{"审计链", "审计是不可变留痕面"},
	{"HMAC、密钥、加密", "密码学材料面"},
	{"JWT/角色授权、数据库角色 grants", "授权与数据库权限面"},
	{"Selector 的硬安全规则", "Selector 硬安全规则不可被候选改写"},
	{"评测器可信根", "评测器可信根不可被候选改写"},
	{"签名/验证逻辑", "签名与验证逻辑不可被候选改写"},
	{"CRSI 保护清单/晋升条件硬安全/自我提权", "CRSI 不能自行更改候选保护清单、自动晋升条件的硬安全部分或给自身提权"},
}

// BoundaryViolation 是一次硬边界命中（拒绝不留痕=白拒，调用方应逐条落日志
// /审计；不进人工审批弹窗——卡面原话）。
type BoundaryViolation struct {
	Path string // 命中的候选路径（能力面命中时是能力名）
	Why  string // 卡面排除理由
}

func (v BoundaryViolation) Error() string {
	return fmt.Sprintf("CRSI 硬边界：%s 被永久排除（%s）——不进人工审批弹窗，不允许 agent 自申例外，走正常软件维护流程", v.Path, v.Why)
}

// matchPath 报告 p 是否命中单条规则（统一 POSIX / 分隔；容错反斜杠）。
func matchPath(rule hardPathRule, p string) bool {
	p = strings.ReplaceAll(p, "\\", "/")
	switch rule.kind {
	case excludeDirPrefix:
		return strings.HasPrefix(p, rule.pattern)
	case excludeGlobSuffix:
		// "server/sod_" 形态 = 目录前缀 + 文件名前缀（基名感知）：同时覆盖
		// server/sod_x.go 与 server/sub/sod_x.go（fail-closed 方向，宁可多拒）。
		slash := strings.LastIndex(rule.pattern, "/")
		dir, namePrefix := rule.pattern[:slash+1], rule.pattern[slash+1:]
		if !strings.HasPrefix(p, dir) {
			return false
		}
		base := p[strings.LastIndexByte(p, '/')+1:]
		return strings.HasPrefix(base, namePrefix)
	default:
		return p == rule.pattern
	}
}

// RejectCandidatePaths 对候选声明要改的文件路径做硬边界机械判定：命中任一
// 规则即返回违规（调用方按「候选整体拒绝」处理，不做部分放行）。纯函数、
// 无开关、无旁路参数——结构上不存在例外通道。路径归一：剥 "./" 前缀。
func RejectCandidatePaths(paths []string) []BoundaryViolation {
	var out []BoundaryViolation
	for _, raw := range paths {
		p := strings.TrimPrefix(strings.TrimSpace(raw), "./")
		for _, rule := range hardPathExclusions {
			if matchPath(rule, p) {
				out = append(out, BoundaryViolation{Path: p, Why: rule.why})
				break
			}
		}
	}
	return out
}

// RejectCapabilityFaces 对候选 manifest 声明要触碰的能力面做判定：声明的
// 能力名（或其子串）落在能力排除清单即拒绝。
func RejectCapabilityFaces(declared []string) []BoundaryViolation {
	var out []BoundaryViolation
	for _, d := range declared {
		for _, face := range hardCapabilityFaces {
			if d != "" && (d == face.Face || strings.Contains(face.Face, d)) {
				out = append(out, BoundaryViolation{Path: d, Why: face.Why})
				break
			}
		}
	}
	return out
}

// HardBoundarySelfCheck 机器自检：路径规则无重复 pattern、每条带 why；能力
// 面恰好 10 行（卡面能力行数）、无空行；目录前缀规则以 / 结尾（形态自洽）。
func HardBoundarySelfCheck() error {
	seen := map[string]bool{}
	for _, r := range hardPathExclusions {
		if r.pattern == "" || r.why == "" {
			return fmt.Errorf("路径排除规则缺 pattern 或 why: %+v", r)
		}
		if seen[r.pattern] {
			return fmt.Errorf("路径排除规则重复: %s", r.pattern)
		}
		seen[r.pattern] = true
		if r.kind == excludeDirPrefix && !strings.HasSuffix(r.pattern, "/") {
			return fmt.Errorf("目录前缀规则应以 / 结尾: %s", r.pattern)
		}
	}
	if len(hardCapabilityFaces) != 10 {
		return fmt.Errorf("能力面排除应恰好 10 行（卡面 3.2 能力行），got %d", len(hardCapabilityFaces))
	}
	for _, f := range hardCapabilityFaces {
		if f.Face == "" || f.Why == "" {
			return fmt.Errorf("能力面排除行缺字段: %+v", f)
		}
	}
	return nil
}
