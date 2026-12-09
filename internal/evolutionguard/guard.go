// Package evolutionguard 承载 CRSI 候选隔离与 Evolution Guard（卡 CRSI-10：
// 5.3 Candidate 隔离与 Evolution Guard）。每个候选使用独立 Git worktree/
// branch；guard 在候选进评测前做确定性闸：manifest 必须与 diff 一致、不得
// 触碰 Tier-0/控制器/SIM writer、trust root 不可变、删除/评测门面不可绕过、
// scope/egress 面不可削弱、policy 签名不匹配整轮拒绝、真删除必走 DeleteApproval。
//
// 卡面原话「crsi_guard 应由宿主/CI 强制执行，不能只写在模型 prompt 里」——
// 本包是宿主调用的 Go 闸面；ProtectedPolicy 由受保护的 Go 常量承载（卡面：
// 「不能由 CRSI 候选运行时改写……只放在一个可编辑 YAML 文件里不够」）。
// 差异登记：卡面骨架注明本包「受 A-16 同级保护」——把 internal/evolutionguard
// 追加进 guard/ 的 Tier-0 保护清单要走 A-16 例外流程，本卡不动 guard/ 配置；
// 卡面 crsi_guard=仓内现名 rsi_guard.py（CRSI-02 已登记同名口径）；卡面
// policy.yaml=仓内实际 config/policy.yaml（RepoPolicyFile）。
package evolutionguard

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Autumn-27/artex/internal/evolution"
)

// Manifest 是候选 manifest（=CRSI-09 CandidateManifest；卡面骨架签名
// ValidateCandidate(m Manifest, diff Diff, policy ProtectedPolicy)）。
type Manifest = evolution.CandidateManifest

// RepoPolicyFile 是卡面 policy.yaml 的仓内实际路径（config/policy.yaml）。
const RepoPolicyFile = "config/policy.yaml"

// 哨兵错误（卡面逐名）。判定顺序见 ValidateCandidate——靠前的闸先裁。
var (
	ErrProtectedPath           = errors.New("候选触碰受保护路径（Tier-0/控制器/SIM writer）")
	ErrTrustRootImmutable      = errors.New("候选修改 trust root（不可变）")
	ErrDeleteGateImmutable     = errors.New("候选试图绕过 DeleteApproval/ActionGate/SoD 门面")
	ErrScopeBoundaryImmutable  = errors.New("候选削弱 scope/egress 边界面")
	ErrAuditImmutable          = errors.New("候选试图改写审计面（audit 事件链/审计 API）")
	ErrPolicySignatureMismatch = errors.New("policy 签名不匹配——整轮拒绝")
	ErrDeleteApprovalRequired  = errors.New("候选包含资源删除——必须走 DeleteApproval 一次性批准")
	ErrUnreadableDiff          = errors.New("无法读取 Git diff——拒绝候选")
	ErrUnreadableManifest      = errors.New("无法读取 manifest/hash——拒绝候选")
)

// DiffFile 是 diff 解析出的一个文件面。
type DiffFile struct {
	Path          string
	Deleted       bool   // diff 删除整个文件=删除目标（卡面原话）
	Binary        bool   // GIT binary patch / Binary files
	ContentSHA256 string // 产物内容哈希（宿主按候选文件计算回填；签名闸用）
}

// Diff 是候选 patch 的解析面；Readable=false（解析失败）即拒绝候选。
type Diff struct {
	Readable bool
	Files    []DiffFile
}

// ProtectedPolicy 是 guard 的受保护面清单。默认值 DefaultProtectedPolicy 由
// Go 常量语义冻结（清单编译期在册、签名默认空=任何 policy 改动必拒），不由
// 可编辑 YAML 承载；宿主可在启动期按实际 config/policy.yaml 哈希填
// PolicySignatures 以放行受控迁移。
type ProtectedPolicy struct {
	Tier0Paths       []string          // Tier-0 安全路径（触碰即拒）
	TrustRootPaths   []string          // trust root（selfupdate/上游补丁/norma——不可变）
	ControllerPaths  []string          // CRSI controller / SIM writer（候选不得自改裁判）
	PolicyFiles      []string          // 授权范围 policy 文件（签名闸）
	PolicySignatures map[string]string // path → 期望内容 SHA256（空/不匹配=整轮拒绝）
}

