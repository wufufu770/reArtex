package server

// ---------- 流量索引库存储回收面（K-08，0.15.234）----------
//
// GET  /api/traffic/storage —— 只读状态：auto_vacuum / freelist_pages /
//                               index_file_bytes / 上次后台回收时间与页数
//                               （traffic.ReclaimStatus，PRAGMA 读取不持写锁）
// POST /api/traffic/compact —— 人工压实：老库（建库时 auto_vacuum=0）的一次性
//                               转换路径（此前只有 DeleteAll 清空后才触发）；
//                               wmu 写锁与录制/回收互斥，压实期间新录制排队
//                               等待不丢数据；返回转换前后状态对照。
//
// 权限口径与既有流量删除面（DELETE /api/traffic/all）一致：操作台 JWT
// （operator）。压实不删任何业务数据——只重写索引文件、合并 FTS tombstone、
// 把空闲页还给文件系统——故不需要 DeleteApproval，也与既有删除端点同样不落
// 审计（流量面的操作留痕在页面与响应里）。

import "net/http"

func (s *Server) trafficStorageHandler(w http.ResponseWriter, _ *http.Request) {
	tr := s.m.Traffic()
	if tr == nil {
		writeErr(w, 404, "traffic disabled")
		return
	}
	st, err := tr.ReclaimStatus()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, st)
}

func (s *Server) trafficCompactHandler(w http.ResponseWriter, _ *http.Request) {
	tr := s.m.Traffic()
	if tr == nil {
		writeErr(w, 404, "traffic disabled")
		return
	}
	before, err := tr.ReclaimStatus()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if err := tr.CompactIndex(); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	after, err := tr.ReclaimStatus()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"before": before, "after": after})
}
