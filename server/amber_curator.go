package server

// amber_curator.go：Amber 记忆 curator——**观察模式**（0.15.40，批次 J2）。
//
// 规则（B 方案 3.2 口径，v1 落地观察态）：定时扫 Amber 隔离区 → 按晋升规则
// 评估每条待审记忆 → 产出「拟晋升清单」写调度状态（sched_state）——**只记录
// 不落写**（不调 review 接口）。跑出观察数据、并由人工确认规则行为后切
// enforce（调用 /api/memory/review approve——J3 期）。
//
// 晋升规则（观察态评估；0.15.215 I-05 语义对齐）：
//   - specialize:*（目标本地事实）→ 拟自动晋升（14 天 TTL 语义由 Amber 侧管理）；
//   - generalize:*（跨目标泛化）→ 拟晋升条件 = 该 scope 下 active 记录 ≥2 **或
//     Veto recompute_verified 通过**（卡面口径；Veto 输入位 amberVetoVerifiedFn
//     由 I-06 的 veto_runs 回执在落地后装配——本批落「条件占位」，位空时维持
//     active≥2 代理判定）；
//   - doctrine:* / reartex:doctrine:*（L3 教义层）→ **永不自动晋升**，一律拟交
//     人工（卡面显式化为 curator 规则分支）；
//   - 冲突（同 scope 同 key 多条）→ 拟交人工，不自动 supersede。

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
)

// schedKeyAmberCurator 是 curator 观察模式的水位（unix 秒）。
const schedKeyAmberCurator = "amber_curator_last_run"

// amberVetoVerifiedFn 是 generalize 晋升的 Veto 输入位（I-05 落位，I-06 装配）：
// 签名 (pg, scope) → recompute_verified 是否通过。nil = I-06 未落地，条件退化
// 为 active≥2 代理判定（本批的显式占位）。I-06 落 veto_runs 表后在此装配读
// 回执的实现（scope → 关联任务 → passed=true）。
var amberVetoVerifiedFn func(pg *db.DB, scope string) bool

// amberVetoVerified 读 Veto 输入位（位空恒 false——不虚构 verified）。
func amberVetoVerified(pg *db.DB, scope string) bool {
	if amberVetoVerifiedFn == nil {
		return false
	}
	return amberVetoVerifiedFn(pg, scope)
}

// amberCuratorInterval 是观察模式的运行间隔（每小时，与策略 curator 同节奏）。
const amberCuratorInterval = time.Hour

