package server

// L-03（0.15.241）团队通知 API：群组与路由的 CRUD 面。
//
// 形状说明：GET /api/notify/teams 一次拿全（群组+每群组路由+事件类型词表+渠道
// 清单）——矩阵页面一个请求就能画完，不为渲染一个下拉框发三次请求（notifyMeta
// 同口径）。路由保存用整组替换（PUT {id}/routes），与 db.SetNotifyTeamRoutes
// 的「先清后插」事务语义一一对应：前端勾/取消勾只改本地状态，保存一次提交整张
// 矩阵，不存在半新半旧。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/notify"
)

// notifyTeamPathID 解析路径参数 {id}；非法即 400 并返回 false。
func notifyTeamPathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeErr(w, 400, "群组 id 非法")
		return 0, false
	}
	return id, true
}

// notifyTeamsOverview 是团队 tab 的整页数据：群组（含路由）+ 词表 + 渠道。
func (s *Server) notifyTeamsOverview(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	teams, err := pg.ListNotifyTeams(r.Context())
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	type teamDTO struct {
		ID     int64                  `json:"id"`
		Name   string                 `json:"name"`
		Note   string                 `json:"note"`
		Routes []*db.NotifyTeamRoute  `json:"routes"`
	}
	out := make([]teamDTO, 0, len(teams))
	for _, t := range teams {
		routes, err := pg.ListNotifyTeamRoutes(r.Context(), t.ID)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		out = append(out, teamDTO{ID: t.ID, Name: t.Name, Note: t.Note, Routes: routes})
	}
	channels, err := pg.ListNotificationChannels(r.Context())
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	chDTO := make([]map[string]any, 0, len(channels))
	for _, ch := range channels {
		chDTO = append(chDTO, map[string]any{"id": ch.ID, "name": ch.Name, "kind": ch.Kind, "enabled": ch.Enabled})
	}
	kinds := make([]map[string]any, 0, len(notify.EventKinds))
	for _, k := range notify.EventKinds {
		kinds = append(kinds, map[string]any{"value": k, "label": notify.EventKindLabel(k)})
	}
	writeJSON(w, 200, map[string]any{
		"teams":    out,
		"kinds":    kinds,
		"channels": chDTO,
	})
}

func (s *Server) notifyCreateTeam(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		Name string `json:"name"`
		Note string `json:"note"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeErr(w, 400, "缺少群组名称")
		return
	}
	id, err := pg.CreateNotifyTeam(r.Context(), name, strings.TrimSpace(req.Note))
	if err != nil {
		// 重名撞 UNIQUE 约束：对配置者来说就是「名字已被占用」，统一 400。
		if strings.Contains(err.Error(), "duplicate key") || strings.Contains(err.Error(), "unique") {
			writeErr(w, 400, fmt.Sprintf("群组名称 %q 已存在", name))
			return
		}
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"id": id})
}

func (s *Server) notifyDeleteTeam(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := notifyTeamPathID(w, r)
	if !ok {
		return
	}
	// 不存在的群组 404（显式配置面，误删要能被发现而不是静默成功）。
	if _, exists, err := pg.GetNotifyTeam(r.Context(), id); err != nil {
		writeErr(w, 500, err.Error())
		return
	} else if !exists {
		writeErr(w, 404, "群组不存在")
		return
	}
	// 路由随 ON DELETE CASCADE 消失。
	if err := pg.DeleteNotifyTeam(r.Context(), id); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// notifyPutTeamRoutes 整组替换某群组的路由。词表外 kind、不存在的渠道都是
// 配置错误，整单拒绝（400）——宁可让配置者改完再存，不留一条发不出去的死路由。
func (s *Server) notifyPutTeamRoutes(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	id, ok := notifyTeamPathID(w, r)
	if !ok {
		return
	}
	var req struct {
		Routes []struct {
			EventKind string `json:"event_kind"`
			ChannelID int64  `json:"channel_id"`
			Enabled   *bool  `json:"enabled"`
		} `json:"routes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	routes := make([]db.NotifyTeamRoute, 0, len(req.Routes))
	for _, in := range req.Routes {
		if !notify.ValidEventKind(in.EventKind) {
			writeErr(w, 400, fmt.Sprintf("未知事件类型 %q，可选：%s", in.EventKind, strings.Join(notify.EventKinds, " / ")))
			return
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		routes = append(routes, db.NotifyTeamRoute{
			TeamID: id, EventKind: in.EventKind, ChannelID: in.ChannelID, Enabled: enabled,
		})
	}
	// 群组必须存在——对不存在的群组保存路由等于写空气，显式 404。
	if _, exists, err := pg.GetNotifyTeam(r.Context(), id); err != nil {
		writeErr(w, 500, err.Error())
		return
	} else if !exists {
		writeErr(w, 404, "群组不存在")
		return
	}
	// 渠道存在性整批校验（一次查询拿全量 id 集合比对，渠道数量是人手配的几条）。
	channels, err := pg.ListNotificationChannels(r.Context())
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	known := map[int64]struct{}{}
	for _, ch := range channels {
		known[ch.ID] = struct{}{}
	}
	for _, rt := range routes {
		if _, ok := known[rt.ChannelID]; !ok {
			writeErr(w, 400, fmt.Sprintf("渠道 %d 不存在", rt.ChannelID))
			return
		}
	}
	if err := pg.SetNotifyTeamRoutes(r.Context(), id, routes); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	saved, err := pg.ListNotifyTeamRoutes(r.Context(), id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"routes": saved})
}
