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

// webfuzzExchange 是本次重放在同一 MITM 索引里定位到的、带任务/意图归属的交换。
type webfuzzExchange struct {
	ID   string
	URL  string
	Host string
}

// bindWebfuzzEvidence 为异常响应在 evidence/ 落一条可查证据绑定。
// 返回 finding_traffic_bindings.id（>0 表示绑定成功）；无同任务/同 host 关联
// finding 时只落 anomaly 不挂证（返回 0），失败只记录日志，不回滚已发生的重放事实。
func (s *Server) bindWebfuzzEvidence(ctx context.Context, run *mitmRun, taskID, intentID, findingHint int64,
	host, method string, status int, startTS int64, tags []string, trigger string) int64 {
	if run == nil || taskID <= 0 {
		return 0
	}
	host = strings.ToLower(strings.TrimSpace(host))
	ex, err := webfuzzRecordedExchangeID(ctx, run, taskID, intentID, host, method, status, startTS)
	if err != nil || ex.ID == "" {
		log.Printf("[webfuzz] 异常响应未能在同一 MITM 索引定位本任务 exchange（task=%d intent=%d status=%d）: %v",
			taskID, intentID, status, err)
		return 0
	}
	store := evidence.New(s.m.pg, run.tr, filepath.Join(s.m.dir, "evidence"))
	findingID, bind, err := s.webfuzzEvidenceFinding(ctx, store, taskID, findingHint, ex, status, strings.Join(tags, ","), trigger)
	if err != nil {
		log.Printf("[webfuzz] 异常响应证据 finding 准备失败（task=%d status=%d）: %v", taskID, status, err)
		return 0
	}
	if !bind || findingID <= 0 {
		log.Printf("[webfuzz] 无同任务同 host 关联 finding，只落 anomaly 不挂证（task=%d status=%d hint=%d）",
			taskID, status, findingHint)
		return 0
	}
	note := fmt.Sprintf("WebFuzz 异常响应 status=%d trigger=%s tags=%s exchange=%s",
		status, trigger, strings.Join(tags, ","), ex.ID)
	list, err := store.Bind(ctx, findingID, []db.TrafficRef{{TrafficID: ex.ID, Role: "proof", Note: note}})
	if err != nil || list == nil || len(list.Bindings) == 0 {
		log.Printf("[webfuzz] evidence.Store.Bind 失败（task=%d finding=%d）: %v", taskID, findingID, err)
		return 0
	}
	return list.Bindings[0].ID
}