// AmberCuratorObserve 跑一轮观察（scheduler 异步调用；amber 关闭时直接返回）。
func (s *Server) AmberCuratorObserve() {
	if !s.amberEnabled() {
		return
	}
	// 水位闸：距上次运行不足间隔则跳过。
	if raw, err := s.m.pg.GetSchedState(schedKeyAmberCurator); err == nil && raw != "" {
		if last, perr := strconv.ParseInt(raw, 10, 64); perr == nil {
			if time.Since(time.Unix(last, 0)) < amberCuratorInterval {
				return
			}
		}
	}
	_ = s.m.pg.SetSchedState(schedKeyAmberCurator, strconv.FormatInt(time.Now().Unix(), 10))

	// 拉隔离区（curator 用 owner 视角——review_queue 只列元数据）。
	quarantine, err := s.amberQuarantine()
	if err != nil {
		log.Printf("[amber-curator] 隔离区读取失败（跳过本轮）: %s", redactExternalTransportError(err))
		return
	}
	// 一轮只拉一次 active 列表，避免每个 generalize scope 各发一次 HTTP（N+1）。
	activeCounts := s.amberActiveCounts()
	var promote, review []string
	for _, item := range quarantine {
		scope, _ := item["scope"].(string)
		itemID, _ := item["item_id"].(string)
		if itemID == "" {
			continue
		}
		switch {
		case strings.HasPrefix(scope, "reartex:specialize:"):
			promote = append(promote, itemID)
		case strings.HasPrefix(scope, "reartex:generalize"):
			// 卡面口径（I-05 对齐）：active≥2 **或** Veto recompute_verified 通过。
			// 位空（I-06 未落地）时退化为 active≥2 代理判定。
			if activeCounts[scope] >= 2 || amberVetoVerified(s.m.pg, scope) {
				promote = append(promote, itemID)
			} else {
				review = append(review, itemID)
			}
		case strings.HasPrefix(scope, "doctrine:") || strings.HasPrefix(scope, "reartex:doctrine:"):
			// L3 教义层永不自动晋升（卡面显式化）：教义的品位判断只能由人做。
			review = append(review, itemID)
		default:
			review = append(review, itemID)
		}
	}
	vetoInput := "slot_pending_i06"
	if amberVetoVerifiedFn != nil {
		vetoInput = "wired"
	}
	observation := map[string]any{
		"observed_at":      time.Now().UTC().Format(time.RFC3339),
		"quarantine_total": len(quarantine),
		"propose_promote":  promote,
		"propose_review":   review,
		"veto_input":       vetoInput,
		"mode":             "observe",
	}
	body, _ := json.Marshal(observation)
	if err := s.m.pg.SetSchedState(schedKeyAmberCurator+"_observation", string(body)); err != nil {
		log.Printf("[amber-curator] 观察结果落库失败: %v", err)
		return
	}
	log.Printf("[amber-curator] 观察完成：隔离区 %d 条，拟晋升 %d、拟人工 %d（观察态不落写）",
		len(quarantine), len(promote), len(review))
}

// amberQuarantine 拉隔离区元数据（owner token；无 token 时匿名 worker 视角读
// 不到——功能要求配 AMBER_OWNER_TOKEN）。
func (s *Server) amberQuarantine() ([]map[string]any, error) {
	body, status, err := s.amberGet("/api/memory/quarantine?limit=100")
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("amber quarantine HTTP %d", status)
	}
	var out struct {
		Items []map[string]any `json:"items"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	return out.Items, nil
}

// amberActiveCounts 一次拉取 active 记录并按 scope 计数（消除 curator 的 N+1 HTTP）。
func (s *Server) amberActiveCounts() map[string]int {
	counts := map[string]int{}
	body, status, err := s.amberGet("/api/memory/items?limit=200")
	if err != nil || status != 200 {
		return counts
	}
	var out struct {
		Items []struct {
			Scope  string `json:"scope"`
			Status string `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(body, &out) != nil {
		return counts
	}
	for _, it := range out.Items {
		if it.Status == "active" {
			counts[it.Scope]++
		}
	}
	return counts
}

// amberGet 是 GET 的公共形态（owner token 优先）。
// 0.15.41 修复：原先单次 Body.Read 读 1MB——Read 可能短读（内核/分块边界），
// 大响应会被静默截断；改 io.ReadAll + 2MB 上限。
func (s *Server) amberGet(path string) ([]byte, int, error) {
	// AMBER-URL-GUARD-1：畸形 base_url 不能变成 nil req panic。
	req, err := http.NewRequest(http.MethodGet, s.amberBaseURL()+path, nil)
	if err != nil {
		// 解析错误原文会回显 amber_base_url 的 userinfo/query，脱敏后上抛。
		return nil, 0, fmt.Errorf("Amber 地址无效: %s", redactExternalTransportError(err))
	}
	if tok := s.amberOwnerToken(); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		// *url.Error 带完整目标 URL；不吞错误本身，只剥掉其中的凭据。
		return nil, 0, errors.New(redactExternalTransportError(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, errors.New(redactExternalTransportError(err))
	}
	return body, resp.StatusCode, nil
}

// amberOwnerToken 读 owner 令牌（晋升裁决面；worker 令牌无 review 权限）。
func (s *Server) amberOwnerToken() string {
	return strings.TrimSpace(os.Getenv("AMBER_OWNER_TOKEN"))
}
