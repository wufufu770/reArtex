package db

import (
	"os"
	"strings"
	"sync"
)

// P1-20：二级扩展按功能独立开关（全局 tier 仍作为二次封顶）。
// 每个功能对应环境变量 ARTEX_FEATURE_<NAME>_ENABLED：
//   - 缺省 ⇒ true（保持既有部署行为，与用户拍板一致）；
//   - 严格布尔 true/1/yes/on/enabled ⇒ true；
//   - 严格布尔 false/0/no/off/disabled ⇒ false；
//   - 任何非法值 ⇒ false（fail-closed，不放宽）。
const FeatureSwitchEnvPrefix = "ARTEX_FEATURE_"
const FeatureSwitchEnvSuffix = "_ENABLED"

// KnownExpansionFeatures 是支持独立开关的派生/复测功能集合。
var KnownExpansionFeatures = []string{
	"cve_lookup", "cve_search", "cve_match_component", "webfuzz_replay",
	"peak_search", "edge_run", "pianfeng", "validation_worker",
}

var featureSwitchCache sync.Map

// ParseFeatureSwitch 严格解析功能开关值；缺省（notSet）按 true，非法值按 false。
func ParseFeatureSwitch(raw string, notSet bool) bool {
	if notSet || strings.TrimSpace(raw) == "" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on", "enabled":
		return true
	default:
		return false
	}
}

// FeatureEnabled 读取指定功能开关（进程内缓存启动快照；非法 env fail-closed 关闭）。
func FeatureEnabled(feature string) bool {
	feature = strings.ToLower(strings.TrimSpace(feature))
	if feature == "" {
		return false
	}
	if v, ok := featureSwitchCache.Load(feature); ok {
		return v.(bool)
	}
	key := FeatureSwitchEnvPrefix + strings.ToUpper(strings.ReplaceAll(feature, "-", "_")) + FeatureSwitchEnvSuffix
	raw, set := os.LookupEnv(key)
	enabled := ParseFeatureSwitch(raw, !set)
	featureSwitchCache.Store(feature, enabled)
	return enabled
}

// RefreshFeatureSwitches 刷新已知功能的启动快照（部署/配置变更后调用）。
func RefreshFeatureSwitches() {
	featureSwitchCache.Range(func(k, _ any) bool {
		featureSwitchCache.Delete(k)
		return true
	})
	for _, f := range KnownExpansionFeatures {
		FeatureEnabled(f)
	}
}
