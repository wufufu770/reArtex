package db

// P1-12 / P1-13：架构 1.6 旧语义开关的单一真相源（默认关闭，非法值 fail-closed）。
//
// 为什么要有这个开关：架构 1.6（0.18.522）把 token_budgets 从「只告警不拦截」
// 收紧为任务级硬预扣，并把群组预算切成 90% 常规执行池 + 10% 终态收尾缓冲；
// 存量部署上线前若需要平滑过渡，可显式打开本开关回到 0.18.522 之前的口径。
//
// 生效规则（严格、确定性）：
//   - env ARTEX_LEGACY_BUDGET_WARN_ONLY 与 settings['legacy_budget_warn_only']
//     仅接受 1/true（开启）或 0/false/空串（关闭/未配置），大小写与首尾空白不敏感；
//     其余取值一律非法 ⇒ fail-closed 到新语义（关闭旧语义）。
//   - 两者都未显式配置 ⇒ 关闭（默认保持架构 1.6 硬拦截 + 90%/10% 池划分）。
//   - 只有一侧显式配置时取该侧值；两侧都显式配置时要求同时为 true
//     （任一显式 false 关闭旧语义）；env 非法时锁死关闭，settings 不得越权放宽。
//
// 读取路径：*DB 方法每次现读 settings（支持热更新）；纯函数（FinalizationBuffer /
// BudgetThresholdLevels / ExpansionFreezeFloor 等无 *DB 入口）读 env + 装配期快照
// （installQuotaGate 调用 InitLegacyBudgetWarnOnly 刷新）。快照内记录 env 值，
// env 变化时自动忽略旧 settings 快照，防止切换环境时残留旧配置。
//
// 本文件不写 audit_events / audit_anchors，默认档位不改动任何 fail-closed 判定。

import (
	"log"
	"os"
	"strings"
	"sync/atomic"
)

const (
	// LegacyBudgetWarnOnlyEnvKey 是显式恢复旧预算语义的环境变量键。
	LegacyBudgetWarnOnlyEnvKey = "ARTEX_LEGACY_BUDGET_WARN_ONLY"
	// LegacyBudgetWarnOnlySettingKey 是对应的 settings 键（与 env 共同收口）。
	LegacyBudgetWarnOnlySettingKey = "legacy_budget_warn_only"
)

type legacyBudgetWarnOnlySnapshot struct {
	envVal, settingVal string
	envOK, settingOK   bool
}

var legacyBudgetWarnOnlyState atomic.Value
var legacyBudgetWarnOnlySnapshotSeq atomic.Uint64

// parseLegacyBudgetBool 严格解析旧语义开关；空串视同未配置，非法值返回 ok=false。
func parseLegacyBudgetBool(raw string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true":
		return true, true
	case "0", "false", "":
		return false, true
	default:
		return false, false
	}
}

// ResolveLegacyBudgetWarnOnly 是旧语义开关的纯函数求解本体（单一口径）。
// 任何非法值、缺省或显式 false 都返回 false（fail-closed 到架构 1.6 新语义）。
func ResolveLegacyBudgetWarnOnly(settingVal string, settingOK bool, envVal string, envOK bool) bool {
	envSet, envOn := false, false
	if envOK && strings.TrimSpace(envVal) != "" {
		v, ok := parseLegacyBudgetBool(envVal)
		if !ok {
			return false
		}
		envSet, envOn = true, v
	}
	setSet, setOn := false, false
	if settingOK && strings.TrimSpace(settingVal) != "" {
		v, ok := parseLegacyBudgetBool(settingVal)
		if !ok {
			return false
		}
		setSet, setOn = true, v
	}
	switch {
	case !envSet && !setSet:
		return false
	case envSet && setSet:
		return envOn && setOn
	case envSet:
		return envOn
	default:
		return setOn
	}
}

// LegacyBudgetWarnOnly 供无 *DB 的纯函数读取当前开关（env + 装配期 settings 快照）。
func LegacyBudgetWarnOnly() bool {
	envVal, envOK := os.LookupEnv(LegacyBudgetWarnOnlyEnvKey)
	snap, _ := legacyBudgetWarnOnlyState.Load().(legacyBudgetWarnOnlySnapshot)
	settingOK := snap.settingOK
	if snap.envVal != envVal || snap.envOK != envOK {
		settingOK = false // env 已切换：旧 settings 快照失效，不跨环境泄漏
	}
	return ResolveLegacyBudgetWarnOnly(snap.settingVal, settingOK, envVal, envOK)
}

// LegacyBudgetWarnOnly 现读 env + settings 求当前开关，并同步刷新纯函数快照。
// 读 settings 失败一律 fail-closed 到新语义（false）。
var legacyBudgetWarnOnlyReadSeq atomic.Uint64

func (d *DB) LegacyBudgetWarnOnly() bool {
	envVal, envOK := os.LookupEnv(LegacyBudgetWarnOnlyEnvKey)
	var settingVal string
	var settingOK bool
	if d != nil {
		val, ok, err := d.GetSetting(LegacyBudgetWarnOnlySettingKey)
		if err != nil {
			log.Printf("[budget] 读旧语义开关 settings 失败（fail-closed 到新语义）: %v", err)
		} else {
			settingVal, settingOK = val, ok
		}
	}
	// 单调读序号：并发慢读不得用旧值覆盖较新的纯函数快照。
	seq := legacyBudgetWarnOnlyReadSeq.Add(1)
	if seq >= legacyBudgetWarnOnlySnapshotSeq.Load() {
		legacyBudgetWarnOnlySnapshotSeq.Store(seq)
		legacyBudgetWarnOnlyState.Store(legacyBudgetWarnOnlySnapshot{
			envVal: envVal, envOK: envOK, settingVal: settingVal, settingOK: settingOK,
		})
	}
	return ResolveLegacyBudgetWarnOnly(settingVal, settingOK, envVal, envOK)
}

// RefreshLegacyBudgetWarnOnly 刷新启动/装配期快照（d==nil 时按 env 重置快照）。
func RefreshLegacyBudgetWarnOnly(d *DB) bool {
	if d == nil {
		envVal, envOK := os.LookupEnv(LegacyBudgetWarnOnlyEnvKey)
		seq := legacyBudgetWarnOnlyReadSeq.Add(1)
		if seq >= legacyBudgetWarnOnlySnapshotSeq.Load() {
			legacyBudgetWarnOnlySnapshotSeq.Store(seq)
			legacyBudgetWarnOnlyState.Store(legacyBudgetWarnOnlySnapshot{envVal: envVal, envOK: envOK})
		}
		return LegacyBudgetWarnOnly()
	}
	return d.LegacyBudgetWarnOnly()
}

// InitLegacyBudgetWarnOnly 是启动期快照入口（与 InitExpansionTier 同形态）。
func InitLegacyBudgetWarnOnly(d *DB) bool { return RefreshLegacyBudgetWarnOnly(d) }
