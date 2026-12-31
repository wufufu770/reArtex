package server

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"

	"github.com/Autumn-27/artex/db"
)

// ── settings 通用热改面（灵活#2）──────────────────────────────────────────
//
// 改造前 PUT /api/settings 的热改面是一个写死的匿名结构体：新增一个可热改的
// 设置项要同时改三处（结构体字段 + 一段手写 if 分支 + 回显 payload），而仓里
// 「每次现读 settings」的可热改键有几十个（见各 *SettingKey 常量），其中大部分
// 只能改库、进不了热改面。
//
// 但**不能**因此改成「任意 settings 键都能通过这个接口写」：settings 表里同时
// 存着 SoD 合并闸模式、情报源白名单、出网端口、扩展闸档位、去重闸、拦截/判官
// 配置、认证口令哈希与各种 seed/flag 标记。docs/SECURITY-HARDENING.md 明确把
// 「DB 规则本身可被持 JWT 者热改」列为攻击面前提——一个通用 KV 写接口会把这些
// 全部摊到同一个端点上。
//
// 所以这里是**两张表**：
//   - hotSettingAllowlist：确认安全、且已核实读取格式的键，走通用写入路径；
//     加键只需加一条表项（+ 核实读取点格式），不再改结构体与手写分支。
//   - hotSettingDenied：确实存在于 settings、但**不得**经本接口写的键。改造前
//     它们与未知键一样被 encoding/json 静默忽略并返回 200——调用方会以为改成了。
//     现在显式 400 并给出理由与正确入口。
//
// 未知键（既不在结构体、也不在两张表里）沿用既有行为：静默忽略。刻意不做
// DisallowUnknownFields——前端 Settings 类型含只读回显位（brave_key_set 等），
// 整体回传时未知键拒绝会打断既有客户端。

// hotSettingKind 是通用热改面支持的值类型。
type hotSettingKind int

const (
	hotSettingBool hotSettingKind = iota
	hotSettingInt
)

// hotSettingSpec 声明一个可经通用热改面写入的键。
//
// Min/Max 只对 hotSettingInt 生效，且与读取点的夹取口径对齐——写进去一个读取
// 点会夹取掉的越界值，等于让调用方以为设成了实际没生效。
type hotSettingSpec struct {
	Key         string
	Kind        hotSettingKind
	Min, Max    int
	Description string
}

// hotSettingAllowlist 是通用热改面的白名单（每一项的读取点格式都已核实）。
var hotSettingAllowlist = map[string]hotSettingSpec{
	settingSodReviewTtlHours: {
		Key: settingSodReviewTtlHours, Kind: hotSettingInt, Min: 1, Max: 24 * 365,
		Description: "对抗复核 needs_review 过期 TTL（小时）；读取点 server/scheduler.go GetInt(默认 24，<1 夹到 1)",
	},
	settingCacheMessages: {
		Key: settingCacheMessages, Kind: hotSettingBool,
		Description: "消息尾 cache_control 断点开关；读取点 server/llmretry.go GetBool(默认 false)",
	},
	settingCrossTaskReference: {
		Key: settingCrossTaskReference, Kind: hotSettingBool,
		Description: "同目标跨任务参考段注入开关；读取点 server/situation.go GetBool(默认 true)",
	},
	settingLegacyAutoAccept: {
		Key: settingLegacyAutoAccept, Kind: hotSettingBool,
		Description: "fingerprint_summary 直接 accepted 入池；读取点 server/legacy.go GetBool(默认 false)",
	},
	settingAutoScaling: {
		Key: settingAutoScaling, Kind: hotSettingBool,
		Description: "执行档位自动伸缩；读取点 server/execution_profile_api.go GetBool(默认 false)",
	},
	SupervisorEnabledSettingKey: {
		Key: SupervisorEnabledSettingKey, Kind: hotSettingBool,
		Description: "任务监督器事件消费开关；读取点 server/manager.go EqualFold(value,\"true\")(默认关)",
	},
	StagnationPauseRoundsSettingKey: {
		Key: StagnationPauseRoundsSettingKey, Kind: hotSettingInt,
		Min: minStagnationPauseRounds, Max: maxStagnationPauseRounds,
		Description: "无进展暂停轮数阈值；读取点 readBoundedIntSetting 夹取到 [min,max]，越界会被夹取",
	},
	StagnationPauseMinutesSettingKey: {
		Key: StagnationPauseMinutesSettingKey, Kind: hotSettingInt,
		Min: minStagnationPauseMinutes, Max: maxStagnationPauseMinutes,
		Description: "无进展暂停分钟阈值；读取点 readBoundedIntSetting 夹取到 [min,max]，越界会被夹取",
	},
	TaskBudgetTokensSettingKey: {
		Key: TaskBudgetTokensSettingKey, Kind: hotSettingInt, Min: 0, Max: 1 << 40,
		Description: "单任务 token 预算近似阈值；读取点要求 >0 才生效，0 = 关闭该近似闸",
	},
	TierGuardSettingKey: {
		Key: TierGuardSettingKey, Kind: hotSettingBool,
		Description: "Tier 闸灰度开关；读取点 server/tier_guard.go 严格等于 \"true\"（默认关，本次不改变默认值）",
	},
}