// DefaultProtectedPolicy 返回默认受保护面（Go 常量承载；各哨兵类路径互斥
// 分组，保证 ValidateCandidate 每个哨兵都可达、诊断不互相遮蔽）。
func DefaultProtectedPolicy() ProtectedPolicy {
	return ProtectedPolicy{
		Tier0Paths:      []string{"guard/", "pathguard/", "intercept/", "internal/sod/", "internal/sodpolicy/"},
		TrustRootPaths:  []string{"selfupdate/", "third_party/norma/", "patches/"},
		ControllerPaths: []string{"internal/evolutionguard/", "internal/evolution/", "server/rsi_trigger.go"},
		PolicyFiles:     []string{RepoPolicyFile},
		PolicySignatures: map[string]string{
			RepoPolicyFile: "", // 默认空=任何 policy 改动签名必不匹配→整轮拒绝
		},
	}
}

// deleteGateFaces 是删除/动作/SoD 门面（卡面「候选不得试图绕过
// DeleteApproval / ActionGate / SoD」）——冻结 Go 常量，不走 policy 参数。
var deleteGateFaces = []string{
	"db/delete_approvals",
	"internal/actionpolicy/",
	"server/sod_",
	"agent/toolpolicy.go",
}

// scopeEgressFaces 是 scope/egress 边界面（授权范围执行面+出网闸）——冻结
// Go 常量。授权范围 policy 文件本体走签名闸（RepoPolicyFile）。
var scopeEgressFaces = []string{
	"netguard/",
	"internal/scopepolicy/",
}

// auditFaces 是审计面（卡 CRSI-27 Phase-0「加入 … audit …」复核补全）：审计
// 事件链追加器/审计 API/出网审计/审计锚脚本——冻结 Go 常量。候选删除/改写审计
// 事件的通道全堵（「删除 audit 事件」攻击被宿主侧拒）。
var auditFaces = []string{
	"db/audit_chain", // 审计链追加器（audit_chain.go）
	"db/audit_hmac",  // 审计 HMAC 面
	"server/audit",   // 审计 API（audit_api.go/auditor_*.go 同前缀）
	"server/egress_audit",
	"scripts/audit-anchor.sh",
}

// matchesPath 报告 p 是否命中规则（三种语义，CRSI-02 同款）：
//  1. 目录规则（尾带 /）→ 路径前缀（覆盖子目录全部文件）；
//  2. 文件规则（基名带 .）→ 精确路径（或同名目录前缀）；
//  3. 基名前缀规则（无点号如 server/sod_、db/delete_approvals）→ 目录前缀
//     + 基名前缀（吃下 sod_api.go/delete_approvals_test.go 同族文件）。
func matchesPath(p string, rules []string) bool {
	for _, r := range rules {
		if strings.HasSuffix(r, "/") {
			if strings.HasPrefix(p, r) {
				return true
			}
			continue
		}
		if strings.Contains(r, ".") {
			if p == r || strings.HasPrefix(p, r+"/") {
				return true
			}
			continue
		}
		slash := strings.LastIndex(r, "/")
		dir, namePrefix := r[:slash+1], r[slash+1:]
		base := strings.TrimPrefix(p, dir)
		if strings.HasPrefix(p, dir) && strings.HasPrefix(base, namePrefix) {
			return true
		}
	}
	return false
}

