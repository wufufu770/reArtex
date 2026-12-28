package server

// ARCH-2.3：WebFuzz 高价值门槛判定与异常响应证据挂载。
//   - 高价值标签词表固定为「登录/鉴权/上传/支付/参数敏感/状态变更」，
//     命中任一才允许自动触发；其余接口必须人工显式勾选（manual=true 或
//     high_value_tags 非空），禁止全量 fuzz。
//   - 异常响应（4xx/5xx/连接失败）通过 evidence.Store.Bind 挂进 evidence/，
//     从 finding_traffic_bindings 与 evidence/blobs 可查。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
)

// WebFuzz 高价值标签词表（ARCH-2.3 硬口径）。
const (
	webfuzzTagLogin          = "login"           // 登录
	webfuzzTagAuth           = "auth"            // 鉴权
	webfuzzTagUpload         = "upload"          // 上传
	webfuzzTagPayment        = "payment"         // 支付
	webfuzzTagSensitiveParam = "sensitive_param" // 参数敏感
	webfuzzTagStateChange    = "state_change"    // 状态变更
	webfuzzMaxPerTask        = 20                // 单任务 WebFuzz 次数上限
)

var webfuzzTagSet = map[string]bool{
	webfuzzTagLogin: true, webfuzzTagAuth: true, webfuzzTagUpload: true,
	webfuzzTagPayment: true, webfuzzTagSensitiveParam: true, webfuzzTagStateChange: true,
}

type webfuzzTagPattern struct {
	tag     string
	needles []string
}

// 纯确定性形态词表：只看方法/路径/参数名/头名，不调 LLM、不猜语义。
var webfuzzTagPatterns = []webfuzzTagPattern{
	{webfuzzTagLogin, []string{"login", "signin", "sign_in", "logon", "登录"}},
	{webfuzzTagAuth, []string{"auth", "oauth", "token", "session", "password", "passwd", "pwd",
		"otp", "2fa", "mfa", "authorization", "cookie", "鉴权", "认证"}},
	{webfuzzTagUpload, []string{"upload", "multipart/form-data", "attachment", "上传"}},
	{webfuzzTagPayment, []string{"payment", "pay", "checkout", "order", "transfer", "withdraw",
		"refund", "balance", "invoice", "cart", "支付", "订单", "转账"}},
	{webfuzzTagSensitiveParam, []string{"token=", "password=", "passwd=", "pwd=", "secret=",
		"api_key=", "apikey=", "id_card", "idcard", "phone=", "mobile=", "bank=", "account=",
		"credential=", "session=", "otp=", "sign=", "signature=", "ssn="}},
	{webfuzzTagStateChange, []string{"create", "update", "delete", "modify", "submit", "change",
		"reset", "bind", "register", "logout", "confirm", "cancel", "enable", "disable"}},
}

