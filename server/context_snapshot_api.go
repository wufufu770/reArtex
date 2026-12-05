package server

// 上下文快照面（H-12，0.15.209）：manual 快照（M-03 前端按钮的后端）、列表、
// 恢复（审计留痕走 govRecord 哈希链）；以及升级提议批准路径的 pre_promote
// 强制快照（「无快照不交接」——快照存失败提议保持 pending）。
//
// 恢复语义（卡面）：恢复=按快照重建消息历史+解锁集（解锁集从快照恢复，不从
// 消息历史重放猜）；原快照不删除；恢复点之后的快照仍在（可再回滚）。本 API
// 返回快照载荷并记审计——把载荷应用回活动会话的 UI 入口随 M-03。

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/transcript"
)

// snapshotStore 构造 transcript 存取器（会话历史权威来源；与 chat 同一目录）。
func (s *Server) snapshotStore() *transcript.Store {
	return transcript.NewStore(filepath.Join(s.m.dir, "transcripts"))
}

// convSessionKey 会话数字 id → transcript 会话键（"conv-<id>"，conversations.go
// 同一约定）。
func convSessionKey(convID int64) string {
	return "conv-" + strconv.FormatInt(convID, 10)
}

// registerContextSnapshotRoutes 注册上下文快照面（H-12）。
func (s *Server) registerContextSnapshotRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/conversations/{id}/snapshots", s.contextSnapshotCreate)
	mux.HandleFunc("GET /api/conversations/{id}/snapshots", s.contextSnapshotList)
	mux.HandleFunc("POST /api/context-snapshots/{id}/restore", s.contextSnapshotRestore)
}

// contextSnapshotCreate POST /api/conversations/{id}/snapshots {name?} —— 人工
// 快照（createdBy=human；敏感段调用侧脱敏；快照只增不改）。
func (s *Server) contextSnapshotCreate(w http.ResponseWriter, r *http.Request) {
	convID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || convID <= 0 {
		writeErr(w, 400, "会话 id 非法")
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req) // 空 body 合法（name 可选）
	id, err := agent.SaveTranscriptSnapshot(s.m.pg, s.snapshotStore(), convSessionKey(convID),
		req.Name, "manual", "human", nil)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s.govRecord("", "context_snapshot_create",
		"人工快照 #"+strconv.FormatInt(id, 10)+"（会话 conv-"+strconv.FormatInt(convID, 10)+"）")
	writeJSON(w, 201, map[string]any{"ok": true, "id": id})
}

// contextSnapshotList GET /api/conversations/{id}/snapshots —— 快照列表
// （不含 messages 大载荷；恢复时按 id 取全量）。
func (s *Server) contextSnapshotList(w http.ResponseWriter, r *http.Request) {
	convID, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || convID <= 0 {
		writeErr(w, 400, "会话 id 非法")
		return
	}
	items, err := s.m.pg.ListContextSnapshots(convSessionKey(convID), 100)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if items == nil {
		items = make([]*db.ContextSnapshot, 0)
	}
	writeJSON(w, 200, map[string]any{"items": items})
}

// contextSnapshotRestore POST /api/context-snapshots/{id}/restore {reason?} ——
// 读快照载荷 + 审计留痕（快照 id/原因）；原快照与其后的快照都不动（只增不改，
// 可再回滚）。
func (s *Server) contextSnapshotRestore(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "快照 id 非法")
		return
	}
	var req struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	snap, err := s.m.pg.RestoreContextSnapshot(id)
	if err != nil {
		writeErr(w, 404, err.Error())
		return
	}
	reason := req.Reason
	if reason == "" {
		reason = "未注明"
	}
	s.govRecord("", "context_snapshot_restore",
		"恢复快照 #"+strconv.FormatInt(id, 10)+"（会话 "+snap.SessionID+"，kind="+snap.Kind+"，原因="+reason+"）")
	writeJSON(w, 200, map[string]any{
		"ok": true, "snapshot": snap,
		"hint": "解锁集已随载荷返回；应用回活动会话的 UI 入口随 M-03",
	})
}

// savePrePromoteSnapshot 升级提议批准路径的强制 pre_promote 快照（H-12 验收 1：
// 无快照不交接）。p.SessionID>0 时先拍后交接；存失败返回错误（提议保持 pending，
// 人工看到原因后可再批/驳回）。SessionID=0 表示无来源会话（无历史可拍）——放行。
func (s *Server) savePrePromoteSnapshot(sessionID int64) error {
	if sessionID <= 0 {
		return nil
	}
	_, err := agent.SaveTranscriptSnapshot(s.m.pg, s.snapshotStore(), convSessionKey(sessionID),
		"pre-promote-"+time.Now().UTC().Format("20060102-150405"),
		"pre_promote", "system", nil)
	return err
}
