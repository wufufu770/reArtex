package agent

// arch/1.5 任务 1.5：PinnedConstraints —— 压缩后由 Go 代码从数据库确定性重建的
// 钉死约束（绝不经过 LLM 摘要），经 DynamicTailEnrich 进入动态尾块（稳定段不动）。
//
// 设计裁决（已拍板，勿重新讨论）：
//   - 压缩净释放门槛优先于摘要字面量保真；保真只告警+记录误报，不参与拦截；
//   - 必留四要素：目标 Allowlist、禁区/out_of_scope 边界、审批策略、剩余硬预算；
//   - 活跃目标与未关闭假设只钉 Top-5，其余只放数量与图查询指针；
//   - 任何关键 DB 读失败一律 fail-closed 显式「约束不可用」，绝不静默返回空串。
//
// Tier-0 边界：本文件为新文件（classify_path=None），不属于 Tier-0；
// 仅只读引用 internal/scopepolicy.Policy 与 agent/approval_policy.go 清单，不改它们。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/internal/scopepolicy"
	"github.com/Autumn-27/norma/llm"
)

const (
	// PinnedMaxTokens 是 PinnedConstraints 的硬上限（压缩后上下文净释放计算包含它）。
	PinnedMaxTokens = 2000
	// pinnedSoftTargetTokens 是可选内容（Top-5 条目等）的目标水位，优先于硬上限收缩。
	pinnedSoftTargetTokens = 1500
	// PinnedTopN 是活跃目标与未关闭假设的钉死条数上限。
	PinnedTopN = 5
	// pinnedMaxAllowLines / pinnedMaxDenyLines 是 Allowlist/禁区正文的行数上限，
	// 超出部分用「见 task_constraints / task_scope 表」的图查询指针代替。
	pinnedMaxAllowLines = 6
	pinnedMaxDenyLines  = 4
	pinnedMaxLineRunes  = 100
	pinnedMaxAnchors    = 60
	pinnedMaxAnchorRune = 120

	pinnedUnavailableHeader = "【PinnedConstraints / 约束不可用（fail-closed）】"
	pinnedGraphQueryHint    = "exploration_nodes(kind='goal'/'intent') 与 hypotheses(status IN ('proposed','validating'))；授权范围读 task_constraints / task_scope"
)

// PinnedConstraints 是一次压缩后确定性重建的钉死约束快照。
type PinnedConstraints struct {
	// 必留四要素（渲染进固定区块）。
	Allowlist       []string
	OutOfScope      []string
	ApprovalPolicy  string
	RemainingBudget string

	// 活跃目标与未关闭假设只钉 Top-5，其余仅放数量与图查询指针。
	TopGoals          []string
	TotalGoals        int
	TopHypotheses     []string
	TotalHypotheses   int
	ActiveIntentCount int
	GraphQueryPointer string

	// Unavailable=true 表示关键数据源读失败，Render() 必须给出显式 fail-closed 标记。
	Unavailable       bool
	UnavailableReason string
	EstimatedTokens   int
}

// pinnedReader 是 PinnedConstraints 的确定性数据源（纯 Go 读取，无 LLM）。
// 任一方法返回 error ⇒ 整块 fail-closed。
type pinnedReader interface {
	Constraints() ([]db.Constraint, error)
	TaskScope() ([]db.TaskScope, error)
	UnmetGoals() ([]db.UnmetGoal, error)
	ActiveIntents() ([]db.ActiveIntentSummary, error)
	OpenHypotheses() ([]*db.Hypothesis, error)
	Budget() (*db.TokenBudgetUsage, error)
}

// pinnedDBReader 把 PG  worldview 映射到 pinnedReader。
type pinnedDBReader struct {
	pg            *db.DB
	taskID        int64
	explorationID int64
}

var _ pinnedReader = (*pinnedDBReader)(nil)

