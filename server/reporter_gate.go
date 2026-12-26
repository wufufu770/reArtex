package server

import (
	"regexp"
	"strconv"
	"strings"
)

// CARD-05：reporter 证据门。仅抑制「已证伪必然零产出」的 reporter LLM 空转
// （unverified 发现、同版本报告已存在），不修改 evidence_status 三态、不触碰
// 独立 retester 裁决（ErrFindingValidationSelfVerification 保持原样）。
type reportGateQuerier interface {
	FindingReportGate(findingID int64) (evidenceStatus string, evidenceVersion, reportVersion int64, hasReport bool, err error)
}

var reportFindingIDEvents = regexp.MustCompile(`"finding_id"\s*:\s*(\d+)`)

// shouldSkipReportFindingTrigger 决定一条 report_finding 工具事件是否可跳过 reporter 触发。
// 解析/读库失败一律 fail-open（返回 false=保持原触发行为），绝不因门控故障丢报告。
func shouldSkipReportFindingTrigger(agentKey, tool, toolOutput string, gate reportGateQuerier) bool {
	if tool != "report_finding" || !strings.Contains(strings.ToLower(agentKey), "reporter") || gate == nil {
		return false
	}
	m := reportFindingIDEvents.FindStringSubmatch(toolOutput)
	if len(m) < 2 {
		return false // 无法定位 finding ⇒ 保持原行为
	}
	id, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || id <= 0 {
		return false
	}
	status, evVer, repVer, hasReport, err := gate.FindingReportGate(id)
	if err != nil {
		return false // fail-open
	}
	if status == "unverified" {
		return true // E-03 尚未逐字验证，reporter 只会空转
	}
	if hasReport && repVer >= evVer {
		return true // 同版本报告已落库，避免重复渲染
	}
	return false
}
