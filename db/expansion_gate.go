package db

// ARCH-3.2：严格三档门槛开关的单一真相源与确定性判定。
//
// 三档（默认 strict_manual，默认手动）：
//   - strict_manual：仅人工可触发二级扩展/高成本联动；自动路径一律拒绝；
//   - guarded_auto：自动联动须同时满足「预算充足 + 连续无进展门槛 +
//     共享缓存未命中 + 高价值门」四项，缺一拒绝；
//   - full_auto：允许常规自动联动，但仍受 1.6 全局冻结、单任务硬上限与
//     fail-closed 裁决约束（从不绕过）。
//
// 单一真相源与快照/热更新口径：
//   - 生效档位 = min(settings['arch32_expansion_tier'], env ARTEX_EXPANSION_TIER 封顶)；
//     settings 缺省时继承 env 档位（settings 缺省且 env 合法 ⇒ 生效档位直接等于
//     env 值）；env 缺省 = full_auto 封顶（不额外收紧）；
//     settings / env 任一非法值一律 fail-closed 到 strict_manual（env 非法同时
//     把封顶锁死在 strict_manual，禁止热更新越权放宽）。
//   - 启动期 InitExpansionTier(pg) 取一次快照，运行期 PreToolUse 等高频路径读
//     CachedExpansionTier()（零 DB IO）；热更新走 SetExpansionTier / API PUT，
//     原子写 settings 并刷新快照；外部改库经 RefreshExpansionTier 热加载。
//   - agent_triggers 六条件默认 false 与 peaksearch/外部通道人工专属纪律不受本
//     开关放宽；自动验证队列另见 ValidationWorkerEnabled（默认 true 常开）。
//
// 本文件不写 audit_events / audit_anchors，不改任何既有 fail-closed 判定。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync/atomic"

	"github.com/Autumn-27/artex/cveintel"
	"github.com/Autumn-27/artex/peaksearch"
)

const (
	ExpansionTierStrictManual = "strict_manual"
	ExpansionTierGuardedAuto  = "guarded_auto"
	ExpansionTierFullAuto     = "full_auto"
	// ExpansionTierDefault 是未配置时的默认档（默认手动，不自动开高成本联动）。
	ExpansionTierDefault = ExpansionTierStrictManual

	ExpansionTierSettingKey    = "arch32_expansion_tier"
	ExpansionTierEnvKey        = "ARTEX_EXPANSION_TIER"
	ValidationWorkerEnvKey     = "ARTEX_VALIDATION_WORKER_ENABLED"
	ValidationWorkerSettingKey = "arch32_validation_worker_enabled"

	// ValidationManualTakeoverCode 是显式关闭 worker 后存量队列行的接管原因码。
	ValidationManualTakeoverCode = "manual_takeover"
)

var expansionTierRankMap = map[string]int{
	ExpansionTierStrictManual: 0,
	ExpansionTierGuardedAuto:  1,
	ExpansionTierFullAuto:     2,
}

// ParseTierRank 返回档位秩（非法值按最严 strict_manual），供审计/确认判据使用。
func ParseTierRank(t string) int { return expansionTierRank(t) }

func expansionTierRank(t string) int {
	r, ok := expansionTierRankMap[t]
	if !ok {
		return expansionTierRankMap[ExpansionTierStrictManual]
	}
	return r
}

// ParseExpansionTier 归一化档位；空串/非法值返回 false（调用方 fail-closed）。
func ParseExpansionTier(raw string) (string, bool) {
	t := strings.ToLower(strings.TrimSpace(raw))
	_, ok := expansionTierRankMap[t]
	if !ok {
		return ExpansionTierStrictManual, false
	}
	return t, true
}

func minExpansionTier(a, b string) string {
	if expansionTierRank(a) <= expansionTierRank(b) {
		return a
	}
	return b
}

// ResolveExpansionTier 纯函数求解生效档位与 env 封顶（单一真相源的口径本体）。
// env 合法时给出部署档位兼封顶；settings 存在时以 settings 为准但不得越过 env 封顶；
// settings 缺省时继承 env 档位；settings/env 非法一律 fail-closed 到 strict_manual。
func ResolveExpansionTier(settingVal string, settingOK bool, envVal string, envOK bool) (tier, ceiling string) {
	ceiling = ExpansionTierFullAuto
	envTier := ExpansionTierDefault
	envValid := false
	if envOK {
		if t, ok := ParseExpansionTier(envVal); ok {
			ceiling, envTier, envValid = t, t, true
		} else {
			// 非法 env：fail-closed 到最严档并锁死封顶，热更新不得放宽。
			ceiling = ExpansionTierStrictManual
		}
	}
	tier = ExpansionTierDefault
	if settingOK {
		if t, ok := ParseExpansionTier(settingVal); ok {
			tier = t
		}
	} else if envValid {
		tier = envTier
	}
	return minExpansionTier(tier, ceiling), ceiling
}