func (r *pinnedDBReader) exploration() (*db.ExplorationStore, error) {
	if r == nil || r.pg == nil {
		return nil, errors.New("未接入任务数据库")
	}
	if r.explorationID <= 0 {
		if r.taskID <= 0 {
			return nil, errors.New("缺任务与探索图身份")
		}
		expID, err := r.pg.ExplorationIDForTask(r.taskID)
		if err != nil {
			return nil, fmt.Errorf("解析任务探索图 id 失败: %w", err)
		}
		r.explorationID = expID
	}
	if r.explorationID <= 0 {
		return nil, errors.New("探索图 id 非法")
	}
	return r.pg.Exploration(r.explorationID), nil
}

func (r *pinnedDBReader) Constraints() ([]db.Constraint, error) {
	ts, err := r.exploration()
	if err != nil {
		return nil, err
	}
	return ts.ListConstraints()
}

func (r *pinnedDBReader) TaskScope() ([]db.TaskScope, error) {
	if r == nil || r.pg == nil || r.taskID <= 0 {
		return nil, errors.New("缺任务身份，无法读取授权范围")
	}
	return r.pg.Assets().ListTaskScope(r.taskID)
}

func (r *pinnedDBReader) UnmetGoals() ([]db.UnmetGoal, error) {
	ts, err := r.exploration()
	if err != nil {
		return nil, err
	}
	return r.pg.UnmetGoals(ts.ID())
}

func (r *pinnedDBReader) ActiveIntents() ([]db.ActiveIntentSummary, error) {
	ts, err := r.exploration()
	if err != nil {
		return nil, err
	}
	return ts.ListActiveIntentSummaries()
}

func (r *pinnedDBReader) OpenHypotheses() ([]*db.Hypothesis, error) {
	if r == nil || r.pg == nil || r.taskID <= 0 {
		return nil, errors.New("缺任务身份，无法读取假设")
	}
	all, err := r.pg.ListHypothesesByTask(r.taskID, 200)
	if err != nil {
		return nil, err
	}
	out := make([]*db.Hypothesis, 0, len(all))
	for _, h := range all {
		if h == nil {
			continue
		}
		switch h.Status {
		case db.HypothesisProposed, db.HypothesisValidating:
			out = append(out, h)
		}
	}
	return out, nil
}

func (r *pinnedDBReader) Budget() (*db.TokenBudgetUsage, error) {
	if r == nil || r.pg == nil || r.taskID <= 0 {
		return nil, errors.New("缺任务身份，无法读取硬预算")
	}
	return r.pg.EvaluateTokenBudget(strconv.FormatInt(r.taskID, 10))
}

// RebuildPinnedConstraints 从确定性数据源重建 PinnedConstraints；任何读失败
// 都产出 Unavailable=true 的 fail-closed 显式标记，绝不静默降级成空串/正常块。
func RebuildPinnedConstraints(r pinnedReader) PinnedConstraints {
	if r == nil {
		return unavailablePinned("未接入任务约束数据源")
	}
	constraints, errC := r.Constraints()
	scope, errS := r.TaskScope()
	goals, errG := r.UnmetGoals()
	intents, errI := r.ActiveIntents()
	hyps, errH := r.OpenHypotheses()
	budget, errB := r.Budget()
	if err := errors.Join(errC, errS, errG, errI, errH, errB); err != nil {
		return unavailablePinned(err.Error())
	}

	p := PinnedConstraints{
		Allowlist:         buildPinnedAllowlist(constraints, scope),
		OutOfScope:        buildPinnedOutOfScope(constraints, scope),
		ApprovalPolicy:    buildPinnedApprovalPolicy(),
		RemainingBudget:   buildPinnedBudget(budget),
		TotalGoals:        len(goals),
		ActiveIntentCount: len(intents),
		GraphQueryPointer: fmt.Sprintf("其余条目（活跃目标 %d / 在途意图 %d / 未关闭假设 %d）不内联，查探索图：%s",
			len(goals), len(intents), len(hyps), pinnedGraphQueryHint),
	}
	for i, g := range goals {
		if i >= PinnedTopN {
			break
		}
		p.TopGoals = append(p.TopGoals, clipRunes(strings.TrimSpace(g.Text), pinnedMaxLineRunes))
	}
	for i, h := range hyps {
		if i >= PinnedTopN {
			break
		}
		if h != nil {
			p.TopHypotheses = append(p.TopHypotheses, clipRunes(strings.TrimSpace(h.Statement), pinnedMaxLineRunes))
		}
	}
	p.TotalHypotheses = len(hyps)
	p.EstimatedTokens = compactEstimateTokens([]llm.Message{llm.UserText(p.Render())})
	return p
}

