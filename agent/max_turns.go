package agent

// 任务 1.6：单意图步数硬上限（8–12，可按画像缩放但不得无限）。
//
// 旧口径 MaxTurns=0 表示不限，会让单个意图在换参数零进展的循环里一直烧到墙钟
// 超时。现改为：缺省落 IntentMaxTurnsDefault(10)，配置上限封顶
// IntentMaxTurnsHardCap(12)；engine 已有 ReasonMaxTurns → exhausted 终态分流
// （供规划者换方向继续），无需新增第二套终态判定。

const (
	IntentMaxTurnsDefault = 10
	IntentMaxTurnsFloor   = 8  // 缺省按画像缩放后的下限
	IntentMaxTurnsHardCap = 12 // 任何配置/画像都不得越过的绝对上限
)

// BoundIntentMaxTurns 把配置值收进有界区间：<=0 ⇒ 默认 10；>12 ⇒ 12；
// 显式较小正数保留（允许更严格的管理员配置）。
func BoundIntentMaxTurns(configured int) int {
	if configured <= 0 {
		return IntentMaxTurnsDefault
	}
	if configured > IntentMaxTurnsHardCap {
		return IntentMaxTurnsHardCap
	}
	return configured
}

// ScaledIntentMaxTurns 按资源画像的相对轮次缩放步数上限，再夹进 [8,12]（缺省）
// 或 [1,12]（显式配置）——无论画像还是配置都不会产生 0=不限或 >12。
// 以 balanced 的 6 轮为 1 倍（与 ScaledPlannerTurns 同口径）。
func ScaledIntentMaxTurns(configured, profileRounds int) int {
	explicit := configured > 0
	base := BoundIntentMaxTurns(configured)
	if profileRounds <= 0 {
		profileRounds = 6
	}
	scaled := (base*profileRounds + 3) / 6
	if scaled < 1 {
		scaled = 1
	}
	if scaled > IntentMaxTurnsHardCap {
		scaled = IntentMaxTurnsHardCap
	}
	if !explicit && scaled < IntentMaxTurnsFloor {
		scaled = IntentMaxTurnsFloor
	}
	return scaled
}