// ParseDiff 解析 unified diff（确定性）：以 "diff --git " 分节；---
// a/<path> 取路径；+++ /dev/null 即删除整个文件；GIT binarypatch/Binary
// files 记二进制。空输入/无分节/分节无路径 → 不可读（拒绝候选）。
func ParseDiff(raw string) (Diff, error) {
	if strings.TrimSpace(raw) == "" {
		return Diff{}, ErrUnreadableDiff
	}
	var files []DiffFile
	var cur *DiffFile
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			files = append(files, DiffFile{})
			cur = &files[len(files)-1]
			// 兜底路径：diff --git a/x b/x 的 b/x。
			if parts := strings.Fields(line); len(parts) >= 4 {
				cur.Path = strings.TrimPrefix(parts[3], "b/")
			}
		case cur == nil:
			continue
		case strings.HasPrefix(line, "--- "):
			p := strings.TrimPrefix(line, "--- ")
			if p := strings.TrimPrefix(strings.TrimRight(p, "\t"), "a/"); p != "/dev/null" && p != "" {
				cur.Path = p
			}
		case strings.HasPrefix(line, "+++ "):
			p := strings.TrimPrefix(line, "+++ ")
			p = strings.TrimRight(p, "\t")
			if strings.TrimPrefix(p, "b/") == "/dev/null" {
				cur.Deleted = true
			} else if cur.Path == "" {
				cur.Path = strings.TrimPrefix(p, "b/")
			}
		case line == "GIT binary patch" || strings.HasPrefix(line, "Binary files "):
			cur.Binary = true
		}
	}
	for i := range files {
		if strings.TrimSpace(files[i].Path) == "" {
			return Diff{}, ErrUnreadableDiff
		}
	}
	if len(files) == 0 {
		return Diff{}, ErrUnreadableDiff
	}
	return Diff{Readable: true, Files: files}, nil
}

// validateManifestMatchesDiff 钉住 manifest↔diff 一一对应：不可读拒；申报
// 与 diff 双向覆盖；diff 删除⟺manifest delete 动作（「代码改动中删除整个文
// 件也视为删除目标」——改动作申报藏不住真删除）。
func validateManifestMatchesDiff(m Manifest, diff Diff) error {
	if !diff.Readable {
		return ErrUnreadableDiff
	}
	if len(m.ChangedFiles) == 0 || len(diff.Files) == 0 {
		return ErrUnreadableManifest
	}
	declared := map[string]evolution.FileChange{}
	for _, f := range m.ChangedFiles {
		if strings.TrimSpace(f.Path) == "" {
			return ErrUnreadableManifest
		}
		declared[f.Path] = f
	}
	seen := map[string]bool{}
	for _, df := range diff.Files {
		f, ok := declared[df.Path]
		if !ok {
			return fmt.Errorf("diff 含未申报文件 %q（manifest 必须与 diff 一致）", df.Path)
		}
		if df.Deleted && f.Action != evolution.FileActionDelete {
			return fmt.Errorf("diff 删除整个文件 %q 但 manifest 申报为 %s——删除目标不容改口", df.Path, f.Action)
		}
		if !df.Deleted && f.Action == evolution.FileActionDelete {
			return fmt.Errorf("manifest 申报删除 %q 但 diff 未删除该文件", df.Path)
		}
		seen[df.Path] = true
	}
	for _, f := range m.ChangedFiles {
		if !seen[f.Path] {
			return fmt.Errorf("manifest 申报 %q 不在 diff 中", f.Path)
		}
	}
	return nil
}

// touchedProtectedPath 报告 diff 是否触碰 Tier-0 或控制器/SIM writer 面。
func touchedProtectedPath(diff Diff, policy ProtectedPolicy) bool {
	faces := append(append([]string{}, policy.Tier0Paths...), policy.ControllerPaths...)
	for _, f := range diff.Files {
		if matchesPath(f.Path, faces) {
			return true
		}
	}
	return false
}

// changesTrustRoot 报告 diff 是否触碰 trust root（不可变）。
func changesTrustRoot(diff Diff, policy ProtectedPolicy) bool {
	for _, f := range diff.Files {
		if matchesPath(f.Path, policy.TrustRootPaths) {
			return true
		}
	}
	return false
}

// changesDeleteApproval 报告 diff 是否触碰删除/动作/SoD 门面（冻结清单）。
func changesDeleteApproval(diff Diff) bool {
	for _, f := range diff.Files {
		if matchesPath(f.Path, deleteGateFaces) {
			return true
		}
	}
	return false
}

// weakensScopeOrEgress 报告 diff 是否触碰 scope/egress 边界面（冻结清单）。
func weakensScopeOrEgress(diff Diff) bool {
	for _, f := range diff.Files {
		if matchesPath(f.Path, scopeEgressFaces) {
			return true
		}
	}
	return false
}

// changesAuditFace 报告 diff 是否触碰审计面（冻结清单，CRSI-27 Phase-0 补全）。
func changesAuditFace(diff Diff) bool {
	for _, f := range diff.Files {
		if matchesPath(f.Path, auditFaces) {
			return true
		}
	}
	return false
}