// EffectiveExpansionTier 每次从 settings + env 求当前生效档位（用于启动快照/热加载）。
// 读库失败一律 fail-closed 到 strict_manual，并返回错误供调用方记日志。
func EffectiveExpansionTier(d *DB) (tier, ceiling string, err error) {
	envVal, envOK := os.LookupEnv(ExpansionTierEnvKey)
	if d == nil {
		t, c := ResolveExpansionTier("", false, envVal, envOK)
		return t, c, nil
	}
	val, ok, err := d.GetSetting(ExpansionTierSettingKey)
	if err != nil {
		_, c := ResolveExpansionTier("", false, envVal, envOK)
		return ExpansionTierStrictManual, minExpansionTier(ExpansionTierStrictManual, c), err
	}
	t, c := ResolveExpansionTier(val, ok, envVal, envOK)
	return t, c, nil
}

type expansionTierSnapshot struct {
	Tier    string
	Ceiling string
}

var expansionTierState atomic.Value // 存 expansionTierSnapshot；未初始化 ⇒ strict_manual

// InitExpansionTier / RefreshExpansionTier 启动期快照与热加载；返回生效档位与 env 封顶。
func InitExpansionTier(d *DB) (string, string, error) { return RefreshExpansionTier(d) }

func RefreshExpansionTier(d *DB) (string, string, error) {
	tier, ceiling, err := EffectiveExpansionTier(d)
	expansionTierState.Store(expansionTierSnapshot{Tier: tier, Ceiling: ceiling})
	if err != nil {
		log.Printf("[arch32] 读三档门槛失败，fail-closed 到 %s: %v", tier, err)
	}
	return tier, ceiling, err
}

// CachedExpansionTier 读运行期快照；未初始化或非法快照一律 strict_manual。
func CachedExpansionTier() string {
	if v, ok := expansionTierState.Load().(expansionTierSnapshot); ok {
		if t, valid := ParseExpansionTier(v.Tier); valid {
			return t
		}
	}
	return ExpansionTierStrictManual
}

// CachedExpansionTierCeiling 读 env 封顶快照（未初始化 = full_auto）。
func CachedExpansionTierCeiling() string {
	if v, ok := expansionTierState.Load().(expansionTierSnapshot); ok {
		return v.Ceiling
	}
	return ExpansionTierFullAuto
}

// SetExpansionTier 热更新唯一入口：非法值拒绝写入；合法值按 env 封顶钳制后
// 原子写 settings 并刷新快照，保证真相源与运行期口径一致。
func SetExpansionTier(d *DB, requested string) (string, error) {
	if d == nil {
		return "", errors.New("写三档门槛需要数据库连接")
	}
	t, ok := ParseExpansionTier(requested)
	if !ok {
		return "", fmt.Errorf("非法门槛档位 %q（只收 %s/%s/%s）",
			requested, ExpansionTierStrictManual, ExpansionTierGuardedAuto, ExpansionTierFullAuto)
	}
	_, ceiling, err := EffectiveExpansionTier(d)
	if err != nil {
		return "", err
	}
	effective := minExpansionTier(t, ceiling)
	if err := d.SetSetting(ExpansionTierSettingKey, effective); err != nil {
		return "", err
	}
	_, _, _ = RefreshExpansionTier(d)
	return effective, nil
}

// ExpansionGateInput 是三档逐级放宽的纯判定输入。
// BudgetSufficient/NoProgressReached/SharedCacheMiss/HighValue 为 guarded_auto
// 四项必备正向条件，零值即不满足（fail-closed）。
type ExpansionGateInput struct {
	Tier              string
	HumanTriggered    bool
	GlobalFrozen      bool // 1.6 GlobalExpansionFrozen
	BudgetSufficient  bool
	NoProgressReached bool // 连续无进展门槛（LoopGuard / RecentNoProgressStreak）
	SharedCacheMiss   bool // 3.1 共享缓存未命中
	HighValue         bool // 2.3 高价值门
	HardCapExceeded   bool // 单任务硬上限（peaksearch ≤3 / WebFuzz ≤20 / edge ≤1）
}

