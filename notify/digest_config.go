package notify

import (
	"encoding/json"
)

// DigestConfig 是渠道级汇总（digest）模式配置，配在 notification_channels.config
// JSON 里（L-02，0.15.240）。零值 = 未配置：周期回落到全局设置
// （notify_digest_interval_min，默认 30 分钟），最少条数回落到 1（攒一条即发）。
//
// 与 Filter 同一个宽容语义：**解析永不报错**。配置畸形（类型不对/负数/乱填）
// 一律按零值处理走回落——汇总配置填错最多是发得多一点或晚一点，
// 不会让渠道静默失效，也不值得为它阻断整个渠道的保存。
type DigestConfig struct {
	// IntervalMinutes 是本渠道的汇总周期（分钟）。>0 才生效；<=0 走全局设置。
	IntervalMinutes int `json:"digest_interval_minutes,omitempty"`
	// MinItems 是最少攒几条待发投递才合成一条消息。>1 生效；<=0 视为 1。
	// 语义与批次到期判定（最老投递年龄达标）是**与**关系：两条都满足才发。
	MinItems int `json:"digest_min_items,omitempty"`
}

// ParseDigestConfig 从渠道 Config JSON 里解析汇总配置（宽容：畸形回零值）。
func ParseDigestConfig(raw []byte) DigestConfig {
	var c DigestConfig
	if len(raw) == 0 {
		return c
	}
	_ = json.Unmarshal(raw, &c)
	return c
}

// IntervalMinutes 生效值：未配置（<=0）返回 fallback。
func (c DigestConfig) IntervalMinutesOr(fallbackMinutes int) int {
	if c.IntervalMinutes > 0 {
		return c.IntervalMinutes
	}
	return fallbackMinutes
}

// MinItemsOr 生效值：未配置（<=0）返回 fallback（调用方传 1）。
func (c DigestConfig) MinItemsOr(fallback int) int {
	if c.MinItems > 0 {
		return c.MinItems
	}
	return fallback
}