// hotSettingDenied 是「存在于 settings 但不得经本接口写」的键 → 拒绝理由。
//
// 判据（三者之一即入表）：读取点属 Tier-0 治理面；它是安全闸/门禁的开关位；
// 它已有带校验或审计的专用写入口。
var hotSettingDenied = map[string]string{
	"sod.merged_gate":                       "SoD 合并闸模式（Tier-0 治理面）：请走 SoD 治理接口，读失败必须 fail-closed",
	"sod.intel_sources":                     "SoD 情报源白名单（Tier-0 治理面）：请走 SoD 治理接口",
	"sod.auditor_fail_action":               "判官失败处置（安全不变量）：启用 retry_pass_lowrisk 还需 sod.auditor_lowrisk_pass_confirmed",
	"sod.auditor_lowrisk_pass_confirmed":    "判官低风险放行确认位（安全不变量）",
	"sod_credential_tools":                  "凭据工具面（Tier-0 治理面）",
	"sod_categories_version":                "SoD 分类版本标记（内部一致性位，写它会破坏 seed 幂等）",
	"egress_allowed_ports":                  "出网端口白名单（Tier-0 出网治理）：请走出网治理接口",
	"arch32_expansion_tier":                 "扩展闸档位：请走扩展闸专用接口（含 HardCap/GlobalFrozen 判定）",
	"arch32_validation_worker_enabled":      "验证 worker 开关：请走扩展闸专用接口",
	"finding_dedup_gate":                    "去重闸开关（安全闸）",
	"finding_dedup_gate_off_confirmed":      "去重闸关闭确认位（安全闸）",
	"legacy_budget_warn_only":               "预算闸降级位（安全闸）",
	"run_profile_policy_verified":           "运行档策略已验证标记（验证位，写它等于自证）",
	"llm_retry_policy":                      "LLM 重试策略（放宽会改变重试上限）",
	"auth.password_hash":                    "认证口令哈希：只能经首次设置语义写入，绝不经通用接口",
	"require_master_key":                    "凭据强制加密模式：请走小程序/凭据专用接口",
	"intercept_enabled_tools":               "拦截工具白名单（intercept/ 属 Tier-0 目录）",
	"llm_judge_enabled":                     "判官开关（intercept/ 属 Tier-0 目录）",
	"llm_judge_profile_id":                  "判官模型配置（intercept/ 属 Tier-0 目录）",
	"llm_judge_prompt":                      "判官提示词（intercept/ 属 Tier-0 目录）",
	"llm_judge_timeout_seconds":             "判官超时（intercept/ 属 Tier-0 目录）",
	"llm_judge_fail_action":                 "判官失败处置（intercept/ 属 Tier-0 目录）",
	"llm_judge_fail_open_confirmed":         "判官 fail-open 确认位（intercept/ 属 Tier-0 目录）",
	"intercept_ask_burst_threshold":         "审批防疲劳阈值（intercept/ 属 Tier-0 目录）",
	"intercept_ask_burst_window_seconds":    "审批防疲劳窗口（intercept/ 属 Tier-0 目录）",
	"intercept_ask_timeout_allow_confirmed": "审批超时放行确认位（intercept/ 属 Tier-0 目录）",
	"personal_profile":                      "个人档案：请走 personal 专用接口（带事务回滚）",
	"miniprogram_runtime_url":               "小程序运行时地址：请走小程序专用接口",
	"llm.role_policy":                       "角色模型策略：请用请求体的 llm_role_policy 字段（带形状/引用校验与审计落链）",
}