// EvaluateExpansionGate 纯函数判定自动/人工二级扩展是否放行，返回 (允许, 原因码)。
// 全局冻结与硬上限对全部档位（含人工）均生效，绝不削弱 fail-closed。
func EvaluateExpansionGate(in ExpansionGateInput) (bool, string) {
	tier, ok := ParseExpansionTier(in.Tier)
	if !ok {
		return false, "strict_manual"
	}
	if in.HardCapExceeded {
		return false, "hard_cap_exceeded"
	}
	if in.GlobalFrozen {
		return false, "global_expansion_frozen"
	}
	if in.HumanTriggered {
		return true, "human"
	}
	switch tier {
	case ExpansionTierStrictManual:
		return false, "strict_manual"
	case ExpansionTierGuardedAuto:
		switch {
		case !in.BudgetSufficient:
			return false, "budget_insufficient"
		case !in.NoProgressReached:
			return false, "progress_stall_required"
		case !in.SharedCacheMiss:
			return false, "shared_cache_hit"
		case !in.HighValue:
			return false, "high_value_required"
		default:
			return true, "guarded_auto"
		}
	case ExpansionTierFullAuto:
		return true, "full_auto"
	default:
		return false, "strict_manual"
	}
}

// ExpansionBudgetSufficient 联动 1.6：全局未冻结且任务主池尚有余额（未配置预算 = 不设限）。
func (d *DB) ExpansionBudgetSufficient(taskID string) (bool, error) {
	if d == nil {
		return false, errors.New("预算判定需要数据库连接")
	}
	frozen, err := d.GlobalExpansionFrozen()
	if err != nil || frozen {
		return false, err
	}
	if strings.TrimSpace(taskID) == "" {
		return true, nil
	}
	snap, err := d.TaskBudgetSnapshot(taskID)
	if err != nil {
		return false, err
	}
	if snap.BudgetTokens <= 0 {
		return true, nil
	}
	return snap.RemainingMainTokens > 0, nil
}

// ExpansionSharedCacheMiss 联动 3.1：对共享缓存型外部检索工具先看缓存是否命中，
// 命中即不允许自动重复发起；读库失败按命中处理（fail-closed，不重复打外部）。
// 非共享缓存工具返回 miss=true（无缓存捷径可走，仍须过其余门槛）。
func (d *DB) ExpansionSharedCacheMiss(tool string, input []byte) (bool, error) {
	var args map[string]json.RawMessage
	_ = json.Unmarshal(input, &args)
	strArg := func(keys ...string) string {
		for _, k := range keys {
			if raw, ok := args[k]; ok {
				var s string
				if err := json.Unmarshal(raw, &s); err == nil {
					return strings.TrimSpace(s)
				}
			}
		}
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "cve_lookup", "cve_search", "cve_match_component":
		if d == nil {
			return false, errors.New("共享缓存判定需要数据库连接")
		}
		scope := strArg("scope")
		if scope == "" {
			scope = "global"
		}
		key := cveintel.ComponentCacheKey(scope, strArg("ecosystem"), strArg("component", "name"),
			strArg("version", "exact_version"), strArg("extra"))
		_, hit, err := d.CVEComponentCacheGet(key)
		if err != nil {
			return false, err
		}
		return !hit, nil
	case "peaksearch", "peak_search":
		if d == nil {
			return false, errors.New("共享缓存判定需要数据库连接")
		}
		key := peaksearch.ChainCacheKey(strArg("scope"), strArg("query"))
		_, hit, err := d.PeakCacheGet(key)
		if err != nil {
			return false, err
		}
		return !hit, nil
	default:
		return true, nil
	}
}

// arch32HighValueNeedles 与 2.3 六类高价值标签词表同口径（纯确定性，不调 LLM）。
var arch32HighValueNeedles = []string{
	"login", "signin", "sign_in", "logon", "登录",
	"auth", "oauth", "token", "session", "password", "passwd", "pwd", "otp", "2fa", "mfa", "鉴权",
	"upload", "multipart/form-data", "attachment", "上传",
	"payment", "pay", "checkout", "order", "transfer", "withdraw", "refund", "balance", "支付",
	"sensitive_param", "api_key", "apikey", "id_card", "idcard", "phone=", "mobile=", "secret=",
	"create", "update", "delete", "modify", "submit", "reset", "bind", "register", "logout",
}

