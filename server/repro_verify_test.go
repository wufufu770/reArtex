package server

// REPRO-VERIFY-1：GET finding traffic 响应增只读 repro_binding_checks，
// 覆盖 matched/mismatch/na 三态，且不改变任何状态/证据态/验证队列。

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestFindingTrafficReproBindingChecksReadOnly(t *testing.T) {
	s, f, req := trafficEvidenceServer(t)
	seed := func(id, method, target string) {
		t.Helper()
		_, err := s.m.traffic.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path) VALUES(?,1,'evidence.local',?,?,'http://evidence.local'||?,200,'text/plain',0,2,'')`, id, method, target, target)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.m.traffic.DB().Exec(`INSERT INTO exchange_bodies(id,req_head,resp_head,req_body,resp_body) VALUES(?,?,?,?,?)`, id, method+" "+target+" HTTP/1.1\nHost: evidence.local\n", "HTTP/1.1 200 OK\n", []byte{}, []byte("ok"))
		if err != nil {
			t.Fatal(err)
		}
	}
	seed("repro-a", "GET", "/api/order/42?detail=1")
	seed("repro-b", "POST", "/api/login")
	base := fmt.Sprintf("/api/exploration/findings/%d/traffic", f.FindingID)
	w := req("POST", base, `{"traffic_refs":[{"traffic_id":"repro-a","role":"proof"},{"traffic_id":"repro-b","role":"supporting"}]}`)
	if w.Code != 200 {
		t.Fatalf("bind: %d %s", w.Code, w.Body)
	}
	var list db.FindingTraffic
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Bindings) != 2 {
		t.Fatalf("bindings: %+v %v", list, err)
	}
	repro := `{"steps":[
		{"request":"GET /api/order/99?detail=1 HTTP/1.1\r\nHost: evidence.local\r\n\r\n"},
		{"request":"POST /api/login HTTP/1.1\r\nHost: evidence.local\r\n\r\n"},
		{"request":"nc evidence.local 80"}
	]}`
	if err := s.m.pg.SetFindingReproduction(f.FindingID, json.RawMessage(repro)); err != nil {
		t.Fatal(err)
	}
	before, err := s.m.pg.GetFinding(f.FindingID)
	if err != nil || before == nil {
		t.Fatalf("before: %+v %v", before, err)
	}
	var nodeState string
	if before.NodeID != nil {
		if err := s.m.pg.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1`, *before.NodeID).Scan(&nodeState); err != nil {
			t.Fatal(err)
		}
	}
	w = req("GET", base, "")
	if w.Code != 200 {
		t.Fatalf("get: %d %s", w.Code, w.Body)
	}
	var resp struct {
		db.FindingTraffic
		ReproBindingChecks []db.ReproBindingCheck `json:"repro_binding_checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	// 2 HTTP 步骤 × 2 绑定 + 1 非 HTTP 步骤 = 5 条标注，三态齐全。
	if len(resp.ReproBindingChecks) != 5 {
		t.Fatalf("标注条数不符: %+v", resp.ReproBindingChecks)
	}
	seen := map[string]bool{}
	for _, c := range resp.ReproBindingChecks {
		seen[c.Code] = true
		if c.Reason == "" {
			t.Fatalf("标注缺原因: %+v", c)
		}
		switch c.Code {
		case db.ReproBindingMatched:
			if c.StepIndex == 2 || c.BindingID == 0 {
				t.Fatalf("matched 标注错误: %+v", c)
			}
		case db.ReproBindingMismatch:
			if c.StepIndex == 2 {
				t.Fatalf("非 HTTP 步骤不应 mismatch: %+v", c)
			}
		case db.ReproBindingNA:
			if c.StepIndex != 2 || c.BindingID != 0 {
				t.Fatalf("非 HTTP 步骤应单条 na: %+v", c)
			}
		default:
			t.Fatalf("未知标注码 %q", c.Code)
		}
	}
	for _, code := range []string{db.ReproBindingMatched, db.ReproBindingMismatch, db.ReproBindingNA} {
		if !seen[code] {
			t.Fatalf("缺 %s 标注: %+v", code, resp.ReproBindingChecks)
		}
	}
	after, err := s.m.pg.GetFinding(f.FindingID)
	if err != nil || after == nil {
		t.Fatalf("after: %+v %v", after, err)
	}
	if after.Status != before.Status || after.EvidenceStatus != before.EvidenceStatus ||
		after.EvidenceVersion != before.EvidenceVersion || after.ReportEvidenceVersion != before.ReportEvidenceVersion ||
		after.ImpactLevel != before.ImpactLevel || after.EvidenceLevel != before.EvidenceLevel {
		t.Fatalf("只读标注改变了 finding 状态/证据态: before=%+v after=%+v", before, after)
	}
	if after.NodeID != nil {
		var state string
		if err := s.m.pg.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1`, *after.NodeID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != nodeState {
			t.Fatalf("只读标注改变了节点验证态: %s → %s", nodeState, state)
		}
	}
}
