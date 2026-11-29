package server

// 运行档位人工改档 API（D-03-W3，0.15.144）。
//
// 分工与纪律：
//   - 变更唯一入口 = Manager.SetTaskRunProfile（0.15.143，含 run_profile.changed
//     审计：Actor 与 payload.updated_by 同为人工账号、old/new level 同载）。本
//     文件只做 HTTP 面：鉴权由全局 requireAuth（mux 外层）保证——模型侧不可达
//     （不在 agent 工具清单，W2 grep 测试钉死）。
//   - 乐观锁：POST 必须带 version（GET 可读当前档位与 version；version=0 表示
//     「默认档未落库」，仅首建合法）。冲突 409 并回带 current_version/current_level，
//     客户端刷新后重试。
//   - 白名单 L1/L2/L3 在 handler 校验（db 层 Upsert 还有第二层）——非法 400。
//   - flag（run_profile_l2l3_enabled）关时 L2/L3 变更仍落库留审计，但实际裁决
//     恒按 L1（0.15.143 两闸口径）；GET/POST 响应同时回 flag_enabled 与
//     effective_level，前端据此给「能力未开」提示。
//   - 与执行档位（execution-profile，0.15.17）是不同面：这里是治理裁决档位，
//     不动请求级推理强度/资源帽。

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/golang-jwt/jwt/v5"
)

// taskRunProfile 是 /api/tasks/{id}/profile 的单行注册入口（mux 一行）：
// GET 读当前档位（乐观锁的 version 读面），POST 人工改档。
func (s *Server) taskRunProfile(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.getTaskRunProfile(w, r)
	case http.MethodPost:
		s.setTaskRunProfile(w, r)
	default:
		w.Header().Set("Allow", "GET, POST")
		writeErr(w, http.StatusMethodNotAllowed, "仅支持 GET（读档）与 POST（改档）")
	}
}

// runProfileTaskID 校验任务存在并把路径 id 收成 run_profiles.task_id（数字主键）。
func (s *Server) runProfileTaskID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	taskID := r.PathValue("id")
	if _, ok := s.m.Task(taskID); !ok {
		writeErr(w, http.StatusNotFound, "task not found")
		return 0, false
	}
	tid, err := strconv.ParseInt(taskID, 10, 64)
	if err != nil || tid <= 0 {
		writeErr(w, http.StatusNotFound, "task not found")
		return 0, false
	}
	return tid, true
}

// runProfileOperator 从请求 JWT 里取人工身份（subject）。当前系统单账号
// （auth.go signJWT 恒 ARTEX），取不出来时兜底 ARTEX——审计的操作者身份绝不
// 落空（Upsert 通道拒绝空 operator）。
func runProfileOperator(r *http.Request, key []byte) string {
	if tok := extractToken(r); tok != "" {
		if t, err := jwt.Parse(tok, func(t *jwt.Token) (any, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, fmt.Errorf("unexpected signing method")
			}
			return key, nil
		}); err == nil && t.Valid {
			if sub, err := t.Claims.GetSubject(); err == nil && strings.TrimSpace(sub) != "" {
				return strings.TrimSpace(sub)
			}
		}
	}
	return "ARTEX"
}

// runProfileView 组 GET/POST 共用的档位视图：落库档位 + flag + 有效档位。
// 无记录（is_default=true）的 level=L1/version=0 是「默认档」口径——不是已落库。
// 读库失败返回 error（读不出档位不能谎报默认档），由调用方统一 500。
func (s *Server) runProfileView(taskID string, tid int64) (map[string]any, error) {
	prof, err := s.m.pg.GetRunProfile(tid)
	if err != nil {
		return nil, fmt.Errorf("读档失败: %w", err)
	}
	flag := s.engine.runProfileL2L3Enabled()
	out := map[string]any{
		"task_id":      taskID,
		"flag_enabled": flag,
	}
	if prof == nil {
		level := db.RunProfileL1
		out["level"] = level
		out["is_default"] = true
		out["version"] = 0
		out["effective_level"] = level // flag 关/无记录都恒 L1（最严档）
		out["created_by"] = ""
		out["updated_by"] = ""
		return out, nil
	}
	eff := prof.Level
	if !flag {
		eff = db.RunProfileL1 // flag 关：两闸按 L1 裁决（0.15.143 口径）
	}
	out["level"] = prof.Level
	out["is_default"] = false
	out["version"] = prof.Version
	out["effective_level"] = eff
	out["created_by"] = prof.CreatedBy
	out["updated_by"] = prof.UpdatedBy
	out["budget_tokens"] = prof.BudgetTokens
	out["max_concurrency"] = prof.MaxConcurrency
	return out, nil
}

