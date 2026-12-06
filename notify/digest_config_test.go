package notify

import (
	"testing"
)

// L-02（0.15.240）：渠道级汇总配置解析。宽容语义与 Filter 一致——解析永不
// 报错，畸形一律回零值走回落（周期→全局设置，条数→1），不让渠道静默失效。
func TestParseDigestConfig(t *testing.T) {
	// 空 config = 零值。
	if got := ParseDigestConfig(nil); got != (DigestConfig{}) {
		t.Fatalf("nil config should be zero, got %+v", got)
	}
	// 畸形 JSON = 零值（宁可回落，不报错不阻断）。
	if got := ParseDigestConfig([]byte(`{bad json`)); got != (DigestConfig{}) {
		t.Fatalf("malformed config should be zero, got %+v", got)
	}
	// 正常解析。
	got := ParseDigestConfig([]byte(`{"digest_interval_minutes":120,"digest_min_items":5,"webhook":"https://x"}`))
	if got.IntervalMinutes != 120 || got.MinItems != 5 {
		t.Fatalf("parse mismatch: %+v", got)
	}
	// 负数/零值字段：Parse 本身保留原值，生效值由 *Or 决定。
	got = ParseDigestConfig([]byte(`{"digest_interval_minutes":-3,"digest_min_items":0}`))
	if got.IntervalMinutesOr(30) != 30 {
		t.Fatalf("interval fallback broken: %+v", got)
	}
	if got.MinItemsOr(1) != 1 {
		t.Fatalf("min items fallback broken: %+v", got)
	}
	// 生效值穿透。
	c := DigestConfig{IntervalMinutes: 90, MinItems: 4}
	if c.IntervalMinutesOr(30) != 90 || c.MinItemsOr(1) != 4 {
		t.Fatalf("effective values broken: %+v", c)
	}
}
