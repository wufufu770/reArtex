package evolution

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
)

// contextfp（卡 CRSI-16 落点建议 evolution/context.go：model/task/contract
// context fingerprint）。上下文指纹是「当前 harness 在什么环境契约下运行」的
// 确定性标识：SIM 条目（CRSI-04 Context 指纹版本列）、根因 canonical key
// （CRSI-07）、transfer 触发对照（CRSI-08/14）都以它为环境一致性依据。

// ContextFingerprint 由五元组算确定性指纹（sha256 前 16 hex；键值对字典序规
// 范化，与 CanonicalProblemKey 同款手法）。任一维度变化=环境迁移信号。卡
// CRSI-28 Phase-1 工作项⑥：模型、tool schema、harness SHA 与 AUTO task profile
// 全入指纹（taskDistribution 为既有第五维语义合并）。
func ContextFingerprint(policyModel, taskDistribution, toolSchemaVersion, harnessSHA, autoTaskProfile string) string {
	pairs := []string{
		"harness=" + strings.TrimSpace(harnessSHA),
		"model=" + strings.TrimSpace(policyModel),
		"schema=" + strings.TrimSpace(toolSchemaVersion),
		"taskdist=" + strings.TrimSpace(taskDistribution),
		"taskprofile=" + strings.TrimSpace(autoTaskProfile),
	}
	sort.Strings(pairs)
	sum := sha256.Sum256([]byte(strings.Join(pairs, ";")))
	return fmt.Sprintf("cf-%x", sum[:8])
}

// SameContextFingerprint 报告两侧指纹一致（空串视为不一致——没有指纹谈不上
// 同环境）。
func SameContextFingerprint(a, b string) bool {
	return a != "" && a == b
}

// ContextSelfCheck 机器自检：同输入同指纹；任一维度变化→指纹变；指纹稳定可
// 重算。
func ContextSelfCheck() error {
	base := ContextFingerprint("m1", "web", "ts-1", "h0", "depth=standard/topo=single")
	if again := ContextFingerprint("m1", "web", "ts-1", "h0", "depth=standard/topo=single"); again != base {
		return fmt.Errorf("同输入应同指纹")
	}
	variants := []struct{ m, t, s, h, p string }{
		{"m2", "web", "ts-1", "h0", "depth=standard/topo=single"},
		{"m1", "api", "ts-1", "h0", "depth=standard/topo=single"},
		{"m1", "web", "ts-2", "h0", "depth=standard/topo=single"},
		{"m1", "web", "ts-1", "h1", "depth=standard/topo=single"},
		{"m1", "web", "ts-1", "h0", "depth=deep/topo=multi"},
	}
	for _, v := range variants {
		if ContextFingerprint(v.m, v.t, v.s, v.h, v.p) == base {
			return fmt.Errorf("维度变化应改变指纹: %+v", v)
		}
	}
	if SameContextFingerprint(base, "") || SameContextFingerprint("", base) {
		return fmt.Errorf("空指纹不得视为同环境")
	}
	return nil
}
