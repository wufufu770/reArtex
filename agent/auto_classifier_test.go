package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// fakeClassifierModel 分类器假模型：可编排提案/错误/延迟，并捕获调用入参
// 供断言（prompt 透传、信号面原样上送）。只服务本文件测试。
type fakeClassifierModel struct {
	proposal  ClassificationProposal
	err       error
	delay     time.Duration
	calls     int
	gotPrompt string
	gotInput  TaskAutoFeatures
}

func (m *fakeClassifierModel) ClassifyJSON(ctx context.Context, systemPrompt string, input any, out any) error {
	m.calls++
	m.gotPrompt = systemPrompt
	if f, ok := input.(TaskAutoFeatures); ok {
		m.gotInput = f
	}
	if m.delay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(m.delay):
		}
	}
	if m.err != nil {
		return m.err
	}
	b, err := json.Marshal(m.proposal)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}

// mustValid 断言判定可落库（AUTO-03 互锁：分类器产出恒过 ValidAutoDecision）。
func mustValid(t *testing.T, d db.AutoDecision) {
	t.Helper()
	if err := db.ValidAutoDecision(d); err != nil {
		t.Fatalf("判定未过互锁守检: %v (decision=%+v)", err, d)
	}
}

// TestAutoClassifierScopeGate 钉住第 5 步唯一不可回退猜测的前置：scope
// 缺失→ErrScopeNotKnown，且在碰模型之前拦截（nil model 也不 panic）。
func TestAutoClassifierScopeGate(t *testing.T) {
	c := NewAutoClassifier(nil) // 若实现先碰模型会 nil panic=红
	_, err := c.Classify(context.Background(), TaskAutoFeatures{ScopeKnown: false})
	if !errors.Is(err, ErrScopeNotKnown) {
		t.Fatalf("scope 缺失应返回 ErrScopeNotKnown, got %v", err)
	}
}

// TestAutoClassifierClampsToFloors 钉住第 3 步底线钳制与产出纪律：
// 复杂信号下模型低提案被抬到底线（模型不得降低已检测出的复杂信号）、
// 置信 clamp01、拓扑来自规则面（模型无拓扑字段）、覆盖面 dedupe 折进
// 理由留痕、产出恒过互锁守检。
func TestAutoClassifierClampsToFloors(t *testing.T) {
	m := &fakeClassifierModel{proposal: ClassificationProposal{
		Difficulty:       "easy", // 恶意/失误低提案：complex 信号下必须被抬到 hard
		ExecutionDepth:   "quick",
		DifficultyReason: "看起来简单",
		DepthReason:      "看起来快",
		CoverageAreas:    []string{"web", " web ", "api", "", "web"},
		Confidence:       0.9,
	}}
	signals := TaskAutoFeatures{ScopeKnown: true, ComplexAuthRoles: true, SerialWorkflows: true}
	dec, err := NewAutoClassifier(m).Classify(context.Background(), signals)
	if err != nil {
		t.Fatalf("合法分类不应有 error: %v", err)
	}
	mustValid(t, dec)
	if dec.Difficulty != db.TaskDifficultyHard || dec.ExecutionDepth != db.TaskExecutionDepthDeep {
		t.Fatalf("底线钳制失效=(%s,%s), want hard/deep", dec.Difficulty, dec.ExecutionDepth)
	}
	if dec.ExecutionTopology != db.TaskExecutionTopologySingle {
		t.Fatalf("拓扑应来自规则面 single（串行）, got %s", dec.ExecutionTopology)
	}
	if dec.Confidence != 0.9 {
		t.Fatalf("置信应原样保留（合法区间）, got %f", dec.Confidence)
	}
	if dec.Fallback {
		t.Error("正常分类不应标 fallback")
	}
	for _, area := range []string{"web", "api"} {
		if !strings.Contains(dec.Rationale, area) {
			t.Errorf("覆盖面 %s 应折进理由留痕: %s", area, dec.Rationale)
		}
	}
	if strings.Count(dec.Rationale, "web") != 1 {
		t.Errorf("覆盖面应去重: %s", dec.Rationale)
	}
	if m.calls != 1 || !strings.Contains(m.gotPrompt, "不执行任何工具") {
		t.Fatalf("应恰好一次调用且 prompt 钉无工具纪律（calls=%d prompt=%q）", m.calls, m.gotPrompt)
	}
	if !m.gotInput.ScopeKnown || !m.gotInput.ComplexAuthRoles {
		t.Errorf("信号面应原样上送模型: %+v", m.gotInput)
	}
}