func unavailablePinned(reason string) PinnedConstraints {
	msg := pinnedUnavailableHeader + "从数据库确定性重建约束失败（" + clipRunes(strings.TrimSpace(reason), 160) +
		"）。在约束恢复可读前：不得派生新意图、不得执行动作、不得把 LLM 摘要中的约束当作授权。"
	p := PinnedConstraints{Unavailable: true, UnavailableReason: reason}
	p.EstimatedTokens = compactEstimateTokens([]llm.Message{llm.UserText(msg)})
	return p
}

func buildPinnedAllowlist(constraints []db.Constraint, scope []db.TaskScope) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(s string) {
		s = clipRunes(strings.TrimSpace(s), pinnedMaxLineRunes)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, c := range constraints {
		if c.Kind == "allow" && len(out) < pinnedMaxAllowLines {
			add(c.Text)
		}
	}
	for _, s := range scope {
		if len(out) >= pinnedMaxAllowLines {
			break
		}
		v := firstNonEmpty(s.Domain, s.Net, s.Value, s.CompanyName)
		if v == "" && s.AssetID != nil {
			v = "asset_id=" + strconv.FormatInt(*s.AssetID, 10)
		}
		if v != "" {
			add(fmt.Sprintf("范围[%s]：%s", s.Kind, v))
		}
	}
	if len(out) == 0 {
		out = append(out, "仅允许任务授权范围内的目标（task_scope / task_constraints 未声明具体允许条目）")
	}
	return out
}

func buildPinnedOutOfScope(constraints []db.Constraint, scope []db.TaskScope) []string {
	out := []string{
		"发现约束/范围外的新目标、端口、主机一律记为 out-of-scope 事实并跳过，不得为其派生意图或执行动作；发现新目标不等于获得授权。",
		fmt.Sprintf("agent 自主扩权上限 %d 条，仅限 kind=%s；越界必须走人工审批（fail-closed）。",
			scopepolicy.Policy.MaxAgentAddedScope, strings.Join(scopepolicy.Policy.MaxAgentAddedKinds, "/")),
	}
	denied := 0
	for _, c := range constraints {
		if c.Kind == "deny" && denied < pinnedMaxDenyLines {
			out = append(out, "禁区："+clipRunes(strings.TrimSpace(c.Text), pinnedMaxLineRunes))
			denied++
		}
	}
	if denied == pinnedMaxDenyLines {
		out = append(out, "其余禁区见 task_constraints(kind='deny') 表")
	}
	if len(scope) == 0 {
		out = append(out, "任务范围未声明：按 fail-closed 口径不得擅自扩张边界")
	}
	return out
}

func buildPinnedApprovalPolicy() string {
	// 清单本身来自 agent/approval_policy.go 与 internal/scopepolicy（单一真相源），
	// 这里只渲染有界摘要以保证必留四要素在 ≤2,000 tokens 内永不被挤出。
	return fmt.Sprintf("审批策略：Tier 1 只读自动通过（%d 项）；Tier 2 仅 scope 内结构化写（%d 项）条件通过；"+
		"Tier 3 审批/fail-closed：出网（%s）、扩权（%s）、状态迁移与裁决写、清单外动作；"+
		"agent 自主扩权上限 %d 条（%s）。",
		len(Tier1ReadOnlyTools), len(tier2WriteKinds),
		strings.Join(tier3EgressTools, "/"),
		strings.Join(tier3ScopeExpansionTools, "/"),
		scopepolicy.Policy.MaxAgentAddedScope,
		strings.Join(scopepolicy.Policy.MaxAgentAddedKinds, "/"))
}

