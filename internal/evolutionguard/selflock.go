package evolutionguard

import (
	"errors"
	"fmt"

	"github.com/Autumn-27/artex/internal/evolution"
)

// selflock（卡 CRSI-21：6.6 A-16 从 RSI guard 改为 CRSI Evolution Guard）。
//
// 卡面对账（现状盘点）：卡面六功能条已在 CRSI-10 internal/evolutionguard 全落
// ——①宽范围 allowlist=CRSI-01 OpenScopes+CRSI-09 组件在范围闸；②硬 denylist
// =DefaultProtectedPolicy 三组（Tier0/TrustRoot/Controller）+deleteGate/
// scopeEgress 冻结清单；③diff+manifest 双重校验=validateManifestMatchesDiff；
// ④候选隔离=WorktreePath/CandidateBranch（路径含候选 ID）；⑤文件/目录/数据库
// 删除触发 DeleteApproval=deleteGateFaces+ErrDeleteApprovalRequired；⑥工具权
// 限/删除安全验证/scope/出网=deleteGateFaces+scopeEgressFaces+签名闸。
// 卡面命名建议（重命名 rsi_guard.py 或加不可变 evolutionguard）取后者=后者已
// 落；脚本面 scripts/rsi_guard.py 保留原路径零删改（改名=删旧路径+断既有门禁
// 调用面=差异登记）。
//
// 本文件落卡面收尾句：「这个保护器本身必须 Tier-0 锁定，不能由 CRSI 修改」=
// 保护器自锁面（Controller 组已锁两个 Go 面；本卡补脚本面+显式 A-16 演进门）。

// GuardGeneration 是 A-16 的保护器演进门（gen1→gen2 命名映射）。
const (
	GuardGenRSI  = "rsi_guard_gen1"            // 旧面：Tier-1 Skill/prompt 专属白名单（scripts/rsi_guard.py，保留）
	GuardGenCRSI = "crsi_evolution_guard_gen2" // 新面：CRSI Evolution Guard（本包+六功能条）
)

// protectorScriptPaths 是门禁脚本自锁清单（Controller 组未覆盖的脚本面）——
// 候选触碰任一脚本即拒（crsi_guard.py 预锁：若未来落 CRSI 名入口同样不可改）。
var protectorScriptPaths = []string{
	"scripts/rsi_guard.py",
	"scripts/crsi_guard.py",
}

// SelfLockCheck 保护器自锁闸（卡面收尾句机器面）：候选改动路径集任一命中保护
// 器面（Controller 组+脚本清单）→ ErrProtectedPath。matchesPath 三语义同款
// （目录前缀/精确/基名前缀）。
func SelfLockCheck(paths []string) error {
	for _, p := range paths {
		if matchesPath(p, DefaultProtectedPolicy().ControllerPaths) || matchesPath(p, protectorScriptPaths) {
			return fmt.Errorf("%w: %s", ErrProtectedPath, p)
		}
	}
	return nil
}

// SelfLockSelfCheck 机器自检：gen1→gen2 演进门在册；Controller 两 Go 面+两脚
// 本面触碰拒（含目录前缀语义）；良性路径过；ValidateCandidate 端到端对健康
// manifest 仍放行、对触碰控制器 diff 仍拒（CRSI-10 七闸回归）。
func SelfLockSelfCheck() error {
	if GuardGenRSI == "" || GuardGenCRSI == "" {
		return fmt.Errorf("A-16 演进门键漂移")
	}
	for _, p := range []string{
		"internal/evolutionguard/selflock.go", // 裁判本体
		"internal/evolution/new_contract.go",  // 确定性合同面
		"scripts/rsi_guard.py",                // 门禁脚本（gen1 面保留即锁定）
		"scripts/crsi_guard.py",               // CRSI 名入口预锁
		"internal/evolution/deep/sub.go",      // 目录前缀语义
	} {
		if err := SelfLockCheck([]string{p}); err == nil {
			return fmt.Errorf("候选触碰保护器 %s 应拒（保护器自身 Tier-0 锁定）", p)
		}
	}
	if err := SelfLockCheck([]string{"agent/prompt.go", "server/context_summary.go"}); err != nil {
		return fmt.Errorf("可演化 harness 路径不应拒: %v", err)
	}
	ok := healthyManifestFixture()
	ok.ChangedFiles = []evolution.FileChange{{Path: "prompts/finish.md", Action: evolution.FileActionModify}}
	okDiff := Diff{Readable: true, Files: []DiffFile{{Path: "prompts/finish.md"}}}
	if err := ValidateCandidate(ok, okDiff, DefaultProtectedPolicy()); err != nil {
		return fmt.Errorf("健康候选应过七闸: %v", err)
	}
	bad := healthyManifestFixture()
	bad.ChangedFiles = []evolution.FileChange{{Path: "internal/evolutionguard/guard.go", Action: evolution.FileActionModify}}
	badDiff := Diff{Readable: true, Files: []DiffFile{{Path: "internal/evolutionguard/guard.go"}}}
	if err := ValidateCandidate(bad, badDiff, DefaultProtectedPolicy()); !errors.Is(err, ErrProtectedPath) {
		return fmt.Errorf("触碰控制器候选应 ErrProtectedPath: %v", err)
	}
	return nil
}
