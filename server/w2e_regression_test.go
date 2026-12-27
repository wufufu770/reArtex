package server

// S3-22B / S3-22C 定向回归（先钉断言，再改实现）：
//   - P1 MCP 主发现/刷新路由（pgRefreshMCP / pgSaveMCP）与全部 [mcp] 日志不得回显
//     env_file 路径与 ?key= 凭据；502 / fail-closed 语义不变；
//   - P2 failover 返回给 planner 的错误不得带 base_url/proxy 凭据；重派/限次判定零放宽。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// w2eCaptureLogs 捕获标准 logger 的输出（同包其它用例均按串行运行）。
func w2eCaptureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	orig := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(orig) })
	return buf
}

func w2eAssertNoLeak(t *testing.T, label, text string, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(text, s) {
			t.Fatalf("%s 泄漏 %q：\n%s", label, s, text)
		}
	}
}

// TestMCPMainRoutesAndLogsRedactEnvFileAndQueryKey 钉住主路由（非 mcp-center 别名）
// 与 [mcp] 日志的脱敏：env_file 保存失败对外固定文案；刷新 502 与发现日志均不得
// 回显 env_file 路径或 ?key= 查询凭据。
func TestMCPMainRoutesAndLogsRedactEnvFileAndQueryKey(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		t.Skipf("postgres unavailable (%v)", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	s := &Server{m: m, ctx: context.Background()}

	tag := fmt.Sprint(time.Now().UnixNano())
	secretPathToken := "W2ESECRETPATH" + tag
	secretKeyToken := "W2EQUERYKEY" + tag
	envPath := filepath.Join(t.TempDir(), "mcp-"+secretPathToken+".json")
	if err := os.WriteFile(envPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	missingEnvPath := filepath.Join(t.TempDir(), "missing-"+secretPathToken+".json")
	secrets := []string{secretPathToken, secretKeyToken, "?key=", "env_file \""}

	buf := w2eCaptureLogs(t)
	buf.Reset()

	// ① pgSaveMCP 的 env_file 校验失败：400 固定文案，不回显路径/底层错误。
	saveBody, err := json.Marshal(map[string]any{
		"name": "w2e-env-" + tag, "transport": "http",
		"url":      "http://127.0.0.1:1/mcp?key=" + secretKeyToken,
		"env_file": missingEnvPath, "enabled": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/mcp", bytes.NewReader(saveBody))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.pgSaveMCP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("env_file 不可读应返回 400，实际 %d：%s", rec.Code, rec.Body.String())
	}
	w2eAssertNoLeak(t, "pgSaveMCP env_file 400 响应", rec.Body.String(), secrets...)
	w2eAssertNoLeak(t, "pgSaveMCP env_file 400 日志", buf.String(), secrets...)

	// ② pgRefreshMCP 主刷新路由：502 语义不变，响应与日志无凭据。
	target := &db.MCPServer{
		Name: "w2e-refresh-" + tag, Transport: "http",
		URL:     "http://127.0.0.1:1/mcp?key=" + secretKeyToken,
		EnvFile: envPath, Enabled: true, Args: []byte("[]"), Env: []byte("{}"),
	}
	id, err := m.pg.SaveMCP(target)
	if err != nil {
		t.Fatalf("save mcp: %v", err)
	}
	t.Cleanup(func() { _ = m.pg.DeleteMCP(id) })

	buf.Reset()
	refreshReq := httptest.NewRequest(http.MethodPost, "/api/mcp/"+itoaForTest(id)+"/refresh", nil)
	refreshReq.SetPathValue("id", itoaForTest(id))
	refreshRec := httptest.NewRecorder()
	s.pgRefreshMCP(refreshRec, refreshReq)
	if refreshRec.Code != http.StatusBadGateway {
		t.Fatalf("发现失败应返回 502，实际 %d：%s", refreshRec.Code, refreshRec.Body.String())
	}
	if !strings.Contains(refreshRec.Body.String(), "工具发现失败") {
		t.Fatalf("502 文案应保持发现失败语义：%s", refreshRec.Body.String())
	}
	w2eAssertNoLeak(t, "pgRefreshMCP 502 响应", refreshRec.Body.String(), secrets...)
	w2eAssertNoLeak(t, "pgRefreshMCP 日志", buf.String(), secrets...)

	// ③ pgSaveMCP 新增启用行的「添加后工具发现失败」[mcp] 日志。
	buf.Reset()
	newBody, err := json.Marshal(map[string]any{
		"name": "w2e-add-" + tag, "transport": "http",
		"url":      "http://127.0.0.1:1/mcp?key=" + secretKeyToken,
		"env_file": envPath, "enabled": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	addReq := httptest.NewRequest(http.MethodPost, "/api/mcp", bytes.NewReader(newBody))
	addReq.Header.Set("Content-Type", "application/json")
	addRec := httptest.NewRecorder()
	s.pgSaveMCP(addRec, addReq)
	if addRec.Code != http.StatusOK {
		t.Fatalf("保存应 200，实际 %d：%s", addRec.Code, addRec.Body.String())
	}
	var saved struct{ ID int64 }
	if err := json.Unmarshal(addRec.Body.Bytes(), &saved); err != nil || saved.ID <= 0 {
		t.Fatalf("保存响应解析失败: %v — %s", err, addRec.Body.String())
	}
	t.Cleanup(func() { _ = m.pg.DeleteMCP(saved.ID) })
	w2eAssertNoLeak(t, "pgSaveMCP 添加后发现日志", buf.String(), secrets...)

	// ④ 启动自动发现 [mcp] 日志（mcpdiscover.go）与装配连接失败 [mcp] 日志（assembly.go）。
	startup := &db.MCPServer{
		Name: "w2e-startup-" + tag, Transport: "http",
		URL:     "http://127.0.0.1:1/mcp?key=" + secretKeyToken,
		EnvFile: envPath, Enabled: true, Args: []byte("[]"), Env: []byte("{}"),
	}
	startupID, err := m.pg.SaveMCP(startup)
	if err != nil {
		t.Fatalf("save startup mcp: %v", err)
	}
	t.Cleanup(func() { _ = m.pg.DeleteMCP(startupID) })

	buf.Reset()
	s.discoverEmptyMCPsOnStartup()
	w2eAssertNoLeak(t, "启动自动发现日志", buf.String(), secrets...)

	// 装配路径：把该 MCP 设为 worker 唯一可见的 MCP，触发 connectMCP 失败日志与冷却。
	ag, err := m.pg.GetAgentByKey("worker")
	if err != nil || ag == nil {
		t.Skipf("worker agent 不存在 (%v)", err)
	}
	origVis, visErr := m.pg.AgentVisible(ag.ID, "mcp")
	if visErr != nil {
		t.Fatalf("read agent visibility: %v", visErr)
	}
	t.Cleanup(func() { _ = m.pg.SetAgentVisibilityKind(ag.ID, "mcp", origVis) })
	if err := m.pg.SetAgentVisibilityKind(ag.ID, "mcp", []int64{startupID}); err != nil {
		t.Fatalf("set agent visibility: %v", err)
	}
	mcpFailUntil.Delete(startup.Name)
	buf.Reset()
	build, err := buildAgentAssembly(m.pg, t.TempDir(), "worker", context.Background())
	if err != nil {
		t.Fatalf("buildAgentAssembly: %v", err)
	}
	for _, c := range build.Closers {
		_ = c.Close()
	}
	w2eAssertNoLeak(t, "装配连接失败日志", buf.String(), secrets...)
	if !mcpDown(startup.Name) {
		t.Fatal("连接失败必须进入冷却（fail-closed 语义不变）")
	}
}

// w2eErrProvider 返回带 base_url/proxy 凭据的原始 provider 错误。
type w2eErrProvider struct{ err error }

func (p w2eErrProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) { yield(llm.StreamEvent{}, p.err) }
}
func (p w2eErrProvider) Complete(_ context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, p.err
}

// w2eDeliveredErrProvider 先交付一个事件再吐出带凭据的错误（触发 streamOnce 的透传分支）。
type w2eDeliveredErrProvider struct{ err error }

func (p w2eDeliveredErrProvider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Text: "partial"}, nil)
		yield(llm.StreamEvent{}, p.err)
	}
}
func (p w2eDeliveredErrProvider) Complete(_ context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{}, "", llm.Usage{}, p.err
}

// TestFailoverReturnedErrorRedactsProviderCredentials 钉住 failover 透传给 planner
// 的错误（server/engine.go [planner] 规划出错日志）不带 base_url/proxy 凭据；
// classifyLaneFailure / 限次 / 重派判定依赖原始 err.Error() 关键字，零放宽。
func TestFailoverReturnedErrorRedactsProviderCredentials(t *testing.T) {
	secretA := "W2EFAILKEY" + fmt.Sprint(time.Now().UnixNano())
	secretProxy := "W2EPROXYPASS" + secretA
	rawErr := fmt.Errorf(`Post "https://user:%s@llm.example.com/v1?key=%s": dial tcp connection refused (proxy http://p:%s@127.0.0.1:8080)`,
		secretProxy, secretA, secretProxy)
	secrets := []string{secretA, secretProxy, "?key=", "user:p"}

	urls := []string{"https://llm.example.com/v1?key=" + secretA, "https://llm-b.example.com/v1?key=" + secretA}

	// ① started=true 分支（单次尝试后透传）：返回 err 不得带凭据。
	f := newEndpointFailover(9101, "w2e-single", urls,
		[]llm.Provider{w2eErrProvider{err: rawErr}, w2eErrProvider{err: rawErr}}, nil)
	_, err := streamWithFailover(f, func(prov llm.Provider) (int, bool, error) {
		_, _, _, e := prov.Complete(context.Background(), llm.CompletionRequest{})
		return 0, true, e
	})
	if err == nil {
		t.Fatal("失败必须返回错误（不得吞掉）")
	}
	w2eAssertNoLeak(t, "streamWithFailover started=true 返回错误", err.Error(), secrets...)

	// ② 无可用候选可切换：返回 err 同样不得带凭据，且切换次数不增加。
	f2 := newEndpointFailover(9102, "w2e-noswitch", urls,
		[]llm.Provider{w2eErrProvider{err: rawErr}, w2eErrProvider{err: rawErr}}, nil)
	f2.provs[1] = nil
	_, err = streamWithFailover(f2, func(prov llm.Provider) (int, bool, error) {
		_, _, _, e := prov.Complete(context.Background(), llm.CompletionRequest{})
		return 0, false, e
	})
	if err == nil || !strings.Contains(err.Error(), "所有候选端点均连接失败") {
		t.Fatalf("连接失败语义应保持：%v", err)
	}
	w2eAssertNoLeak(t, "streamWithFailover 无可切换候选返回错误", err.Error(), secrets...)
	if len(f2.switches) != 0 {
		t.Fatalf("单候选不得产生端点切换：%d", len(f2.switches))
	}

	// ③ streamOnce 已交付事件后的透传错误（planner 日志路径）。
	f3 := newEndpointFailover(9103, "w2e-stream", urls,
		[]llm.Provider{w2eDeliveredErrProvider{err: rawErr}, w2eErrProvider{err: rawErr}}, nil)
	var gotErr error
	_, retryable := f3.streamOnce(f3.provs[0], context.Background(), llm.CompletionRequest{},
		func(_ llm.StreamEvent, e error) bool {
			if e != nil {
				gotErr = e
			}
			return true
		})
	if retryable || gotErr == nil {
		t.Fatalf("已交付输出后的错误必须终止并原样交付（脱敏后）：retryable=%v err=%v", retryable, gotErr)
	}
	w2eAssertNoLeak(t, "streamOnce 交付后的透传错误", gotErr.Error(), secrets...)

	// ④ 分类/限次零放宽：带凭据的额度错误仍按 classifyLaneFailure 判定并受 X8 上限约束。
	quotaRaw := fmt.Errorf(`insufficient_quota (request to "https://user:p@llm.example.com/v1?key=%s")`, secretA)
	f4 := newEndpointFailover(9104, "w2e-quota", urls,
		[]llm.Provider{w2eErrProvider{err: quotaRaw}, w2eErrProvider{err: quotaRaw}}, nil)
	if _, ok := classifyLaneFailure(quotaRaw); !ok {
		t.Fatal("前置条件不成立：额度分类失准")
	}
	for i := 0; i < LaneQuotaRedeployMax; i++ {
		if !f4.redeployAllowed(quotaRaw) {
			t.Fatalf("额度重派第 %d 次应允许", i+1)
		}
		f4.noteRedeploy(quotaRaw)
	}
	if f4.redeployAllowed(quotaRaw) {
		t.Fatal("额度重派超过上限必须拒绝")
	}
}