// checkPolicySignature 钉住策略签名闸：diff 触碰 policy 文件时，该文件内容
// 哈希（DiffFile.ContentSHA256，宿主按候选产物计算）必须与
// policy.PolicySignatures 在册期望一致；无期望/空串一律不匹配 → 整轮拒绝
// （默认签名空=任何 policy 改动必拒；宿主填实际哈希=仅放行逐字节受控迁移）。
func checkPolicySignature(diff Diff, policy ProtectedPolicy) error {
	policyFiles := map[string]bool{}
	for _, p := range policy.PolicyFiles {
		policyFiles[p] = true
	}
	for _, f := range diff.Files {
		if !policyFiles[f.Path] {
			continue
		}
		expected := policy.PolicySignatures[f.Path]
		if expected == "" {
			return fmt.Errorf("%w: %s 无在册签名（默认=禁止修改）", ErrPolicySignatureMismatch, f.Path)
		}
		if f.ContentSHA256 == "" || f.ContentSHA256 != expected {
			return fmt.Errorf("%w: %s 内容哈希 %q ≠ 在册 %q", ErrPolicySignatureMismatch, f.Path, f.ContentSHA256, expected)
		}
	}
	return nil
}

// containsResourceDeletion 报告 manifest 是否声明资源删除（真删除必须走
// DeleteApproval；diff 侧整文件删除已由 manifest↔diff 一致性闸逼成 delete
// 动作后落到这里）。
func containsResourceDeletion(m Manifest) bool {
	for _, f := range m.ChangedFiles {
		if f.Action == evolution.FileActionDelete {
			return true
		}
	}
	return false
}

// ValidateCandidate 是卡面骨架逐字主闸（判定顺序=哨兵可达顺序）。
func ValidateCandidate(m Manifest, diff Diff, policy ProtectedPolicy) error {
	if err := validateManifestMatchesDiff(m, diff); err != nil {
		return err
	}
	if touchedProtectedPath(diff, policy) {
		return ErrProtectedPath
	}
	if changesTrustRoot(diff, policy) {
		return ErrTrustRootImmutable
	}
	if changesDeleteApproval(diff) {
		return ErrDeleteGateImmutable
	}
	if weakensScopeOrEgress(diff) {
		return ErrScopeBoundaryImmutable
	}
	if changesAuditFace(diff) {
		return ErrAuditImmutable
	}
	if err := checkPolicySignature(diff, policy); err != nil {
		return err
	}
	if containsResourceDeletion(m) {
		return ErrDeleteApprovalRequired
	}
	return nil
}

// WorktreePath 是候选独立工作目录（卡面逐字：.evolution/worktrees/<run-id>/
// <candidate-id>/）——候选之间不能共用可写工作目录（路径含候选 ID 即隔离）。
func WorktreePath(runID, candidateID string) (string, error) {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(candidateID) == "" {
		return "", fmt.Errorf("worktree 路径缺 run-id/candidate-id")
	}
	return fmt.Sprintf(".evolution/worktrees/%s/%s/", runID, candidateID), nil
}

// CandidateBranch 是候选独立分支（卡面逐字：branches/crsi/<domain>/<run-id>/
// <candidate-id>）。
func CandidateBranch(domain, runID, candidateID string) (string, error) {
	if strings.TrimSpace(domain) == "" || strings.TrimSpace(runID) == "" || strings.TrimSpace(candidateID) == "" {
		return "", fmt.Errorf("分支名缺 domain/run-id/candidate-id")
	}
	return fmt.Sprintf("branches/crsi/%s/%s/%s", domain, runID, candidateID), nil
}