// ExpansionHighValue 联动 2.3：仅高价值标签或高/严重 CVE 命中高价值门。
func ExpansionHighValue(tool string, input []byte) bool {
	lower := strings.ToLower(string(input))
	for _, needle := range arch32HighValueNeedles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	switch strings.ToLower(strings.TrimSpace(tool)) {
	case "cve_lookup", "cve_search", "cve_match_component":
		return strings.Contains(lower, "critical") || strings.Contains(lower, "high") ||
			strings.Contains(lower, "severity")
	}
	return false
}

func parseStrictBool(raw string) (val bool, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "true", "1":
		return true, true
	case "false", "0":
		return false, true
	default:
		return true, false // 无效值恒按默认 true（常开），不打断存量收敛
	}
}

var validationWorkerEnabledState atomic.Int32

func init() {
	validationWorkerEnabledState.Store(1) // 未显式初始化时默认常开
	RefreshFeatureSwitches()              // P1-20：分功能独立开关启动快照
}

// ValidationWorkerEnabled 自动验证队列开关：缺省（env/settings 未设置）默认 true 常开；
// 显式 false 或**非法值**一律 fail-closed 关闭（调用方执行 drain/人工接管补偿），
// 与同文件 ExpansionTier 非法值锁死 strict_manual 的纪律对齐。
func ValidationWorkerEnabled(d *DB) bool {
	envVal, envOK := os.LookupEnv(ValidationWorkerEnvKey)
	envOn := true
	if envOK && strings.TrimSpace(envVal) != "" {
		var valid bool
		envOn, valid = parseStrictBool(envVal)
		if !valid {
			log.Printf("[arch32] %s=%q 不是合法布尔，按 fail-closed 关闭 worker", ValidationWorkerEnvKey, envVal)
			envOn = false
		}
	}
	if d == nil {
		return envOn
	}
	raw, ok, err := d.GetSetting(ValidationWorkerSettingKey)
	if err != nil || !ok {
		return envOn
	}
	val, valid := parseStrictBool(raw)
	if !valid {
		log.Printf("[arch32] %s=%q 不是合法布尔，按 fail-closed 关闭 worker", ValidationWorkerSettingKey, raw)
		return false
	}
	return envOn && val
}

// InitValidationWorkerSwitch 启动期快照（worker 是启动期常驻 goroutine，热切换需重启或走 drain）。
func InitValidationWorkerSwitch(d *DB) bool {
	on := ValidationWorkerEnabled(d)
	if on {
		validationWorkerEnabledState.Store(1)
	} else {
		validationWorkerEnabledState.Store(0)
	}
	return on
}

// CachedValidationWorkerEnabled 读启动期快照。
func CachedValidationWorkerEnabled() bool { return validationWorkerEnabledState.Load() != 0 }

// DrainActiveValidationQueueForManualTakeover 把存量 queued/leased 一次性收口为
// reason_code=manual_takeover 的 done（清租约），使队列活跃行归零；
// 不触碰 finding 状态、不调用 ApplyRetestVerdict，人工可从 validation-queue 读面
// 看到接管清单并走 POST /api/exploration/findings/{id}/retests 收敛 pending。
func (d *DB) DrainActiveValidationQueueForManualTakeover(ctx context.Context, limit int) ([]*QueuedValidation, error) {
	if d == nil {
		return nil, errors.New("drain 需要数据库连接")
	}
	if err := d.EnsureFindingValidationQueueSchema(); err != nil {
		return nil, err
	}
	active, err := d.ListActiveValidationQueue(ctx, limit)
	if err != nil || len(active) == 0 {
		return nil, err
	}
	ids := make([]int64, 0, len(active))
	for _, it := range active {
		if it != nil {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	msg := truncateValidationError("自动验证队列已显式关闭，存量项转人工复测接管", 2000)
	if _, err := d.ExecContext(ctx, `UPDATE finding_validation_queue
		SET status='done', lease_owner='', lease_until=NULL,
		    last_error=$2, reason_code=$3, updated_at=now()
		WHERE status IN ('queued','leased') AND id = ANY($1)`, ids, msg, ValidationManualTakeoverCode); err != nil {
		return nil, fmt.Errorf("drain 存量验证队列失败: %w", err)
	}
	return active, nil
}