// hotSettingKeys 返回白名单键名（排序），供文档与测试核对。
func hotSettingKeys() []string {
	out := make([]string, 0, len(hotSettingAllowlist))
	for k := range hotSettingAllowlist {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// applyHotSettings 处理请求体里的通用热改键。
//
// 语义：
//   - 白名单键：按声明类型解析 + 边界校验后写库。布尔一律写 "true"/"false"
//     （与 db.SetBool 同口径；GetBool 认 "true"/"1"，supervisor 认 EqualFold "true"）。
//   - 拒绝表键：返回 error ⇒ 调用方回 400。绝不静默忽略。
//   - 其余键：不在本函数处理（既有结构体字段由 putSettings 的类型化分支负责，
//     真正未知的键沿用既有行为静默忽略）。
//
// 不做事务：与 putSettings 既有逐字段写入语义一致（该接口本来就没有事务回滚）。
func applyHotSettings(pg *db.DB, raw map[string]json.RawMessage) error {
	if pg == nil {
		return nil
	}
	// 拒绝表先判：即使同一个请求里同时带了合法键，也整体拒绝——避免「一半生效」
	// 之后调用方以为整单成功。
	for key := range raw {
		if reason, denied := hotSettingDenied[key]; denied {
			return fmt.Errorf("设置项 %s 不可经 /api/settings 热改：%s", key, reason)
		}
	}
	// 稳定次序写入（map 遍历无序；次序只影响日志与部分失败时已写入的集合）。
	keys := make([]string, 0, len(raw))
	for k := range raw {
		if _, ok := hotSettingAllowlist[k]; ok {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, key := range keys {
		spec := hotSettingAllowlist[key]
		val, err := parseHotSettingValue(spec, raw[key])
		if err != nil {
			return fmt.Errorf("设置项 %s 取值非法：%v", key, err)
		}
		if err := pg.SetSetting(key, val); err != nil {
			return fmt.Errorf("设置项 %s 写入失败：%v", key, err)
		}
	}
	return nil
}

// parseHotSettingValue 按声明类型解析并校验一个白名单键的值，返回入库字符串。
func parseHotSettingValue(spec hotSettingSpec, raw json.RawMessage) (string, error) {
	switch spec.Kind {
	case hotSettingBool:
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return "", fmt.Errorf("需要布尔值（true/false）")
		}
		if b {
			return "true", nil
		}
		return "false", nil
	case hotSettingInt:
		var n int64
		if err := json.Unmarshal(raw, &n); err != nil {
			return "", fmt.Errorf("需要整数")
		}
		if n < int64(spec.Min) || n > int64(spec.Max) {
			return "", fmt.Errorf("需在 %d 到 %d 之间（读取点会夹取越界值，写越界等于没生效）", spec.Min, spec.Max)
		}
		return strconv.FormatInt(n, 10), nil
	default:
		return "", fmt.Errorf("未知的设置项类型")
	}
}