// getTaskRunProfile 是 GET 面：当前档位 + 乐观锁 version + flag/有效档位。
func (s *Server) getTaskRunProfile(w http.ResponseWriter, r *http.Request) {
	tid, ok := s.runProfileTaskID(w, r)
	if !ok {
		return
	}
	if s.pg(w) == nil {
		return
	}
	out, err := s.runProfileView(r.PathValue("id"), tid)
	if err != nil {
		log.Printf("[run-profile] task %s 档位视图读取失败: %v", r.PathValue("id"), err)
		writeErr(w, http.StatusInternalServerError, "运行档位读取失败，请稍后重试")
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// setTaskRunProfile 是 POST 面：人工改档（requireAuth 会话 → SetTaskRunProfile）。
func (s *Server) setTaskRunProfile(w http.ResponseWriter, r *http.Request) {
	tid, ok := s.runProfileTaskID(w, r)
	if !ok {
		return
	}
	if s.pg(w) == nil {
		return
	}
	taskID := r.PathValue("id")
	r.Body = http.MaxBytesReader(w, r.Body, maxTaskMetadataRequestSize)
	var req struct {
		Level   string `json:"level"`
		Version *int   `json:"version"`
	}
	if err := decode(r, &req); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
		} else {
			writeErr(w, http.StatusBadRequest, "请求格式错误：需要 {\"level\":\"L1|L2|L3\",\"version\":<当前版本>}")
		}
		return
	}
	level := strings.TrimSpace(req.Level)
	switch level {
	case db.RunProfileL1, db.RunProfileL2, db.RunProfileL3:
	default:
		writeErr(w, http.StatusBadRequest, "level 必须是 L1、L2、L3 之一")
		return
	}
	if req.Version == nil || *req.Version < 0 {
		writeErr(w, http.StatusBadRequest, "version 必填且 >= 0（乐观锁；GET 可读当前版本，0 表示默认档首建）")
		return
	}
	operator := runProfileOperator(r, s.jwtKey)
	old, err := s.m.SetTaskRunProfile(tid, level, *req.Version, operator)
	if err != nil {
		if errors.Is(err, db.ErrRunProfileVersionConflict) {
			// 冲突回带最新档位与版本：客户端刷新后重试（乐观锁的常规回路）。
			out, verr := s.runProfileView(taskID, tid)
			if verr != nil {
				writeErr(w, http.StatusConflict, "运行档位已被并发修改，请刷新后重试")
				return
			}
			out["error"] = "运行档位已被并发修改，请刷新后重试"
			out["current_level"] = out["level"]     // 冲突回带最新档位（冗余键=契约稳定，不随视图字段调整漂移）
			out["current_version"] = out["version"] // 同上：客户端刷新重试的读源
			writeJSON(w, http.StatusConflict, out)
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	out, verr := s.runProfileView(taskID, tid)
	if verr != nil {
		// 变更已生效但回读失败：如实说明，不带 ok 标记。
		log.Printf("[run-profile] task %s 改档后回读失败: %v", taskID, verr)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "task_id": taskID, "old_level": old, "level": level,
			"error": "档位已变更但回读失败，请刷新查看",
		})
		return
	}
	out["ok"] = true
	out["old_level"] = old
	writeJSON(w, http.StatusOK, out)
}
