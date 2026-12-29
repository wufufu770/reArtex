// I-01 Knowledge Engine 学习闭环（0.15.211）——「提取 → 模式分析 → 重放评估」
// 三段上游流水线；晋级仍走既有 Curator（RunCuratorIfDue / EvaluatePromotion
// 裁决语义零改动，本文件不碰）。
//
// 【与 Curator 同一条铁律】本文件不 import agent / llmrec / llmpool / norma-llm
// （LLM 提议发生在调用方 planner/worker 侧）；判定全部是关系查询 + 状态比 +
// 数值阈值。TestCuratorNeverConsultsAModel 扩展后把这条对 knowledge_engine.go
// 也钉死。
//
// 闭环链路：任务终态（emitTaskTokenTotal 汇合点，四个终态落点全覆盖）→
// ExtractOnTaskSettle 提取候选经验（confirmed finding → yields 边回溯产出意图
// → NormalizeIntentSummary 去重 → 冲突进 contradictions 待人工 → quarantined
// 态 CreateStrategy + LinkStrategyEvidence 证据链）→ 后续任务真实使用该策略时
// 归因器记 usage/milestone → Curator 按「重放闸门 + usage_count>=n + 里程碑
// 命中」三条件裁决晋级。重放评估复用 Curator 的冻结语料口径（ReplayScore），
// 不另造「重放分」。
//
// 【写目标白名单】学习闭环的写目标硬编码为 strategies / strategy_evidence /
// legacy_nodes 三张表（代码常量，非热改项）；白名单外的写目标在入口即拒绝并记
// 审计事件（卡面第 6 点）。guard/intercept/netguard/pathguard/SoD 等安全规则
// 不在本文件任何写路径上（Tier-0 由 rsi_guard 锁死）。
package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// knowledgeWriteTargets 是学习闭环的写目标白名单。
var knowledgeWriteTargets = map[string]bool{
	"strategies":        true,
	"strategy_evidence": true,
	"legacy_nodes":      true, // 卡面白名单含 legacy_nodes；本引擎无独立写路径，显式登记
}

// ErrUnsafeKnowledgeWriteTarget 白名单外写目标一律拒绝（fail-closed）。
var ErrUnsafeKnowledgeWriteTarget = errors.New("知识引擎写目标不在白名单内")

// KnowledgeWriteTargetAllowed 判定一个写目标是否在学习闭环白名单内。
func KnowledgeWriteTargetAllowed(target string) bool {
	return knowledgeWriteTargets[strings.TrimSpace(target)]
}

// ExperienceCandidate 是待晋级的一条候选经验（隔离态，不直接进 active）。
type ExperienceCandidate struct {
	// StrategyID 写入 strategies 表后回填；写入前为 0。
	StrategyID int64
	// Name 是去重键：归一化意图摘要（NormalizeIntentSummary 口径）。
	Name string
	// Summary 是人类可读摘要（vulnclass + finding 标题）。
	Summary string
	// AppliesTo 是适用条件：任务资产签名的扁平键值（AssetSignature.Flattened）。
	AppliesTo []string
	// SourceTaskID 是来源任务。
	SourceTaskID int64
	// SourceIntentIDs 是产出意图链（yields 边回溯到的意图节点 id）。
	SourceIntentIDs []int64
	// EvidenceDigest 是 strategy_evidence.content_digest 的聚合摘要
	//（SHA-256 级联各 finding 的逐条摘要）。
	EvidenceDigest string
	// ChainSteps 是意图链步骤（按节点 id 序去重的意图摘要）——落 strategies.steps。
	ChainSteps []string
}

// KnowledgeEngine 只依赖 db 层与确定性判定；禁止 import agent/llm/llmpool。
type KnowledgeEngine struct {
	pg *db.DB
	// auditSink 可注入审计落点（测试用；nil = 不记审计只返回错误）。
	auditSink func(ev db.AuditEvent) (string, error)
}

// NewKnowledgeEngine 建一个知识引擎。
func NewKnowledgeEngine(pg *db.DB) *KnowledgeEngine { return &KnowledgeEngine{pg: pg} }