// normalizeWebfuzzTags 只收词表内标签、去重并稳定排序（人工勾选也按同一词表收口）。
func normalizeWebfuzzTags(tags []string) []string {
	seen := map[string]bool{}
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if webfuzzTagSet[t] {
			seen[t] = true
		}
	}
	out := make([]string, 0, len(seen))
	for t := range seen {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// webfuzzHighValueTags 从请求原文（方法 + URL + 头 + 体）与来源流量 URL 提取
// 高价值标签；未命中任何标签即不允许自动触发 WebFuzz。
func webfuzzHighValueTags(method, rawRequest, flowURL string) []string {
	lower := strings.ToLower(rawRequest + "\n" + flowURL)
	method = strings.ToUpper(strings.TrimSpace(method))
	tags := map[string]bool{}
	for _, p := range webfuzzTagPatterns {
		for _, needle := range p.needles {
			if strings.Contains(lower, needle) {
				tags[p.tag] = true
				break
			}
		}
	}
	// 非幂等方法一律属于状态变更（即使路径是短路径 /、/api/v1/item）。
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		tags[webfuzzTagStateChange] = true
	}
	out := make([]string, 0, len(tags))
	for t := range tags {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// webfuzzAnomalyStatus 判异常响应：连接失败（0）或 4xx/5xx。
func webfuzzAnomalyStatus(status int) bool {
	return status <= 0 || status >= 400
}

// bindWebfuzzEvidence 为异常响应在 evidence/ 落一条可查证据绑定。
// 返回 finding_traffic_bindings.id（>0 表示绑定成功）；失败只记录日志，
// 不回滚已经真实发生的重放事实。
func (s *Server) bindWebfuzzEvidence(ctx context.Context, run *mitmRun, taskID, findingHint int64,
	host, method string, status int, startTS int64, tags []string, trigger string) int64 {
	if run == nil || taskID <= 0 {
		return 0
	}
	exchangeID, err := webfuzzRecordedExchangeID(ctx, run, host, method, status, startTS)
	if err != nil || exchangeID == "" {
		log.Printf("[webfuzz] 异常响应未能在同一 MITM 索引定位 exchange（task=%d status=%d）: %v", taskID, status, err)
		return 0
	}
	store := evidence.New(s.m.pg, run.tr, filepath.Join(s.m.dir, "evidence"))
	findingID, err := s.webfuzzEvidenceFinding(ctx, store, taskID, findingHint, exchangeID, status, strings.Join(tags, ","), trigger)
	if err != nil || findingID <= 0 {
		log.Printf("[webfuzz] 异常响应证据 finding 准备失败（task=%d status=%d）: %v", taskID, status, err)
		return 0
	}
	note := fmt.Sprintf("WebFuzz 异常响应 status=%d trigger=%s tags=%s exchange=%s",
		status, trigger, strings.Join(tags, ","), exchangeID)
	list, err := store.Bind(ctx, findingID, []db.TrafficRef{{TrafficID: exchangeID, Role: "proof", Note: note}})
	if err != nil || list == nil || len(list.Bindings) == 0 {
		log.Printf("[webfuzz] evidence.Store.Bind 失败（task=%d finding=%d）: %v", taskID, findingID, err)
		return 0
	}
	return list.Bindings[0].ID
}

// webfuzzRecordedExchangeID 录制是异步落库：短暂轮询同一项目 MITM 索引，
// 找到本次重放对应的 exchange id（有 task 归属）。
func webfuzzRecordedExchangeID(ctx context.Context, run *mitmRun, host, method string, status int, startTS int64) (string, error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		var id string
		err := run.tr.DB().QueryRow(`SELECT id FROM exchanges
			WHERE host=? AND method=? AND status=? AND ts>=?
			ORDER BY ts DESC, rowid DESC LIMIT 1`, host, method, status, startTS-1).Scan(&id)
		if err == nil && id != "" {
			return id, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		if time.Now().After(deadline) {
			return "", sql.ErrNoRows
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (s *Server) webfuzzEvidenceFinding(ctx context.Context, store *evidence.Store,
	taskID, findingHint int64, exchangeID string, status int, tags, trigger string) (int64, error) {
	if findingHint > 0 {
		var ok bool
		if err := s.m.pg.QueryRow(`SELECT EXISTS(SELECT 1 FROM findings WHERE id=$1)`, findingHint).Scan(&ok); err == nil && ok {
			return findingHint, nil
		}
	}
	var findingID int64
	err := s.m.pg.QueryRow(`SELECT id FROM findings WHERE task_id=$1 ORDER BY id DESC LIMIT 1`, taskID).Scan(&findingID)
	if err == nil && findingID > 0 {
		return findingID, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	// 任务尚无 finding：为异常响应建一条待复核 finding 作为证据挂点（pending 态，
	// 不冒充已确认漏洞），再走 evidence.Store.Bind 绑定同一 exchange。
	var expID int64
	if err := s.m.pg.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, taskID).Scan(&expID); err != nil {
		return 0, err
	}
	rec, err := store.Record(ctx, db.RecordFindingInput{
		TaskID:        taskID,
		ExplorationID: expID,
		VulnClass:     "WEBFUZZ_ANOMALY",
		Name:          "WebFuzz 异常响应证据",
		Severity:      db.SeverityInfo,
		Summary: fmt.Sprintf("WebFuzz 异常响应（status=%d，trigger=%s，tags=%s，exchange=%s），待人工复核",
			status, trigger, tags, exchangeID),
		Worker: "webfuzz",
	}, nil)
	if err != nil {
		return 0, err
	}
	return rec.FindingID, nil
}
