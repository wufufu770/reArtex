package server

// K-04（0.15.230）工作链接浏览器的 HTTP 面：GET /api/worklink。
//
// 只读端点（不落审计——读面与其它列表端点同口径）；在 requireAuth 之内。
// 范围/可见性全部落在 db.WorklinkGraph（复用 ScopeFragmentFor 三态），本层只做
// 参数解析与错误码映射——不在 handler 里另写一套范围判断。

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// worklinkDateOnlyLayout 是 from/to 的日期粒度格式（到当天；to 补到次日零点，
// 见 parseWorklinkTime）。时间粒度走 RFC3339。
const worklinkDateOnlyLayout = "2006-01-02"

// parseWorklinkTime 解析 from/to：空串=不设界；RFC3339 或 YYYY-MM-DD。
// 日期粒度回 dateOnly=true，让上界能取到「当天结束」而不是当天零点。
func parseWorklinkTime(raw string) (t time.Time, dateOnly bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false, nil
	}
	if len(raw) == len(worklinkDateOnlyLayout) {
		t, err = time.ParseInLocation(worklinkDateOnlyLayout, raw, time.UTC)
		return t, true, err
	}
	t, err = time.Parse(time.RFC3339, raw)
	return t, false, err
}

// worklinkIDParam 解析可选的正整数 id 参数（空=0）。
func worklinkIDParam(raw string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id < 0 {
		return 0, errors.New("id 必须是非负整数")
	}
	return id, nil
}

// worklinkHandler 处理 GET /api/worklink?task_id=&company_id=&from=&to=&limit=。
//
//	task_id     选了任务：该任务的工作链接图（from/to 过滤发现）
//	company_id  无任务时的公司范围（页面级公司视图，口径同业务建模图）
//	from / to   时间窗（RFC3339 或 YYYY-MM-DD；to 为开区间，日期粒度取到当天结束）
//	limit       节点数上限，默认/最大 500
//
// 任务不存在或已软删除 → 404（不回空图冒充「没有数据」）。
func (s *Server) worklinkHandler(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	q := r.URL.Query()
	taskID, err := worklinkIDParam(q.Get("task_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "task_id "+err.Error())
		return
	}
	companyID, err := worklinkIDParam(q.Get("company_id"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "company_id "+err.Error())
		return
	}
	from, _, err := parseWorklinkTime(q.Get("from"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "from 需为 RFC3339 或 YYYY-MM-DD")
		return
	}
	to, toDateOnly, err := parseWorklinkTime(q.Get("to"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "to 需为 RFC3339 或 YYYY-MM-DD")
		return
	}
	if toDateOnly {
		to = to.Add(24 * time.Hour) // 开区间上界：日期粒度取到当天结束
	}
	if !from.IsZero() && !to.IsZero() && !to.After(from) {
		writeErr(w, http.StatusBadRequest, "to 必须晚于 from")
		return
	}
	limit := db.WorklinkMaxNodes
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "limit 必须是整数")
			return
		}
		if n > db.WorklinkMaxNodes {
			n = db.WorklinkMaxNodes // 上限是服务端的纪律，不是客户端的选项
		}
		if n > 0 {
			limit = n
		}
	}

	g, err := pg.WorklinkGraph(taskID, companyID, from, to, limit)
	if errors.Is(err, db.ErrWorklinkTaskNotFound) {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, g)
}