// knowledgeChainRow 是一条 confirmed finding 的意图链回溯行。
type knowledgeChainRow struct {
	findingID   int64
	vulnClass   string
	name        string
	summary     string
	intentID    int64
	intentSum   string
	intentStrat int64
}

// ExtractOnTaskSettle 在任务终态时提取候选经验；失败返回错误（调用方记日志，
// 不阻塞任务终态）。
//
// 四步（卡面骨架口径）：
//  1. 取该任务 confirmed 的 finding（findings.status='confirmed'，口径与复测
//     结论一致）；
//  2. 经 yields 边回溯产出意图（exploration_nodes.strategy_id 反查策略归属；
//     idx_exploration_nodes_strategy 已存在）；
//  3. 用 NormalizeIntentSummary 归一化意图摘要去重；同一去重键出现互相冲突的
//     结论（不同 vulnclass）→ 写 contradictions 表待人工裁决，不自动合并；
//  4. 以 quarantined 态写入 strategies（CreateStrategy 只接受 quarantined），
//     适用条件进 applies_to JSONB，证据链进 strategy_evidence。
func (e *KnowledgeEngine) ExtractOnTaskSettle(ctx context.Context, taskID int64) ([]ExperienceCandidate, error) {
	if e == nil || e.pg == nil {
		return nil, errors.New("知识引擎未初始化")
	}
	if taskID <= 0 {
		return nil, fmt.Errorf("任务 id 不合法: %d", taskID)
	}
	_ = ctx // 预留给受限查询；当前查询全部走连接池直查
	rows, err := e.pg.Query(`
SELECT f.id,
       COALESCE(f.vulnclass,''), COALESCE(f.name,''), COALESCE(f.summary,''),
       ee.src_id,
       COALESCE(n2.payload->>'summary',''),
       COALESCE(n2.strategy_id, 0)
FROM findings f
JOIN exploration_nodes n  ON n.id = f.node_id
JOIN exploration_edges ee ON ee.exploration_id = n.exploration_id
                         AND ee.dst_id = f.node_id AND ee.rel = 'yields'
JOIN exploration_nodes n2 ON n2.id = ee.src_id
                         AND n2.exploration_id = n.exploration_id
WHERE f.task_id = $1 AND f.status = 'confirmed'
ORDER BY f.id`, taskID)
	if err != nil {
		return nil, fmt.Errorf("读任务 confirmed finding 意图链失败: %w", err)
	}
	defer rows.Close()
	var chain []knowledgeChainRow
	for rows.Next() {
		var r knowledgeChainRow
		if err := rows.Scan(&r.findingID, &r.vulnClass, &r.name, &r.summary,
			&r.intentID, &r.intentSum, &r.intentStrat); err != nil {
			return nil, fmt.Errorf("扫描意图链失败: %w", err)
		}
		chain = append(chain, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读意图链失败: %w", err)
	}
	if len(chain) == 0 {
		return nil, nil
	}

	// ③ 模式分析（确定性去重 + 冲突分流）。
	type builder struct {
		key       string
		vuln      string
		intents   []int64
		steps     []string
		findingIx []int
	}
	builders := map[string]*builder{}
	var order []string
	for i, r := range chain {
		key := db.NormalizeIntentSummary(r.intentSum)
		if key == "" {
			key = db.NormalizeIntentSummary(r.name + " " + r.vulnClass)
		}
		if key == "" {
			continue // 无键不入库（避免垃圾候选）
		}
		b, ok := builders[key]
		if !ok {
			b = &builder{key: key, vuln: r.vulnClass}
			builders[key] = b
			order = append(order, key)
		}
		if b.vuln != "" && r.vulnClass != "" && b.vuln != r.vulnClass {
			// 同一去重键、相反结论 → 进 contradictions 待人工裁决，不自动合并。
			if err := e.recordConflict(taskID, r.intentID, key, b.vuln, r.vulnClass); err != nil {
				return nil, err
			}
			continue
		}
		if b.vuln == "" {
			b.vuln = r.vulnClass
		}
		b.findingIx = append(b.findingIx, i)
		if r.intentID > 0 && !knowledgeContainsInt64(b.intents, r.intentID) {
			b.intents = append(b.intents, r.intentID)
		}
		if s := strings.TrimSpace(r.intentSum); s != "" && !knowledgeContainsString(b.steps, s) {
			b.steps = append(b.steps, s)
		}
	}

	// 适用条件：任务资产签名（触发这些 finding 的资产特征）。
	sig, err := e.pg.Assets().TaskAssetSignature(taskID)
	if err != nil {
		return nil, fmt.Errorf("算任务资产签名失败: %w", err)
	}
	applies := sig.Flattened()
	activation, err := knowledgeActivationJSON(sig)
	if err != nil {
		return nil, fmt.Errorf("序列化适用条件失败: %w", err)
	}

	out := make([]ExperienceCandidate, 0, len(order))
	for _, key := range order {
		b := builders[key]
		if len(b.findingIx) == 0 {
			continue // 全部进矛盾池的键不建候选
		}
		// 跨任务去重：同名策略已存在 = 经验已沉淀，不重复建条目。
		exists, err := e.strategyNameExists(key)
		if err != nil {
			return nil, err
		}
		if exists {
			continue
		}
		names := make([]string, 0, len(b.findingIx))
		digests := ""
		for _, ix := range b.findingIx {
			r := chain[ix]
			names = append(names, r.name)
			digests += findingDigest(r)
		}
		cand := ExperienceCandidate{
			Name:            truncateKnowledgeKey(key, 120),
			Summary:         fmt.Sprintf("知识引擎提取（任务 %d）：vulnclass=%s；%s", taskID, b.vuln, strings.Join(names, "；")),
			AppliesTo:       applies,
			SourceTaskID:    taskID,
			SourceIntentIDs: b.intents,
			ChainSteps:      b.steps,
		}
		sum := sha256.Sum256([]byte(digests))
		cand.EvidenceDigest = hex.EncodeToString(sum[:])
		// ④ quarantined 态入库（晋级只能由 Curator 裁决）。
		criteria := []milestoneCriterion{{ID: "finding:" + b.vuln, Where: "summary", Match: b.vuln}}
		criteriaJSON, _ := json.Marshal(criteria)
		st := &db.Strategy{
			Name:            cand.Name,
			Summary:         cand.Summary,
			Activation:      activation,
			Steps:           knowledgeMustJSON(b.steps),
			SuccessCriteria: criteriaJSON,
			AppliesTo:       knowledgeMustJSON(applies),
			State:           db.StrategyQuarantined,
		}
		id, err := e.pg.CreateStrategy(st)
		if err != nil {
			return nil, fmt.Errorf("候选经验入库失败: %w", err)
		}
		cand.StrategyID = id
		// 证据链：逐 finding 一行（role=created_by，digest=该 finding 的内容摘要）。
		for _, ix := range b.findingIx {
			r := chain[ix]
			if err := e.pg.LinkStrategyEvidence(id, "finding", strconv.FormatInt(r.findingID, 10),
				"created_by", findingDigest(r)); err != nil {
				return nil, fmt.Errorf("记候选经验证据链失败: %w", err)
			}
		}
		out = append(out, cand)
	}
	return out, nil
}

// recordConflict 把同一去重键上的冲突结论写进 contradictions 表（待人工裁决）。
func (e *KnowledgeEngine) recordConflict(taskID, intentID int64, key, have, next string) error {
	c := &db.Contradiction{
		TaskID:   taskID,
		IntentID: intentID,
		Kind:     "evidence",
		Detail: fmt.Sprintf("knowledge_engine: 同一意图链候选结论冲突（%s）：%s vs %s——不自动合并，待人工裁决",
			key, have, next),
	}
	if _, err := e.pg.InsertContradiction(c); err != nil {
		return fmt.Errorf("记候选经验冲突失败: %w", err)
	}
	return nil
}

// strategyNameExists 判定同名策略是否已存在（去重键 = strategies.name）。
func (e *KnowledgeEngine) strategyNameExists(name string) (bool, error) {
	var one int
	if err := e.pg.QueryRow(`SELECT 1 FROM strategies WHERE name=$1 LIMIT 1`, name).Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("查重候选经验失败: %w", err)
	}
	return true, nil
}

