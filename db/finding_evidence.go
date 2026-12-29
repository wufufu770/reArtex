package db

import (
	"context"
	"fmt"
	"log"
)

// E-03（0.15.170）证据逐字比对的增量层。
//
// 现状裁决（卡面约束 2/7：先核对现状，冲突报告不脑补）：0.15.35 已落地同概念
// 机制——证据声明的真值环是 activity 表（agent/capture.go 把每次 tool_result
// 写一行），逐字比对是 evidence.VerifyEvidenceAgainstActivity（行级口径：
// ≥8 rune 前 8 行，扫描上限 500），状态列 findings.evidence_status 已存在
// （'na'/'verified'/'unverified'，DTO 已暴露，fail-closed：na=无可判上下文）。
// 本文件不另起平行环/平行列——只补两件 0.15.35 没有的：
//  1. ListActivityToolResults：把环读出来（原先环查询锁在 evidence 包 tx 内部），
//     供 E-05 队列在调度前重验；
//  2. SetFindingEvidenceStatus：状态生命周期原语（记录时一次性写入之外的
//     重验回写入口），复用 setFindingCol 连节点 payload 镜像一起更新。

// FindingEvidenceStatuses 是 findings.evidence_status 的合法取值（0.15.35 口径，
// 不引入第四态：'pending' 与 'na' 在 fail-closed 语义上同效，新状态只会是
// verified/unverified/na 三者之一）。
const FindingEvidenceStatusVerified = "verified"

// ListActivityToolResults 按探索取工具原始输出环（activity kind='tool_result'
// 的 detail 全文），最新的在前，供证据重验。explorationID<=0 返回空。
func (d *DB) ListActivityToolResults(ctx context.Context, explorationID int64, limit int) ([]string, error) {
	if explorationID <= 0 {
		return nil, nil
	}
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	rows, err := d.QueryContext(ctx, `
SELECT COALESCE(detail,'') FROM activity
WHERE exploration_id=$1 AND kind='tool_result'
ORDER BY id DESC LIMIT $2`, explorationID, limit)
	if err != nil {
		return nil, fmt.Errorf("读工具输出环: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SetFindingEvidenceStatus 重验回写 evidence_status 并镜像进节点 payload
// （setFindingCol，col 是受信常量）。合法值 = 0.15.35 三态；非法值拒绝——
// 静默写入未知状态会让 fail-closed 判定失去对照面。
//
// E-05 入队钩子：补证据转 verified 的瞬间自动补入队（卡面「E-03 验证通过后由
// 状态变更触发入队」）。best-effort：入队失败不影响状态回写（finding 已存在，
// 队列是异步增强），失败留 validation_enqueue_failed 审计（在入队函数内）。
func (d *DB) SetFindingEvidenceStatus(id int64, status string) (int64, error) {
	switch status {
	case "verified", "unverified", "na":
	default:
		return 0, fmt.Errorf("evidence_status 只能是 verified/unverified/na，收到 %q", status)
	}
	n, err := d.setFindingCol(id, "evidence_status", "evidence_status", status)
	if err == nil && status == FindingEvidenceStatusVerified {
		if ierr := d.EnqueueFindingValidationIfVerifiable(context.Background(), id); ierr != nil {
			log.Printf("[validation-queue] finding %d 入队失败（入队函数已尝试留痕）: %v", id, ierr)
		}
	}
	return n, err
}
