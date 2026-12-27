package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const FindingRetestAgentKey = "retester"

// FindingRetestNoVerdictReason 是 fail-conservative 的兜底文案：会话正常结束但
// 未调用 record_finding_retest_result 保存结论。分类器与写点引用同一常量。
const FindingRetestNoVerdictReason = "Agent 未保存复测结论，请查看会话后重新复测"

var ErrRetestNotRunning = errors.New("本次复测已结束或尚未开始，请从漏洞详情发起新的复测")

// FindingRetest is an immutable historical test once its conversation turn ends.
// Snapshot is only loaded for the agent, never sent with the history list.
type FindingRetest struct {
	ID             int64           `json:"id"`
	FindingID      int64           `json:"finding_id"`
	ConversationID *int64          `json:"conversation_id"`
	Status         string          `json:"status"`
	Verdict        string          `json:"verdict"`
	Notes          string          `json:"notes"`
	Snapshot       json.RawMessage `json:"snapshot,omitempty"`
	Summary        string          `json:"summary"`
	Evidence       string          `json:"evidence"`
	Error          string          `json:"error"`
	CreatedAt      time.Time       `json:"created_at"`
	StartedAt      *time.Time      `json:"started_at"`
	FinishedAt     *time.Time      `json:"finished_at"`
	// T8（方案 v10 §6 三期）：机械分层标注（与三态 verdict 正交，不改判它）。
	// EffectPreExisted：baseline 探测（proof 请求去掉攻击载荷打一次目标）发现
	//   「效果」本来就存在 → TRUE / 不存在 → FALSE / 未探测或不可判 → NULL。
	// Reproduced：本次复测是否复现的独立布尔标注（verdict='reproduced' ⇒ TRUE、
	//   'fixed' ⇒ FALSE、'inconclusive' ⇒ NULL）——供下游过滤/统计不必解析
	//   verdict 文本；它由 verdict 确定性推导，反过来永不改写 verdict。
	EffectPreExisted *bool `json:"effect_pre_existed"`
	Reproduced       *bool `json:"reproduced"`
}

const retestCols = `id, finding_id, conversation_id, status, verdict, notes, summary, evidence, error, created_at, started_at, finished_at, effect_pre_existed, reproduced`

// ActiveFindingRetest is the small status payload polled by the findings list.
// Finding IDs use the same string representation as the findings API.
type ActiveFindingRetest struct {
	ID             int64  `json:"id"`
	FindingID      int64  `json:"finding_id,string"`
	ConversationID int64  `json:"conversation_id"`
	Status         string `json:"status"`
}