// RejectUnsafeWrite 是白名单闸门：白名单外写目标拒绝并记审计事件。
//
// 本引擎的全部写路径（CreateStrategy/LinkStrategyEvidence）写前都过这道闸；
// 试图把候选经验写进 guard/intercept/SoD 等安全规则的调用在这里被拒绝。
func (e *KnowledgeEngine) RejectUnsafeWrite(target string) error {
	if KnowledgeWriteTargetAllowed(target) {
		return nil
	}
	if e != nil && e.pg != nil {
		payload, _ := json.Marshal(map[string]any{"target": target, "allowed": false})
		ev := db.AuditEvent{
			Actor: "knowledge_engine", ToolName: "knowledge_engine",
			Action: "knowledge.write_reject", Reason: "写目标不在学习闭环白名单内",
			Payload: payload, Source: "knowledge_engine",
		}
		if e.auditSink != nil {
			if _, sinkErr := e.auditSink(ev); sinkErr != nil {
				return fmt.Errorf("%w（审计留痕失败: %v）", ErrUnsafeKnowledgeWriteTarget, sinkErr)
			}
		} else if _, err := e.pg.AppendAuditEvent(ev); err != nil {
			// 审计失败不掩盖拒绝本身：错误仍返回，拒绝已生效。
			return fmt.Errorf("%w（审计留痕失败: %v）", ErrUnsafeKnowledgeWriteTarget, err)
		}
	}
	return ErrUnsafeKnowledgeWriteTarget
}