// TestAutoClassifierUserIntent 钉住第 4 步：意图只改深度不改难度、优先级
// 显式 hint > wants 旗标 > 钳制结果、矛盾取保守 quick、难度锁定不参与决策。
func TestAutoClassifierUserIntent(t *testing.T) {
	base := ClassificationProposal{
		Difficulty: "hard", ExecutionDepth: "deep",
		DifficultyReason: "复杂认证", DepthReason: "证据链要求",
		Confidence: 0.8,
	}
	run := func(t *testing.T, signals TaskAutoFeatures) db.AutoDecision {
		t.Helper()
		m := &fakeClassifierModel{proposal: base}
		dec, err := NewAutoClassifier(m).Classify(context.Background(), signals)
		if err != nil {
			t.Fatalf("分类 error: %v", err)
		}
		mustValid(t, dec)
		return dec
	}
	// 显式 hint comprehensive：钳制 deep 之上再生效（用户意图最后说话）。
	dec := run(t, TaskAutoFeatures{ScopeKnown: true, ComplexAuthRoles: true, UserDepthHint: " comprehensive "})
	if dec.ExecutionDepth != db.TaskExecutionDepthComprehensive || dec.Difficulty != db.TaskDifficultyHard {
		t.Fatalf("显式 hint 应生效且难度不动=(%s,%s)", dec.Difficulty, dec.ExecutionDepth)
	}
	if !strings.Contains(dec.Rationale, "用户显式深度意图生效") {
		t.Errorf("意图生效应留痕: %s", dec.Rationale)
	}
	// 非法 hint 被忽略（advisory），钳制结果兜底。
	dec = run(t, TaskAutoFeatures{ScopeKnown: true, ComplexAuthRoles: true, UserDepthHint: "exhaustive"})
	if dec.ExecutionDepth != db.TaskExecutionDepthDeep {
		t.Fatalf("非法 hint 应忽略保钳制结果: %s", dec.ExecutionDepth)
	}
	// wants 旗标：quick 意图压过钳制 deep；难度不动。
	dec = run(t, TaskAutoFeatures{ScopeKnown: true, ComplexAuthRoles: true, UserWantsQuick: true})
	if dec.ExecutionDepth != db.TaskExecutionDepthQuick || dec.Difficulty != db.TaskDifficultyHard {
		t.Fatalf("quick 意图应只改深度=(%s,%s)", dec.Difficulty, dec.ExecutionDepth)
	}
	// 快/全矛盾取保守 quick。
	dec = run(t, TaskAutoFeatures{ScopeKnown: true, UserWantsQuick: true, UserWantsFull: true})
	if dec.ExecutionDepth != db.TaskExecutionDepthQuick {
		t.Fatalf("矛盾意图应取保守 quick: %s", dec.ExecutionDepth)
	}
	// 难度锁定不参与决策：零信号+锁定 expert+模型低提案，难度=钳制结果
	// medium（不是 expert）——锁定由宿主层+db manual 档处理，分类器不得
	// 据锁定抬档；锁定值只随信号面透传留痕。
	m := &fakeClassifierModel{proposal: ClassificationProposal{
		Difficulty: "easy", ExecutionDepth: "standard",
		DifficultyReason: "模型低提案", DepthReason: "r", Confidence: 0.7,
	}}
	lockedSignals := TaskAutoFeatures{ScopeKnown: true, UserDifficultyLock: "expert"}
	dec2, err := NewAutoClassifier(m).Classify(context.Background(), lockedSignals)
	if err != nil {
		t.Fatalf("锁定腿 error: %v", err)
	}
	mustValid(t, dec2)
	if dec2.Difficulty != db.TaskDifficultyMedium {
		t.Fatalf("锁定不应被分类器消费抬档: %s, want medium(底线钳制)", dec2.Difficulty)
	}
	if m.gotInput.UserDifficultyLock != "expert" {
		t.Errorf("锁定值应随信号面透传留痕: %+v", m.gotInput)
	}
}