func (d *DB) ListActiveFindingRetests(ctx context.Context) ([]ActiveFindingRetest, error) {
	rows, err := d.QueryContext(ctx, `SELECT id, finding_id, conversation_id, status FROM finding_retests
	WHERE status IN ('pending','running') AND conversation_id IS NOT NULL ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []ActiveFindingRetest{}
	for rows.Next() {
		var item ActiveFindingRetest
		if err := rows.Scan(&item.ID, &item.FindingID, &item.ConversationID, &item.Status); err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func scanRetest(row interface{ Scan(...any) error }) (*FindingRetest, error) {
	r := &FindingRetest{}
	err := row.Scan(&r.ID, &r.FindingID, &r.ConversationID, &r.Status, &r.Verdict, &r.Notes,
		&r.Summary, &r.Evidence, &r.Error, &r.CreatedAt, &r.StartedAt, &r.FinishedAt,
		&r.EffectPreExisted, &r.Reproduced)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// CreateFindingRetest atomically snapshots the source, creates its conversation
// and persists the first message. A finding row lock deduplicates simultaneous
// clicks across clients; an existing active run is returned without dispatching.
func (d *DB) CreateFindingRetest(ctx context.Context, findingID int64, notes string) (*FindingRetest, *Conversation, bool, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, false, err
	}
	defer tx.Rollback()
	var title string
	var snapshot []byte
	var findingTaskID sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(f.name,''), NULLIF(f.vulnclass,''), '未分类'),
	jsonb_build_object('finding', to_jsonb(f),
	 'assets', COALESCE((SELECT jsonb_agg(to_jsonb(a)) FROM assets a WHERE f.asset_ids @> to_jsonb(ARRAY[a.id])), '[]'::jsonb),
	 'constraints', COALESCE((SELECT jsonb_agg(to_jsonb(c)) FROM task_constraints c JOIN tasks t ON t.exploration_id=c.exploration_id WHERE t.id=f.task_id), '[]'::jsonb)),
	f.task_id
	FROM findings f WHERE f.id=$1 FOR UPDATE OF f`, findingID).Scan(&title, &snapshot, &findingTaskID)
	if err != nil {
		return nil, nil, false, err
	}
	r, err := scanRetest(tx.QueryRowContext(ctx, `SELECT `+retestCols+` FROM finding_retests WHERE finding_id=$1 AND status IN ('pending','running')`, findingID))
	if err != nil {
		return nil, nil, false, err
	}
	if r != nil {
		return r, nil, false, nil
	}
	// Keep the title within the same limit as ordinary conversations.
	if runes := []rune(title); len(runes) > 100 {
		title = string(runes[:100])
	}
	c, err := scanConv(tx.QueryRowContext(ctx, `INSERT INTO conversations(agent_key,title) VALUES ($1,$2) RETURNING `+convCols,
		FindingRetestAgentKey, fmt.Sprintf("复测 #%d · %s", findingID, title)))
	if err != nil {
		return nil, nil, false, err
	}
	// TASKCTX-1：复测会话的任务身份在同一事务里落到 conversations.task_id
	// （finding 的任务归属）⇒ turn 解析直接命中，不再依赖 chat_group/session
	// 反查（复测会话两者都没有）。finding 未挂任务时保持 NULL。
	//
	// 已知限制：这里补的只是任务身份，不改变工具闸门的政策判定——retester 的
	// TargetHint 为空时仍可能被 out_of_scope / normalizer_unavailable 拒；
	// 那是政策面，另卡评估，本卡不偷做。
	if findingTaskID.Valid && findingTaskID.Int64 > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE conversations SET task_id=$2 WHERE id=$1`, c.ID, findingTaskID.Int64); err != nil {
			return nil, nil, false, err
		}
	}
	r, err = scanRetest(tx.QueryRowContext(ctx, `INSERT INTO finding_retests(finding_id,conversation_id,notes,snapshot) VALUES ($1,$2,$3,$4) RETURNING `+retestCols,
		findingID, c.ID, strings.TrimSpace(notes), snapshot))
	if err != nil {
		return nil, nil, false, err
	}
	msg := r.InitialMessage()
	_, err = tx.ExecContext(ctx, `INSERT INTO conversation_activities(conversation_id,worker,kind,summary,detail) VALUES ($1,$2,'user',$3,$4)`,
		c.ID, FindingRetestAgentKey, fmt.Sprintf("请复测漏洞 #%d", findingID), msg)
	if err != nil {
		return nil, nil, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, nil, false, err
	}
	return r, &c, true, nil
}

func (r *FindingRetest) InitialMessage() string {
	msg := fmt.Sprintf("请复测漏洞 #%d。先调用 get_finding_retest_context 读取本会话关联的原始证据与约束，再执行针对性验证，最后调用 record_finding_retest_result 保存结论。", r.FindingID)
	if r.Notes != "" {
		msg += "\n\n本次复测补充说明：\n" + r.Notes
	}
	return msg
}

func (d *DB) ListFindingRetests(findingID int64) ([]*FindingRetest, error) {
	rows, err := d.Query(`SELECT `+retestCols+` FROM finding_retests WHERE finding_id=$1 ORDER BY id DESC`, findingID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*FindingRetest{}
	for rows.Next() {
		r, err := scanRetest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (d *DB) FindingRetestForConversation(ctx context.Context, conversationID int64) (*FindingRetest, error) {
	r, err := scanRetest(d.QueryRowContext(ctx, `SELECT `+retestCols+` FROM finding_retests WHERE conversation_id=$1`, conversationID))
	if err != nil || r == nil {
		return r, err
	}
	err = d.QueryRowContext(ctx, `SELECT snapshot FROM finding_retests WHERE id=$1`, r.ID).Scan(&r.Snapshot)
	return r, err
}

// FailPendingRetestForConversation seals a conversation's unfinished retest when
// the runner could not even load it — the retest ID is unknown on that path, so
// the conversation ID is the only handle. Without it a transient read error
// leaves the row 'pending' forever: the findings list keeps showing 复测中 and
// every later 发起复测 is deduped against a run that is not happening, with only
// a process restart (RecoverFindingRetests) able to clear it.
func (d *DB) FailPendingRetestForConversation(conversationID int64, reason string) error {
	_, err := d.Exec(`UPDATE finding_retests SET status='failed', error=$2, finished_at=now()
		WHERE conversation_id=$1 AND status IN ('pending','running')`, conversationID, reason)
	return err
}

func (d *DB) StartFindingRetest(ctx context.Context, id int64) (bool, error) {
	res, err := d.ExecContext(ctx, `UPDATE finding_retests SET status='running', started_at=now() WHERE id=$1 AND status='pending'`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// RecordFindingRetestResult never accepts a finding ID: ownership comes from the
// runtime conversation. Identical retries are safe; a second verdict is refused.
// T8（方案 v10 §6 三期）：落结论时同步产出独立的 reproduced 标注——由 verdict
// 确定性推导（reproduced⇒true / fixed⇒false / inconclusive⇒NULL），是给下游的
// 过滤/统计便利位；标注不是否决，永不改写三态 verdict 本身。
func (d *DB) RecordFindingRetestResult(ctx context.Context, conversationID int64, verdict, summary, evidence string) error {
	if verdict != "reproduced" && verdict != "fixed" && verdict != "inconclusive" {
		return errors.New("verdict 必须为 reproduced / fixed / inconclusive")
	}
	summary, evidence = strings.TrimSpace(summary), strings.TrimSpace(evidence)
	if summary == "" || evidence == "" {
		return errors.New("summary 与 evidence 不能为空；无法确认时说明实际检查及阻塞原因")
	}
	if len(summary) > 16000 || len(evidence) > 128000 {
		return errors.New("复测结论过长（summary ≤ 16KB，evidence ≤ 128KB）")
	}
	res, err := d.ExecContext(ctx, `UPDATE finding_retests SET verdict=$2,summary=$3,evidence=$4,reproduced=$5
WHERE conversation_id=$1 AND status='running' AND (verdict='' OR (verdict=$2 AND summary=$3 AND evidence=$4))`,
		conversationID, verdict, summary, evidence, reproducedOf(verdict))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrRetestNotRunning
	}
	// 独立复测判 reproduced 之后，证据等级可以按当初的自报升到 L4。
	// 没申请过更高档的记录保持原等级。刷新失败要返回：结论已经写下，
	// 相同 verdict 的重试仍会命中，调用方可以再刷一次。
	if verdict == "reproduced" {
		var findingID int64
		if err := d.QueryRowContext(ctx, `SELECT finding_id FROM finding_retests WHERE conversation_id=$1`, conversationID).Scan(&findingID); err != nil {
			return err
		}
		if err := d.RefreshFindingEvidenceLevel(findingID); err != nil {
			return err
		}
	}
	return nil
}

// reproducedOf 把三态 verdict 确定性映射成 reproduced 标注（inconclusive ⇒ NULL
// ——「没法确认」既不是复现也不是修复，标 NULL 而不是 false）。
func reproducedOf(verdict string) *bool {
	switch verdict {
	case "reproduced":
		t := true
		return &t
	case "fixed":
		f := false
		return &f
	}
	return nil
}

// SetFindingRetestBaseline 落 baseline 探测结论（T8）。effect 为 nil 表示本次
// 未探测/不可判（保持列 NULL——NULL 是合法状态，不与 FALSE 混淆）。幂等重写
// 安全：探测是确定性重放，晚到的结论覆盖早到的空值。
func (d *DB) SetFindingRetestBaseline(ctx context.Context, id int64, effect *bool) error {
	res, err := d.ExecContext(ctx, `UPDATE finding_retests SET effect_pre_existed=$2 WHERE id=$1`, id, effect)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("读取复测 baseline 更新行数失败: %w", err)
	}
	if n == 0 {
		return fmt.Errorf("复测记录 %d 不存在（baseline 结论未落库）", id)
	}
	return nil
}

// FinishFindingRetest seals the result. Cancellation/failure takes precedence
// over a staged verdict so an interrupted test cannot appear successfully fixed.
// Only a newly completed fixed verdict updates triage, in the same transaction.
func (d *DB) FinishFindingRetest(id int64, status, reason string) error {
	if status != "completed" && status != "failed" && status != "stopped" {
		return errors.New("invalid terminal retest status")
	}
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Lock the finding before the retest, matching creation and cascading deletion.
	var findingID int64
	err = tx.QueryRow(`SELECT f.id FROM findings f WHERE f.id=(SELECT finding_id FROM finding_retests WHERE id=$1) FOR UPDATE OF f`, id).Scan(&findingID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // Finding/retest already deleted.
	}
	if err != nil {
		return err
	}
	var finalStatus, verdict string
	// RETEST-OBS-1（0.18.123）：空 verdict 的固定文案后追加会话里最后一条错误摘要
	// （此前真实原因被固定文案覆盖，只能翻会话记录）。取不到就只用固定文案。
	var conversationID int64
	var lastConvErr string
	if err := tx.QueryRow(`SELECT COALESCE(conversation_id,0) FROM finding_retests WHERE id=$1`, id).Scan(&conversationID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // 复测记录已随 finding 删除，与上面的 FOR UPDATE 口径一致。
		}
		return err
	}
	if conversationID > 0 {
		// 无错误活动是常态（ErrNoRows），保持 lastConvErr 为空；其余读失败必须上抛，
		// 不能吞掉后把真实失败原因替换成固定文案。
		if err := tx.QueryRow(`SELECT left(summary,300) FROM conversation_activities
WHERE conversation_id=$1 AND is_error AND COALESCE(summary,'')<>'' ORDER BY id DESC LIMIT 1`, conversationID).Scan(&lastConvErr); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	err = tx.QueryRow(`UPDATE finding_retests SET
	status=CASE WHEN $2='completed' AND verdict='' THEN 'failed' ELSE $2 END,
	error=CASE WHEN $2='completed' AND verdict='' THEN '`+FindingRetestNoVerdictReason+`' || CASE WHEN $4 <> '' THEN '｜最后错误: ' || $4 ELSE '' END ELSE $3 END,
	finished_at=now() WHERE id=$1 AND status IN ('pending','running') RETURNING status,verdict`, id, status, reason, lastConvErr).Scan(&finalStatus, &verdict)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // A replay must not overwrite a later manual triage decision.
	}
	if err != nil {
		return err
	}
	if finalStatus == "completed" && verdict == "fixed" {
		// 走带通知的版本，与人工在详情页改状态共用同一套语义。
		//
		// 此前这里是裸的 UPDATE：复测判「已修复」时状态确实变了，但配了
		// on_status_change 的渠道完全收不到推送——状态在界面上悄悄变了，
		// 运维要打开平台才知道。状态更新与推送事件必须一起落库，
		// SetFindingStatusTx 内部处理了「状态没变就不登记」等细节。
		// 用 context.Background()：本函数整条都是无 ctx 的旧风格（d.Begin()/
		// tx.QueryRow/tx.Exec），没有可传递的取消信号，硬加一个 ctx 参数会
		// 牵动 server 侧调用点与多处测试，超出本次改动的范围。
		if _, _, _, _, err := SetFindingStatusTx(context.Background(), tx, findingID, FindingFixed); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// RetestFailureClass 把一条已终态/在途的复测记录机械分类成机器可读 code 与
// 面向人工的 detail（纯函数，不查库、不改写记录）。队列收割与测试共用。
func RetestFailureClass(r *FindingRetest) (code, detail string) {
	if r == nil {
		return "retest_execution_failed", "复测记录不存在"
	}
	switch {
	case r.Status == "completed" && r.Verdict != "":
		return "retest_completed", ""
	case r.Status == "failed" && r.Verdict == "" &&
		(r.Error == FindingRetestNoVerdictReason || strings.HasPrefix(r.Error, FindingRetestNoVerdictReason+"｜最后错误: ")):
		// RETEST-OBS-1：固定文案可带「｜最后错误: …」诊断后缀，分类不变；
		// 其它近似文案仍归执行失败（既有精确匹配纪律）。
		return "retest_no_verdict", "复测会话正常结束但未调用 record_finding_retest_result 保存结论"
	case r.Status == "failed":
		errText := r.Error
		if errText == "" {
			errText = "未知错误"
		}
		return "retest_execution_failed", "复测会话执行失败：" + errText
	case r.Status == "stopped":
		return "retest_stopped", "复测会话被停止/中断：" + r.Error
	case r.Status == "pending" || r.Status == "running":
		return "retest_in_progress", ""
	default:
		return "retest_in_progress", ""
	}
}

func (d *DB) RecoverFindingRetests() error {
	_, err := d.Exec(`UPDATE finding_retests SET status='stopped', error='服务重启，复测已中断，请重新发起', finished_at=now() WHERE status IN ('pending','running')`)
	return err
}
