package server

// ARCH-2.2 端到端验收：真实 MITM 录制代理 + PG 资产图/探索图。
// 钉四条断言：静态资源录证据不建资产；同 endpoint 去重；exchanges.intent_id
// 锚定到产生流量的 intent 节点；新增关联头在出口被剥离。

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/traffic"
)

func arch22PG(t *testing.T) *db.DB {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		t.Skipf("无隔离测试库: %v", err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	t.Cleanup(func() { _ = pg.Close() })
	return pg
}

func TestArch22RecordingProxyIngestsIntoAssetGraph(t *testing.T) {
	t.Setenv("ARTEX_TRAFFIC_EGRESS_ALLOW_LOOPBACK", "1")
	pg := arch22PG(t)
	task, err := pg.CreateTask("arch22 端到端流量入图", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pg.DeleteTask(task.ID) })
	if _, err := pg.Exec(`INSERT INTO task_scope(task_id,kind,net,source) VALUES ($1,'ip','127.0.0.1/32','auto')`, task.ID); err != nil {
		t.Fatalf("seed ip scope: %v", err)
	}
	// TrafficScopeHosts 从范围内 assets 取 host：给回环目标登记一条范围内资产。
	if _, err := pg.Exec(`INSERT INTO assets(type,domain,root_domain,ip,task_ids)
		VALUES ('ip','127.0.0.1','127.0.0.1','127.0.0.1',ARRAY[$1]::bigint[])
		ON CONFLICT (ip) WHERE type='ip' DO NOTHING`, task.ID); err != nil {
		t.Fatalf("seed ip asset: %v", err)
	}
	var intentID int64
	if err := pg.QueryRow(`INSERT INTO exploration_nodes(exploration_id,kind,state,payload)
		VALUES ($1,'intent','running','{"summary":"arch22"}'::jsonb) RETURNING id`, task.ExplorationID).Scan(&intentID); err != nil {
		t.Fatalf("seed intent: %v", err)
	}

	var leakedHeaders []string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"X-Artex-Task-Token", "X-Artex-Intent-ID", "Proxy-Authorization"} {
			if r.Header.Get(h) != "" {
				leakedHeaders = append(leakedHeaders, h+"="+r.Header.Get(h))
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer target.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyAddr := ln.Addr().String()
	_ = ln.Close()
	tr, err := traffic.Open(filepath.Join(t.TempDir(), "traffic"), proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	tr.SetEgressScope(traffic.DBEgressScope{PG: pg})
	tr.SetExchangeAssetIngestor(traffic.DBAssetIngestor{PG: pg})
	go func() { _ = tr.Start() }()
	arch22WaitProxyReady(t, proxyAddr)

	proxyURL, err := url.Parse(tr.ProxyAddr())
	if err != nil {
		t.Fatal(err)
	}
	token := traffic.SignEgressToken(task.ID, intentID)
	proxyURL.User = url.User(token)
	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	do := func(path string) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(traffic.EgressIntentHeader, token)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("请求 %s 失败: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	do("/static/app.js?v=3")
	do("/style.css")
	do("/beacon")
	do("/api/users/123?page=1&token=secret")
	do("/api/users/456?page=2")

	if len(leakedHeaders) > 0 {
		t.Fatalf("关联头透传到目标: %v", leakedHeaders)
	}
	// 证据：5 条全部落 exchanges，且都带 intent_id。
	var exCount, intentCount int
	if err := tr.DB().QueryRow(`SELECT count(*), count(*) FILTER (WHERE intent_id=$1) FROM exchanges`, intentID).
		Scan(&exCount, &intentCount); err != nil {
		t.Fatalf("查询 exchanges: %v", err)
	}
	if exCount != 5 || intentCount != 5 {
		t.Fatalf("证据/意图归属 = %d/%d，期望 5/5", exCount, intentCount)
	}
	// 静态资源没有对应资产节点；同 endpoint 只产生 1 个节点并锚定 intent。
	var staticAssets int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE type='endpoint' AND
		(url LIKE '%.js%' OR url LIKE '%.css%' OR url LIKE '%/beacon%')`).Scan(&staticAssets); err != nil {
		t.Fatal(err)
	}
	if staticAssets != 0 {
		t.Fatalf("静态/埋点资源进了资产图: %d", staticAssets)
	}
	var endpointCount int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE type='endpoint' AND
		domain='127.0.0.1' AND url LIKE '%/api/users/%'`).Scan(&endpointCount); err != nil {
		t.Fatal(err)
	}
	if endpointCount != 1 {
		t.Fatalf("同 endpoint 资产节点数 = %d，期望 1", endpointCount)
	}
	var assetID int64
	var params []byte
	if err := pg.QueryRow(`SELECT id, array_to_json(params)::text FROM assets WHERE type='endpoint'
		AND domain='127.0.0.1' AND url LIKE '%/api/users/%' LIMIT 1`).Scan(&assetID, &params); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(params), `"query"`) || !strings.Contains(string(params), `"path"`) {
		t.Fatalf("参数提取不完整: %s", params)
	}
	var anchorCount int
	if err := pg.QueryRow(`SELECT count(*) FROM exploration_anchors WHERE node_id=$1 AND asset_id=$2`, intentID, assetID).
		Scan(&anchorCount); err != nil {
		t.Fatal(err)
	}
	if anchorCount != 1 {
		t.Fatalf("探索图锚点数 = %d，期望 1", anchorCount)
	}
	// 清理本用例新写入的 endpoint 资产（避免污染同库其它用例）。
	if _, err := pg.Exec(`DELETE FROM assets WHERE id=$1`, assetID); err != nil {
		t.Fatal(fmt.Errorf("cleanup endpoint asset: %w", err))
	}
}

func arch22WaitProxyReady(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			c.Close()
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("录制代理未就绪: %s", addr)
}