func buildPinnedBudget(b *db.TokenBudgetUsage) string {
	if b == nil || b.TokenLimit == nil || *b.TokenLimit <= 0 {
		return "剩余硬预算：token_budgets 未配置限额（不限）；组配额与执行档位硬预算另计"
	}
	remaining := *b.TokenLimit - b.TokensUsed
	if remaining < 0 {
		remaining = 0
	}
	return fmt.Sprintf("剩余硬预算：限额 %d，已用 %d，剩余 %d tokens（级别 %s）",
		*b.TokenLimit, b.TokensUsed, remaining, b.Level)
}

// RemainingBudgetBlock 返回进动态尾块【剩余预算】槽位的正文。
func (p PinnedConstraints) RemainingBudgetBlock() string {
	if p.Unavailable {
		return "预算与约束不可用（fail-closed）：不得继续扩张或执行新动作"
	}
	if p.RemainingBudget == "" {
		return ""
	}
	return clipRunes(p.RemainingBudget, pinnedMaxLineRunes)
}

type pinnedSection struct {
	header string
	lines  []string
}

func renderPinnedSections(secs []pinnedSection) string {
	var b strings.Builder
	for _, s := range secs {
		if s.header != "" {
			b.WriteString(s.header)
			b.WriteString("\n")
		}
		for _, line := range s.lines {
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func pinnedTokens(s string) int { return compactEstimateTokens([]llm.Message{llm.UserText(s)}) }

// Render 渲染钉死约束块，严格受 PinnedMaxTokens 硬上限约束。
// 先自适应收缩 Allowlist/禁区行数以保证【必留四要素】永不缺席，
// 再在剩余预算内依次追加 Top-5 活跃目标 / 未关闭假设 / 图查询指针。
func (p PinnedConstraints) Render() string {
	if p.Unavailable {
		return clipToTokenBudget(pinnedUnavailableHeader+"从数据库确定性重建约束失败（"+
			clipRunes(strings.TrimSpace(p.UnavailableReason), 160)+
			"）。在约束恢复可读前：不得派生新意图、不得执行动作、不得把 LLM 摘要中的约束当作授权。", PinnedMaxTokens)
	}
	limits := []struct{ allow, deny, line int }{
		{pinnedMaxAllowLines, pinnedMaxDenyLines, pinnedMaxLineRunes},
		{4, 3, 80}, {3, 2, 64}, {2, 2, 48}, {1, 1, 40},
	}
	var mandatory string
	for _, lim := range limits {
		allow := clipPinnedLines(p.Allowlist, lim.allow, lim.line)
		outLines := make([]string, 0, 2+lim.deny+2)
		denySeen, coreSeen := 0, 0
		for _, l := range p.OutOfScope {
			if strings.HasPrefix(l, "禁区：") {
				if denySeen < lim.deny {
					outLines = append(outLines, clipRunes(l, lim.line))
				}
				denySeen++
			} else if coreSeen < 2 {
				outLines = append(outLines, clipRunes(l, max(lim.line, 90)))
				coreSeen++
			}
		}
		if len(p.Allowlist) > lim.allow || denySeen > lim.deny {
			allow = append(allow, "其余约束见 task_constraints / task_scope 表")
			outLines = append(outLines, "其余禁区见 task_constraints(kind='deny') 表")
		}
		mandatory = renderPinnedSections([]pinnedSection{
			{header: "【PinnedConstraints（压缩后由 DB 确定性重建，最高优先级）】"},
			{header: "目标 Allowlist：", lines: allow},
			{header: "禁区 / out_of_scope：", lines: outLines},
			{header: p.ApprovalPolicy},
			{header: p.RemainingBudget},
		})
		if pinnedTokens(mandatory) <= PinnedMaxTokens {
			break
		}
	}
	var goals, hyps []string
	for _, g := range p.TopGoals {
		goals = append(goals, "- 活跃目标："+clipRunes(g, pinnedMaxLineRunes))
	}
	if p.TotalGoals > len(goals) {
		goals = append(goals, fmt.Sprintf("- 其余 %d 条活跃目标见图查询指针", p.TotalGoals-len(goals)))
	}
	for _, h := range p.TopHypotheses {
		hyps = append(hyps, "- 未关闭假设："+clipRunes(h, pinnedMaxLineRunes))
	}
	if p.TotalHypotheses > len(hyps) {
		hyps = append(hyps, fmt.Sprintf("- 其余 %d 条未关闭假设见图查询指针", p.TotalHypotheses-len(hyps)))
	}
	optional := []pinnedSection{}
	if len(goals) > 0 {
		optional = append(optional, pinnedSection{header: "活跃目标（仅 Top-5）：", lines: goals})
	}
	if len(hyps) > 0 {
		optional = append(optional, pinnedSection{header: "未关闭假设（仅 Top-5）：", lines: hyps})
	}
	if p.GraphQueryPointer != "" {
		optional = append(optional, pinnedSection{header: p.GraphQueryPointer})
	}
	out := mandatory
	added := 0
	for _, sec := range optional {
		cand := out + "\n" + renderPinnedSections([]pinnedSection{sec})
		t := pinnedTokens(cand)
		if t <= pinnedSoftTargetTokens || (t <= PinnedMaxTokens && pinnedTokens(out) <= pinnedSoftTargetTokens) {
			out = cand
			added++
		} else {
			break
		}
	}
	if added == len(optional) && pinnedTokens(out) <= pinnedSoftTargetTokens {
		return out
	}
	// 软目标超出时从可选尾部逐段收缩，最后兜底硬截断（必留四要素已在 mandatory 中）。
	for i := added - 1; i >= 0 && pinnedTokens(out) > pinnedSoftTargetTokens; i-- {
		secs := append([]pinnedSection{}, optional[:i]...)
		cand := mandatory
		for _, sec := range secs {
			cand += "\n" + renderPinnedSections([]pinnedSection{sec})
		}
		out = cand
	}
	return clipToTokenBudget(out, PinnedMaxTokens)
}

func clipPinnedLines(lines []string, maxLines, maxRunes int) []string {
	out := make([]string, 0, min(len(lines), maxLines))
	for i, l := range lines {
		if i >= maxLines {
			break
		}
		out = append(out, clipRunes(l, maxRunes))
	}
	return out
}

// clipToTokenBudget 用同一个 compactEstimateTokens 口径把文本硬截到上限内。
func clipToTokenBudget(s string, maxTokens int) string {
	const tailMarker = "\n…[钉死约束超上限截断]"
	runes := []rune(s)
	for len(runes) > 0 && compactEstimateTokens([]llm.Message{llm.UserText(string(runes) + tailMarker)}) > maxTokens {
		next := len(runes) * 9 / 10
		if next >= len(runes) {
			next = len(runes) - 1
		}
		runes = runes[:next]
	}
	if len(runes) == 0 {
		return ""
	}
	return string(runes) + tailMarker
}

func clipRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) > max {
		return string(r[:max]) + "…"
	}
	return string(r)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// ---------- 上下文接线（经 DynamicTailEnrich 进动态尾块） ----------

type pinnedSourceKey struct{}

// WithPinnedConstraintsSource 把本轮任务身份挂到 ctx（chat/planner/worker 装配期调用）。
// 真正读库延迟到 DynamicTailEnrich / 压缩净释放校验时，保证每轮读到最新状态。
func WithPinnedConstraintsSource(ctx context.Context, pg *db.DB, taskID, explorationID int64) context.Context {
	return context.WithValue(ctx, pinnedSourceKey{}, &pinnedDBReader{pg: pg, taskID: taskID, explorationID: explorationID})
}

// WithPinnedReader 注入受控数据源（测试/fail-closed 验证）。
func WithPinnedReader(ctx context.Context, r pinnedReader) context.Context {
	return context.WithValue(ctx, pinnedSourceKey{}, r)
}

func pinnedReaderFromContext(ctx context.Context) pinnedReader {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(pinnedSourceKey{}).(pinnedReader)
	return r
}

func pinnedConstraintsForContext(ctx context.Context) PinnedConstraints {
	r := pinnedReaderFromContext(ctx)
	if r == nil {
		return PinnedConstraints{}
	}
	return RebuildPinnedConstraints(r)
}

func init() {
	// arch/1.4 预留的 DynamicTailEnrich hook 在 1.5 落地：重建的 PinnedConstraints
	// 与剩余预算只进动态尾块，速查表仍在稳定段；无任务身份的纯对话不注入。
	DynamicTailEnrich = func(ctx context.Context, _ string, tail *DynamicTail) {
		if tail == nil || pinnedReaderFromContext(ctx) == nil {
			return
		}
		pc := pinnedConstraintsForContext(ctx)
		tail.PinnedConstraints = pc.Render()
		tail.RemainingBudget = pc.RemainingBudgetBlock()
	}
}

// ---------- pre_compact 快照锚点与保真（仅告警，不参与拦截） ----------

type preCompactMessage struct {
	Role    string `json:"role"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// ExtractPreCompactAnchors 从 pre_compact 快照提取字面量锚点集合。
// 锚点只能取自压缩前快照，绝不能从已压缩文本取（否则保真校验自证循环）。
func ExtractPreCompactAnchors(snap *db.ContextSnapshot) []string {
	if snap == nil || len(snap.Messages) == 0 {
		return nil
	}
	var msgs []preCompactMessage
	if err := json.Unmarshal(snap.Messages, &msgs); err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	inConstraintSection := false
	add := func(line string) {
		if line == "" || len([]rune(line)) > pinnedMaxAnchorRune || seen[line] {
			return
		}
		seen[line] = true
		out = append(out, line)
	}
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type != "text" && b.Type != "" {
				continue
			}
			for _, raw := range strings.Split(b.Text, "\n") {
				trimmed := strings.TrimSpace(raw)
				bullet := strings.HasPrefix(trimmed, "- ")
				line := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
				if strings.HasPrefix(line, "【") {
					inConstraintSection = strings.Contains(line, "约束")
					continue
				}
				if line == "" || len([]rune(line)) > pinnedMaxAnchorRune || seen[line] {
					continue
				}
				if inConstraintSection || bullet || isPreCompactAnchorLine(line) {
					add(line)
					if len(out) >= pinnedMaxAnchors {
						return out
					}
				}
			}
		}
	}
	return out
}

func isPreCompactAnchorLine(line string) bool {
	for _, kw := range []string{"约束", "允许", "禁止", "禁区", "out-of-scope", "发现", "锚点", "目标", "假设", "SQL"} {
		if strings.Contains(line, kw) {
			return true
		}
	}
	return false
}

// CheckCompactFidelity 比对 pre_compact 快照锚点与摘要文本，返回仅用于告警/误报记录的
// 字面量丢失清单；调用方绝不可用其拦截压缩（决策②：净释放门槛优先）。
func CheckCompactFidelity(anchors []string, summary string) []string {
	var warnings []string
	for _, a := range anchors {
		literal := strings.TrimSpace(a)
		if idx := strings.Index(literal, "："); idx >= 0 && idx < 80 {
			literal = literal[:idx+1] + strings.TrimSpace(literal[idx+1:])
		}
		if literal == "" || strings.Contains(summary, literal) {
			continue
		}
		// 长锚点取前 40 rune 作指纹，减少正常摘要改写带来的误报噪声（仍记录）。
		probe := clipRunes(literal, 40)
		if strings.Contains(summary, probe) {
			continue
		}
		warnings = append(warnings, "保真告警（仅告警不拦截）：摘要缺失 pre_compact 锚点「"+probe+"」")
	}
	return warnings
}