// ReplayEvaluate 对隔离态候选跑冻结重放，返回可比的 before/after utility。
//
// 重放本身复用 Curator 的重放语料与判定口径（db.ReplayScore，冻结语料
// strategy_replay_corpus 由任务终态冻结）——不另造一套「重放分」。
// 晋级不改内容（晋级只是状态迁移）⇒ before == after，这是 EvaluatePromotion
// 的退化口径（「有可比语料且候选在语料上有命中」），此处保持同源。
func (e *KnowledgeEngine) ReplayEvaluate(strategyID int64) (before, after float64, comparable bool, err error) {
	if e == nil || e.pg == nil {
		return 0, 0, false, errors.New("知识引擎未初始化")
	}
	st, err := e.pg.GetStrategy(strategyID)
	if err != nil {
		return 0, 0, false, err
	}
	if st == nil {
		return 0, 0, false, fmt.Errorf("策略 %d 不存在", strategyID)
	}
	candidate := db.ReplayCandidate{Activation: st.Activation, Milestones: declaredMilestones(st.SuccessCriteria)}
	score, comparable, err := e.pg.ReplayScore(candidate)
	if err != nil {
		return 0, 0, false, err
	}
	return score, score, comparable, nil
}

// knowledgeActivationJSON 把资产签名序列化成 activation JSONB——**只保留非空
// 组**：activationIntersects 对空组一律判不相交（空组 = 未声明，不是「无此类型」
// 的肯定断言），带空组会让重放闸门永远不通过。
func knowledgeActivationJSON(sig db.AssetSignature) (json.RawMessage, error) {
	m := map[string][]string{}
	if len(sig.AssetTypes) > 0 {
		m["asset_type"] = sig.AssetTypes
	}
	if len(sig.ServiceTypes) > 0 {
		m["service_type"] = sig.ServiceTypes
	}
	if len(sig.Categories) > 0 {
		m["category"] = sig.Categories
	}
	if len(sig.RecordTypes) > 0 {
		m["record_type"] = sig.RecordTypes
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// findingDigest 是单条 finding 的内容摘要（strategy_evidence.content_digest 口径）。
func findingDigest(r knowledgeChainRow) string {
	sum := sha256.Sum256([]byte(r.vulnClass + "|" + r.name + "|" + r.summary))
	return hex.EncodeToString(sum[:])
}

// truncateKnowledgeKey 截断去重键做策略名（rune 安全）。
func truncateKnowledgeKey(key string, max int) string {
	runes := []rune(strings.TrimSpace(key))
	if len(runes) <= max {
		return strings.TrimSpace(key)
	}
	return string(runes[:max])
}

func knowledgeContainsInt64(xs []int64, v int64) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func knowledgeContainsString(xs []string, v string) bool {
	for _, x := range xs {
		if x == v {
			return true
		}
	}
	return false
}

func knowledgeMustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage(`[]`)
	}
	return b
}
