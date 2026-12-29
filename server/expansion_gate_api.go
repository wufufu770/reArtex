package server

// ARCH-3.2：严格三档门槛与验证队列 drain 的只读/热更新 HTTP 面。
//   GET  /api/expansion-tier                      当前生效档位 + env 封顶 + worker 开关
//   PUT  /api/expansion-tier                      热更新档位（非法 400，受 env 封顶钳制）
//   POST /api/expansion-tier/refresh              从 settings/env 热加载启动快照
//   POST /api/exploration/findings/validation-queue/drain  显式关闭 worker 后人工接管收口
//
// 单一真相源与启动快照/热更新口径见 db/expansion_gate.go；档位热更新写
// audit_events（放宽需 confirm=true），不改 ApplyRetestVerdict 默认路径。

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"

	"github.com/Autumn-27/artex/db"
)

func (s *Server) registerArch32Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/expansion-tier", s.expansionTierGet)
	mux.HandleFunc("PUT /api/expansion-tier", s.expansionTierPut)
	mux.HandleFunc("POST /api/expansion-tier/refresh", s.expansionTierRefresh)
	mux.HandleFunc("POST /api/exploration/findings/validation-queue/drain", s.validationQueueDrain)
}

func arch32TierPayload(pg *db.DB) (map[string]any, error) {
	tier, ceiling, err := db.RefreshExpansionTier(pg)
	return map[string]any{
		"tier":                      tier,
		"ceiling":                   ceiling,
		"default_tier":              db.ExpansionTierDefault,
		"valid_tiers":               []string{db.ExpansionTierStrictManual, db.ExpansionTierGuardedAuto, db.ExpansionTierFullAuto},
		"setting_key":               db.ExpansionTierSettingKey,
		"env_key":                   db.ExpansionTierEnvKey,
		"validation_worker_enabled": db.CachedValidationWorkerEnabled(),
		"validation_worker_env_key": db.ValidationWorkerEnvKey,
		"manual_takeover_code":      db.ValidationManualTakeoverCode,
	}, err
}

func (s *Server) expansionTierGet(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	payload, err := arch32TierPayload(pg)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, payload)
}

func (s *Server) expansionTierPut(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Tier    string `json:"tier"`
		Confirm bool   `json:"confirm"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeErr(w, 400, "invalid body")
		return
	}
	if _, ok := db.ParseExpansionTier(req.Tier); !ok {
		writeErr(w, 400, "非法门槛档位（只收 strict_manual/guarded_auto/full_auto）")
		return
	}
	prev, _, err := db.EffectiveExpansionTier(pg)
	if err != nil {
		writeErr(w, 500, "读取当前档位失败")
		return
	}
	// P2-6：放宽档位要求显式 confirm 并写审计链；收紧可免确认但仍留痕。
	relaxing := db.ParseTierRank(req.Tier) > db.ParseTierRank(prev)
	if relaxing && !req.Confirm {
		writeErr(w, 400, "放宽门槛档位需要显式 confirm=true")
		return
	}
	effective, err := db.SetExpansionTier(pg, req.Tier)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if _, aerr := appendSecurityAudit(pg, db.AuditEvent{
		Actor: runProfileOperator(r, s.jwtKey), ToolName: "expansion_tier",
		Action: "expansion_tier_changed", Reason: fmt.Sprintf("档位 %s → %s", prev, effective),
		Payload: []byte(fmt.Sprintf(`{"from":%q,"to":%q,"confirm":%v}`, prev, effective, req.Confirm)),
		Source: "operator",
	}); aerr != nil {
		log.Printf("[expansion-gate] 档位变更审计写入失败: %v", aerr)
	}
	payload, err := arch32TierPayload(pg)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	payload["requested_tier"] = req.Tier
	payload["effective_tier"] = effective
	writeJSON(w, 200, payload)
}

func (s *Server) expansionTierRefresh(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	_ = db.InitValidationWorkerSwitch(pg)
	payload, err := arch32TierPayload(pg)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, payload)
}

// validationQueueDrain 供显式关闭 worker 后手动触发存量 queued/leased 收口；
// 默认常开时也可安全调用（无活跃行即 0 条，不改动默认路径）。
func (s *Server) validationQueueDrain(w http.ResponseWriter, r *http.Request) {
	if s.pg(w) == nil {
		return
	}
	n, err := s.drainDisabledValidationQueue()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{
		"drained":         n,
		"manual_takeover": true,
		"reason_code":     db.ValidationManualTakeoverCode,
		"manual_retest":   "POST /api/exploration/findings/{id}/retests",
		"queue_read":      "GET /api/exploration/findings/validation-queue",
	})
}