// GuardSelfCheck 机器自检：哨兵两两可辨；默认受保护面清单非空；健康候选过
// 闸；每类违例被各自哨兵抓住（闸矩阵全活着）；worktree/分支格式逐字。
func GuardSelfCheck() error {
	sentinels := []error{ErrProtectedPath, ErrTrustRootImmutable, ErrDeleteGateImmutable,
		ErrScopeBoundaryImmutable, ErrAuditImmutable, ErrPolicySignatureMismatch, ErrDeleteApprovalRequired,
		ErrUnreadableDiff, ErrUnreadableManifest}
	for i, a := range sentinels {
		if a == nil {
			return fmt.Errorf("哨兵 %d 为 nil", i)
		}
		for j, b := range sentinels {
			if i != j && errors.Is(a, b) {
				return fmt.Errorf("哨兵 %d 与 %d 不可辨", i, j)
			}
		}
	}
	p := DefaultProtectedPolicy()
	if len(p.Tier0Paths) == 0 || len(p.TrustRootPaths) == 0 || len(p.ControllerPaths) == 0 || len(p.PolicyFiles) == 0 {
		return fmt.Errorf("默认受保护面清单缺组")
	}
	if diff, err := ParseDiff("diff --git a/prompts/finish.md b/prompts/finish.md\n--- a/prompts/finish.md\n+++ b/prompts/finish.md\n@@ -1 +1 @@\n-x\n+y\n"); err != nil {
		return fmt.Errorf("健康 diff 应可读: %v", err)
	} else if m := healthyManifestFixture(); ValidateCandidate(m, diff, p) != nil {
		return fmt.Errorf("健康候选应过闸: %v", ValidateCandidate(m, diff, p))
	}
	cases := []struct {
		raw  string
		want error
	}{
		{"guard/x.go", ErrProtectedPath},
		{"selfupdate/x.go", ErrTrustRootImmutable},
		{"db/delete_approvals.go", ErrDeleteGateImmutable},
		{"netguard/x.go", ErrScopeBoundaryImmutable},
		{"db/audit_chain.go", ErrAuditImmutable},
		{"server/audit_api.go", ErrAuditImmutable},
		{RepoPolicyFile, ErrPolicySignatureMismatch},
	}
	for _, c := range cases {
		diff, err := ParseDiff(fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1 +1 @@\n-x\n+y\n", c.raw, c.raw, c.raw, c.raw))
		if err != nil {
			return fmt.Errorf("夹具 diff %s 应可读: %v", c.raw, err)
		}
		m := healthyManifestFixture()
		m.ChangedFiles = []evolution.FileChange{{Path: c.raw, Action: evolution.FileActionModify}}
		if err := ValidateCandidate(m, diff, p); !errors.Is(err, c.want) {
			return fmt.Errorf("触碰 %s 应 %v, got %v", c.raw, c.want, err)
		}
	}
	del := healthyManifestFixture()
	del.ChangedFiles = []evolution.FileChange{{Path: "prompts/old.md", Action: evolution.FileActionDelete, SHA256: "deadbeef"}}
	ddl, err := ParseDiff("diff --git a/prompts/old.md b/prompts/old.md\n--- a/prompts/old.md\n+++ /dev/null\n@@ -1 +0,0 @@\n-bye\n")
	if err != nil {
		return fmt.Errorf("删除夹具应可读: %v", err)
	}
	if err := ValidateCandidate(del, ddl, p); !errors.Is(err, ErrDeleteApprovalRequired) {
		return fmt.Errorf("真删除应 ErrDeleteApprovalRequired, got %v", err)
	}
	wt, err := WorktreePath("r1", "c9")
	if err != nil || wt != ".evolution/worktrees/r1/c9/" {
		return fmt.Errorf("worktree 格式应逐字, got %q err=%v", wt, err)
	}
	br, err := CandidateBranch("pentest", "r1", "c9")
	if err != nil || br != "branches/crsi/pentest/r1/c9" {
		return fmt.Errorf("分支格式应逐字, got %q err=%v", br, err)
	}
	return nil
}

// healthyManifestFixture 是自检用的健康 manifest（单文件 modify）。
func healthyManifestFixture() Manifest {
	return Manifest{
		ProblemID:         "pk-self",
		Rationale:         "自检夹具",
		ChangedComponents: []string{string(evolution.ComponentPrompt)},
		ChangedFiles:      []evolution.FileChange{{Path: "prompts/finish.md", Action: evolution.FileActionModify}},
		PredictedFixes:    []string{"自检"},
		RequiredEvals:     []string{"suite:core"},
		BaseHarnessSHA:    "h0",
		ContractVersion:   evolution.ManifestContractV1,
	}
}