// webfuzzRecordedExchangeID 录制是异步落库：短暂轮询同一项目 MITM 索引，
// 找到本次重放对应的 exchange id。P1-6：必须带 egress_task_id 谓词（不跨任务
// 借 exchange），且本次重放带活动意图时同时校验 intent_id，与 2.2 归属链路一致。
func webfuzzRecordedExchangeID(ctx context.Context, run *mitmRun, taskID, intentID int64,
	host, method string, status int, startTS int64) (webfuzzExchange, error) {
	query := `SELECT id, COALESCE(url,'') FROM exchanges
		WHERE egress_task_id=? AND host=? AND method=? AND status=? AND ts>=?`
	args := []any{taskID, host, method, status, startTS - 1}
	if intentID > 0 {
		query += ` AND intent_id=?`
		args = append(args, intentID)
	}
	query += ` ORDER BY ts DESC, rowid DESC LIMIT 1`
	deadline := time.Now().Add(2 * time.Second)
	for {
		var ex webfuzzExchange
		err := run.tr.DB().QueryRowContext(ctx, query, args...).Scan(&ex.ID, &ex.URL)
		ex.Host = host
		if err == nil && ex.ID != "" {
			return ex, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return webfuzzExchange{}, err
		}
		if time.Now().After(deadline) {
			return webfuzzExchange{}, sql.ErrNoRows
		}
		select {
		case <-ctx.Done():
			return webfuzzExchange{}, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// webfuzzFindingTextSQL 为卡4右边界修复的 finding 文本公共片段。
const webfuzzFindingTextSQL = `lower(COALESCE(f.name,'') || ' ' || COALESCE(f.summary,'') || ' ' || COALESCE(f.evidence,'') || ' ' || COALESCE(f.report,''))`

// webfuzzHostSuffixMatch 用纯 strpos 判断 textExpr 中出现的 "://host" 是否紧跟
// 合法右边界：'/'、':'、'?'、'#'、空格或串尾（用 right(...)=... 精确比较，
// 不用 LIKE 以免 host 里的 _ / % 被当通配符）。不用正则 ⇒ host 中 . ( ) | * 等
// 字符一律按字面比较，不会放宽相关性门、抛正则语法错或触发 ReDoS。
// hostPlaceholder 为 $2 占位符，textExpr 为固定列/表达式，不接受外部输入。
func webfuzzHostSuffixMatch(textExpr, hostPlaceholder string) string {
	token := `'://' || lower(` + hostPlaceholder + `)`
	return `(strpos(` + textExpr + `, ` + token + ` || '/') > 0
	 OR strpos(` + textExpr + `, ` + token + ` || ':') > 0
	 OR strpos(` + textExpr + `, ` + token + ` || '?') > 0
	 OR strpos(` + textExpr + `, ` + token + ` || '#') > 0
	 OR strpos(` + textExpr + `, ` + token + ` || ' ') > 0
	 OR right(` + textExpr + `, length(` + token + `)) = ` + token + `)`
}

// webfuzzFindingHostMatch 判断 finding 是否与本次 host/URL 相关：
// 文本（name/summary/evidence/report）出现 host，或其同任务证据快照的 URL
// 命中 host / 本次 exchange URL。全部值经占位符绑定，不做 SQL 拼接。
// $1=taskID，$2=host，$3=exchange URL。
var webfuzzFindingHostMatch = `(
	(strpos(' ' || ` + webfuzzFindingTextSQL + ` || ' ',
	       ' ' || lower($2) || ' ') > 0
	 OR strpos(' ' || ` + webfuzzFindingTextSQL + ` || ' ',
	       ' ' || lower($2) || ':') > 0
	 OR ` + webfuzzHostSuffixMatch(webfuzzFindingTextSQL, "$2") + `)
	OR EXISTS (
		SELECT 1 FROM finding_traffic_bindings b
		JOIN traffic_evidence_snapshots s ON s.id=b.snapshot_id
		WHERE b.finding_id=f.id AND s.task_id=$1
		  AND (` + webfuzzHostSuffixMatch(`lower(s.url)`, "$2") + ` OR lower(s.url)=lower($3))
	)
)`

// webfuzzEvidenceFinding 解析可挂证的 finding。返回 (findingID, bind, err)：
//   - findingHint>0：必须属于 chosenTask 且与本次 host/URL 相关，否则拒绝（bind=false，
//     不落新 finding、不挂证）；
//   - findingHint<=0：优先取同任务中与本次 host/URL 相关的 finding（快照 URL 匹配优先）；
//     无任何匹配则只建一条待复核的 WEBFUZZ_ANOMALY anomaly finding（不传 refs、
//     不生成 finding_traffic_bindings），bind=false，绝不盲绑「该任务最新 finding」。
func (s *Server) webfuzzEvidenceFinding(ctx context.Context, store *evidence.Store,
	taskID, findingHint int64, ex webfuzzExchange, status int, tags, trigger string) (int64, bool, error) {
	if ex.Host == "" {
		return 0, false, nil
	}
	if findingHint > 0 {
		var ok bool
		err := s.m.pg.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM findings f
			WHERE f.id=$4 AND f.task_id=$1 AND `+webfuzzFindingHostMatch+`
		)`, taskID, ex.Host, ex.URL, findingHint).Scan(&ok)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			log.Printf("[webfuzz] findingHint=%d 不属于任务 %d 或与本次 host/URL 无关，拒绝挂证", findingHint, taskID)
			return 0, false, nil
		}
		return findingHint, true, nil
	}
	var findingID int64
	err := s.m.pg.QueryRowContext(ctx, `
		SELECT f.id FROM findings f
		WHERE f.task_id=$1 AND `+webfuzzFindingHostMatch+`
		ORDER BY EXISTS (
			SELECT 1 FROM finding_traffic_bindings b
			JOIN traffic_evidence_snapshots s ON s.id=b.snapshot_id
			WHERE b.finding_id=f.id AND s.task_id=$1
			  AND (` + webfuzzHostSuffixMatch(`lower(s.url)`, "$2") + ` OR lower(s.url)=lower($3))
		) DESC, f.id DESC
		LIMIT 1`, taskID, ex.Host, ex.URL).Scan(&findingID)
	if err == nil && findingID > 0 {
		return findingID, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	// 同任务无本次 host/URL 相关 finding：只落待复核 anomaly finding（pending 态，
	// 不冒充已确认漏洞），不挂 traffic 证据、不写 finding_traffic_bindings。
	var expID int64
	if err := s.m.pg.QueryRowContext(ctx, `SELECT exploration_id FROM tasks WHERE id=$1`, taskID).Scan(&expID); err != nil {
		return 0, false, err
	}
	rec, err := store.Record(ctx, db.RecordFindingInput{
		TaskID:        taskID,
		ExplorationID: expID,
		VulnClass:     "WEBFUZZ_ANOMALY",
		Name:          "WebFuzz 异常响应证据",
		Severity:      db.SeverityInfo,
		Summary: fmt.Sprintf("WebFuzz 异常响应（status=%d，trigger=%s，tags=%s，host=%s，url=%s，exchange=%s），待人工复核",
			status, trigger, tags, ex.Host, ex.URL, ex.ID),
		Worker: "webfuzz",
	}, nil)
	if err != nil {
		return 0, false, err
	}
	return rec.FindingID, false, nil
}
