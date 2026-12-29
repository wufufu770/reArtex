package db

import (
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"sync"
)

// worker 结构化共享知识访问层（D-04-W3，0.15.135）。
//
// 分工与纪律：
//   - DDL 走独立幂等文件 db/schema_worker_knowledge.sql（db/schema.sql 是
//     RESERVED），由 EnsureWorkerKnowledgeSchema 在启动期应用——与
//     EnsurePlanDagSchema 同款模式（受限运行角色建不了表，必须启动期用有 DDL
//     权限的连接建好）。
//   - 提取纪律（卡面）：结算点只做【确定性提取】——结论来源是 worker 交接轮
//     写的 handoff 事实（subtype=handoff），模板化截取，不调 LLM、不读聊天
//     记录；无 handoff 的意图不产知识行（不造第二套提取）。
//   - 注入纪律（卡面）：Top-N 按 confidence DESC 取，低于阈值的行不注入；
//     注入是提示辅助不是事实依据（图上 fact 才是权威）。生产现状（TOK-3）：
//     无晋升机制、confidence 恒 0.5 ⇒ 阈值过滤恒真、排序无差别，生产实际
//     上不筛选——详见 TopWorkerKnowledge 注释。
//   - 正交声明（N-9 裁决）：与 agent/memory.go（规则索引，append-only
//     RuleRef）互不替代——那是指向规则的索引，这是任务内工作知识。
//   - 键=exploration_id（与 plan_nodes 同约定，任务 1:1 探索）；不跨任务读取
//     由 WHERE exploration_id 保证。

var (
	//go:embed schema_worker_knowledge.sql
	workerKnowledgeSchemaSQL   string
	workerKnowledgeSchemaReady sync.Map // *sql.DB -> struct{}（每连接幂等一次）
)

// EnsureWorkerKnowledgeSchema 应用 worker_knowledge 的幂等 DDL。启动期由
// db.Open 调用（db/db.go 一行接线）；测试直连也可先调它。
func (d *DB) EnsureWorkerKnowledgeSchema() error {
	if _, ok := workerKnowledgeSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(workerKnowledgeSchemaSQL); err != nil {
		return fmt.Errorf("应用 worker knowledge schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	workerKnowledgeSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// WorkerKnowledge 是一条结构化共享知识行。
type WorkerKnowledge struct {
	ID             int64   `json:"id"`
	SourceIntentID int64   `json:"source_intent_id"` // 0 = 源意图已被删（ON DELETE SET NULL）
	Capability     string  `json:"capability"`
	Condition      string  `json:"condition"`
	Content        string  `json:"content"`
	Confidence     float64 `json:"confidence"`
	Status         string  `json:"status"`
}

// IntentHandoffSummary 读一个意图最新一条 handoff 事实的 payload.summary
// （worker 交接轮的结论摘要——知识提取的唯一确定性来源）。无 handoff / 摘要
// 为空 → ok=false（结算点据此跳过，不产知识行）。
func (s *ExplorationStore) IntentHandoffSummary(intentID int64) (string, bool, error) {
	if s == nil || s.db == nil {
		return "", false, fmt.Errorf("worker knowledge: store 为空")
	}
	var summary sql.NullString
	err := s.db.QueryRow(`SELECT n.payload->>'summary'
FROM exploration_edges e
JOIN exploration_nodes n ON n.id=e.dst_id AND n.exploration_id=e.exploration_id
WHERE e.exploration_id=$1 AND e.src_id=$2 AND e.rel=$3 AND n.kind=$4
  AND n.payload->>'subtype'='handoff'
ORDER BY n.id DESC LIMIT 1`,
		s.expID, intentID, RelYields, KindFact).Scan(&summary)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("worker knowledge: 读 handoff 摘要: %w", err)
	}
	return summary.String, summary.String != "", nil
}

// AddWorkerKnowledge 写一条 candidate 知识（confidence 初值 0.5，status 固定
// candidate——晋升机制留空不实现）。condition/content 由调用方先截断
// （安全要求：入库前定长，注入面不再放大）。
//
// 生产现状（TOK-3）：这里是 worker_knowledge 的唯一生产写入点，且没有任何
// 晋升/降级机制会改写 confidence 或 status——所以生产中每一行都恒为
// confidence=0.5、status='candidate'。
func (s *ExplorationStore) AddWorkerKnowledge(sourceIntentID int64, capability, condition, content string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("worker knowledge: store 为空")
	}
	var id int64
	err := s.db.QueryRow(`INSERT INTO worker_knowledge
(exploration_id, source_intent_id, capability, condition, content, confidence, status)
VALUES ($1, $2, $3, $4, $5, 0.5, 'candidate') RETURNING id`,
		s.expID, sourceIntentID, capability, condition, content).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("worker knowledge: 写入: %w", err)
	}
	return id, nil
}

// TopWorkerKnowledge 同任务 Top-N 结构化知识：confidence DESC（同分取新），
// 低于 minConfidence 的行不注入（卡面：低于 0.3 不注入——阈值由调用方传），
// retired 行永不注入。limit<=0 取 5（卡面默认）。跨任务隔离由
// WHERE exploration_id 保证（安全要求：不跨任务读取）。
//
// 生产现状（TOK-3）：写入端 confidence 恒 0.5 且无晋升机制，因此 minConfidence
// 在生产中不产生过滤（confidence >= $2 恒真）、ORDER BY confidence DESC 在
// 同分下也无差别——生产里实际取到的就是「最近 limit 条 candidate」（按
// id DESC）。过滤/排序机制本身可用，但只有测试通过手工 UPDATE confidence 才
// 覆盖到该语义；要等晋升机制落地后才会在生产中真正生效。
func (s *ExplorationStore) TopWorkerKnowledge(limit int, minConfidence float64) ([]*WorkerKnowledge, error) {
	if s == nil || s.db == nil {
		return nil, fmt.Errorf("worker knowledge: store 为空")
	}
	if limit <= 0 {
		limit = 5
	}
	rows, err := s.db.Query(`SELECT id, source_intent_id, capability, condition, content, confidence, status
FROM worker_knowledge
WHERE exploration_id=$1 AND status <> 'retired' AND confidence >= $2
ORDER BY confidence DESC, id DESC LIMIT $3`,
		s.expID, minConfidence, limit)
	if err != nil {
		return nil, fmt.Errorf("worker knowledge: Top-N 读: %w", err)
	}
	defer rows.Close()
	var out []*WorkerKnowledge
	for rows.Next() {
		k := &WorkerKnowledge{}
		var srcID sql.NullInt64
		if err := rows.Scan(&k.ID, &srcID, &k.Capability, &k.Condition, &k.Content, &k.Confidence, &k.Status); err != nil {
			return nil, fmt.Errorf("worker knowledge: 扫描: %w", err)
		}
		k.SourceIntentID = srcID.Int64
		out = append(out, k)
	}
	return out, rows.Err()
}