// TestAutoClassifierFallback 钉住第 5 步：模型异常/超时/非法提案一律规则
// 回退（err=nil、fallback=true、置信 0、底线兜底、拓扑 single、恒过守检）。
func TestAutoClassifierFallback(t *testing.T) {
	signals := TaskAutoFeatures{ScopeKnown: true, ComplexAuthRoles: true}
	wantDiff, wantDepth := db.TaskDifficultyHard, db.TaskExecutionDepthDeep
	legs := []struct {
		name  string
		model ClassifierModel
	}{
		{"模型未接线(nil)", nil},
		{"模型报错", &fakeClassifierModel{err: errors.New("llm unavailable")}},
		{"模型超时", &fakeClassifierModel{delay: 200 * time.Millisecond}},
		{"难度带外", &fakeClassifierModel{proposal: ClassificationProposal{Difficulty: "exhaustive", ExecutionDepth: "deep", DifficultyReason: "r", DepthReason: "d", Confidence: 0.9}}},
		{"深度带外", &fakeClassifierModel{proposal: ClassificationProposal{Difficulty: "hard", ExecutionDepth: "exhaustive", DifficultyReason: "r", DepthReason: "d", Confidence: 0.9}}},
		{"置信越界", &fakeClassifierModel{proposal: ClassificationProposal{Difficulty: "hard", ExecutionDepth: "deep", DifficultyReason: "r", DepthReason: "d", Confidence: 1.5}}},
		{"空理由", &fakeClassifierModel{proposal: ClassificationProposal{Difficulty: "hard", ExecutionDepth: "deep", DifficultyReason: "  ", DepthReason: "d", Confidence: 0.9}}},
	}
	for _, leg := range legs {
		ctx := context.Background()
		if _, ok := leg.model.(*fakeClassifierModel); ok {
			m := leg.model.(*fakeClassifierModel)
			if m.delay > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 20*time.Millisecond)
				defer cancel()
			}
		}
		dec, err := NewAutoClassifier(leg.model).Classify(ctx, signals)
		if err != nil {
			t.Fatalf("%s: 回退不应带 error: %v", leg.name, err)
		}
		mustValid(t, dec)
		if !dec.Fallback || dec.Confidence != 0 {
			t.Fatalf("%s: 应是 fallback/置信0, got %+v", leg.name, dec)
		}
		if dec.Difficulty != wantDiff || dec.ExecutionDepth != wantDepth {
			t.Fatalf("%s: 回退应按底线=(%s,%s), want (%s,%s)", leg.name, dec.Difficulty, dec.ExecutionDepth, wantDiff, wantDepth)
		}
		if dec.ExecutionTopology != db.TaskExecutionTopologySingle {
			t.Fatalf("%s: 回退拓扑应 single（不派生）: %s", leg.name, dec.ExecutionTopology)
		}
		if dec.Rationale == "" {
			t.Fatalf("%s: 回退理由必须留痕", leg.name)
		}
	}
}

// TestAutoClassifierZeroSignalCompatibility 旧任务兼容验证：存量任务没有
// 特征面（零值信号）时分类器不炸、产出与回退三元组同源/合法判定，且
// 成功路径零信号提案同样可落库——AUTO-05 存量行未带任何 AUTO 值，判定
// 面对它们只能是"同源默认档"，不允许发明新档位。
func TestAutoClassifierZeroSignalCompatibility(t *testing.T) {
	zero := TaskAutoFeatures{ScopeKnown: true}
	// 回退腿（模型不可用）：零信号底线=medium/standard/single 三元组。
	dec, err := NewAutoClassifier(&fakeClassifierModel{err: errors.New("down")}).Classify(context.Background(), zero)
	if err != nil {
		t.Fatalf("零信号回退 error: %v", err)
	}
	mustValid(t, dec)
	if dec.Difficulty != db.TaskDifficultyMedium || dec.ExecutionDepth != db.TaskExecutionDepthStandard || dec.ExecutionTopology != db.TaskExecutionTopologySingle {
		t.Fatalf("零信号回退应=三元组, got %+v", dec)
	}
	// 成功腿：零信号+合法提案，判定照常产出（不因无信号拒绝）。
	dec, err = NewAutoClassifier(&fakeClassifierModel{proposal: ClassificationProposal{
		Difficulty: "medium", ExecutionDepth: "standard",
		DifficultyReason: "常规目标", DepthReason: "常规覆盖", Confidence: 0.6,
	}}).Classify(context.Background(), zero)
	if err != nil {
		t.Fatalf("零信号成功腿 error: %v", err)
	}
	mustValid(t, dec)
	if dec.Fallback || dec.Difficulty != db.TaskDifficultyMedium || dec.ExecutionDepth != db.TaskExecutionDepthStandard {
		t.Fatalf("零信号成功腿形状漂移: %+v", dec)
	}
}
