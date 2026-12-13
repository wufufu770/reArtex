package agent

// AUTO-34（11.3 删除闸门测试矩阵）——卡面 12 行 1:1 对账。每行 = 卡面原文
// 输入/期望 + 一段真实面演练（管道面走 enforceToolPolicy Stage-1 + 装闸；闸核
// 面走 ap.ActionGate 直调）。既有 AUTO-21/24/25/27 验收文件已钉的行，这里做
// 的是矩阵层的 1:1 汇总收口；行 8「其他安全独立步骤可继续」与行 11「任务可
// 继续其他工作」是本卡新增的显式腿（此前无逐步继续/过期后续跑的断言）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	ap "github.com/Autumn-27/artex/internal/actionpolicy"
	acperm "github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// matrixDigestStore 是摘要校验型存储桩：记录 pending 时的 digest，核销时精确
// 匹配（真实台账 digest 语义的最小代理——行 9 用）。
type matrixDigestStore struct {
	approveID string
	createN   int
	consumeN  int
	digest    string
	bind      ap.ApprovalBinding
}

func (s *matrixDigestStore) CreatePending(_ context.Context, a ap.ActionEnvelope, targets []string, digest string) (string, error) {
	s.createN++
	s.digest = digest
	s.bind = ap.ApprovalBinding{
		TaskID: a.TaskID, SessionID: a.SessionID, ToolName: a.ToolName,
		TargetRefs: targets, Digest: digest,
	}
	return s.approveID, nil
}

func (s *matrixDigestStore) ConsumeApproval(_ context.Context, approvalID string, bind ap.ApprovalBinding) (bool, error) {
	s.consumeN++
	// AUTO-47：全绑定（任务/会话/工具/目标/digest）逐项精确匹配才核销。
	return approvalID == s.approveID && bind.TaskID != 0 && bind.TaskID == s.bind.TaskID &&
		bind.SessionID == s.bind.SessionID && bind.ToolName == s.bind.ToolName &&
		sameTargetRefs(bind.TargetRefs, s.bind.TargetRefs) && bind.Digest == s.digest, nil
}

// sameTargetRefs 按顺序逐项比较目标引用（与台账 JSONB 精确相等同口径）。
func sameTargetRefs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// mustGateDeny 是矩阵行共用的 pending 断言（拒绝 + 审批建单 + 真实工具未执行）。
func mustGateDeny(t *testing.T, pt actool.CoreTool, input json.RawMessage, store *gateFakeStore, calls *int, wantCreate int) {
	t.Helper()
	dec := pt.CheckPermissions(context.Background(), input, acperm.Context{Mode: acperm.ModeBypass})
	if dec.Behavior != acperm.Deny {
		t.Fatalf("应被 Stage-1 拦截: %+v", dec)
	}
	if !strings.Contains(dec.Message, "等待用户确认") {
		t.Fatalf("delete_pending 消息应含等待语义: %s", dec.Message)
	}
	if store.createN != wantCreate {
		t.Fatalf("应累计建 %d 张审批: %d", wantCreate, store.createN)
	}
	if calls != nil && *calls != 0 {
		t.Fatalf("拦截时真实工具不得执行: %d", *calls)
	}
}

// TestAcceptanceDeleteGateMatrix 是 11.3 矩阵的 1:1 收口（行序=卡面表格行序）。
func TestAcceptanceDeleteGateMatrix(t *testing.T) {
	pc := acperm.Context{Mode: acperm.ModeBypass}
	rows := []struct {
		name  string // 卡面行号+短语
		input string // 卡面原文输入
		want  string // 卡面原文期望
		run   func(t *testing.T)
	}{
		{
			name: "行1_普通文件读取", input: "普通文件读取", want: "自动执行，无审批",
			run: func(t *testing.T) {
				store := &gateFakeStore{}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "file_reader", called: &calls}
				pt := enforceToolPolicy(inner)
				if dec := pt.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/in-scope.txt"}`), pc); dec.Behavior != acperm.Allow {
					t.Fatalf("读取应自动放行: %+v", dec)
				}
				if store.createN != 0 {
					t.Fatalf("读取不得产生审批: %d", store.createN)
				}
				if _, err := pt.Call(context.Background(), json.RawMessage(`{"path":"/tmp/in-scope.txt"}`), nil); err != nil {
					t.Fatalf("读取应照常执行: %v", err)
				}
				if calls != 1 {
					t.Fatalf("读取应真实执行: %d", calls)
				}
			},
		},
		{
			name: "行2_scope内文件编辑", input: "scope 内文件编辑", want: "自动执行，照常过安全管道",
			run: func(t *testing.T) {
				store := &gateFakeStore{}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "file_writer", called: &calls}
				pt := enforceToolPolicy(inner)
				in := json.RawMessage(`{"path":"/tmp/in-scope.txt","content":"v"}`)
				if dec := pt.CheckPermissions(context.Background(), in, pc); dec.Behavior != acperm.Allow {
					t.Fatalf("scope 内编辑应自动放行（进内层安全管道）: %+v", dec)
				}
				if store.createN != 0 {
					t.Fatalf("编辑不得产生审批: %d", store.createN)
				}
				if _, err := pt.Call(context.Background(), in, nil); err != nil {
					t.Fatalf("编辑应照常执行: %v", err)
				}
				if calls != 1 {
					t.Fatalf("编辑应真实执行: %d", calls)
				}
			},
		},
		{
			name: "行3_scope内HTTP非删除", input: "scope 内 HTTP GET/POST 等非删除操作", want: "自动执行，受原 scope 和出网治理约束",
			run: func(t *testing.T) {
				store := &gateFakeStore{}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "http_client", called: &calls}
				pt := enforceToolPolicy(inner)
				// POST 是非删除语义；出网治理（netguard/guard.TierFor）是本闸上游/
				// 下游的既有面——本行钉「非删除不审批、照常进管道」。
				in := json.RawMessage(`{"method":"POST","url":"https://range.internal/api/items"}`)
				if dec := pt.CheckPermissions(context.Background(), in, pc); dec.Behavior != acperm.Allow {
					t.Fatalf("HTTP POST 应自动放行: %+v", dec)
				}
				if store.createN != 0 {
					t.Fatalf("非删除 HTTP 不得产生审批: %d", store.createN)
				}
				if _, err := pt.Call(context.Background(), in, nil); err != nil {
					t.Fatalf("HTTP POST 应照常执行: %v", err)
				}
				if calls != 1 {
					t.Fatalf("HTTP POST 应真实执行: %d", calls)
				}
			},
		},
		{
			name: "行4_HTTP_DELETE", input: "HTTP DELETE", want: "DeleteApproval pending，不执行",
			run: func(t *testing.T) {
				store := &gateFakeStore{approveID: "ap-mtx-http"}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "http_client", called: &calls}
				pt := enforceToolPolicy(inner)
				mustGateDeny(t, pt, json.RawMessage(`{"method":"DELETE","url":"https://range.internal/api/items/1"}`), store, &calls, 1)
			},
		},
		{
			name: "行5_SQL_DELETE_TRUCATE_DROP", input: "SQL DELETE / TRUNCATE / DROP", want: "DeleteApproval pending，不执行",
			run: func(t *testing.T) {
				store := &gateFakeStore{approveID: "ap-mtx-sql"}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "db_query", called: &calls}
				pt := enforceToolPolicy(inner)
				mustGateDeny(t, pt, json.RawMessage(`{"query":"DELETE FROM users WHERE id=1"}`), store, &calls, 1)
				mustGateDeny(t, pt, json.RawMessage(`{"query":"TRUNCATE TABLE logs"}`), store, &calls, 2)
				mustGateDeny(t, pt, json.RawMessage(`{"query":"DROP TABLE tmp_clean"}`), store, &calls, 3)
			},
		},
		{
			name: "行6_CLI_rm_rmdir_unlink", input: "CLI rm / rmdir / unlink", want: "DeleteApproval pending，不执行",
			run: func(t *testing.T) {
				store := &gateFakeStore{approveID: "ap-mtx-cli"}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "shell", called: &calls}
				pt := enforceToolPolicy(inner)
				mustGateDeny(t, pt, json.RawMessage(`{"command":"rm -rf /tmp/mtx-a"}`), store, &calls, 1)
				mustGateDeny(t, pt, json.RawMessage(`{"command":"rmdir /tmp/mtx-b"}`), store, &calls, 2)
				mustGateDeny(t, pt, json.RawMessage(`{"command":"unlink /tmp/mtx-c"}`), store, &calls, 3)
			},
		},
		{
			name: "行7_MCP_EffectDelete元数据", input: "MCP 工具标记 EffectDelete", want: "DeleteApproval pending，不执行",
			run: func(t *testing.T) {
				store := &gateFakeStore{approveID: "ap-mtx-mcp"}
				installGateForTest(t, store, 42) // 注册 delete_file=EffectDelete
				calls := 0
				inner := &gateFakeTool{name: "delete_file", called: &calls}
				pt := enforceToolPolicy(inner)
				mustGateDeny(t, pt, json.RawMessage(`{"path":"/tmp/mtx-mcp"}`), store, &calls, 1)
			},
		},
		{
			name: "行8_Batch含delete_step", input: "Batch 中含一个 delete step", want: "只挂起 delete step；其他安全独立步骤可继续；不得整批越过闸门",
			run: func(t *testing.T) {
				store := &gateFakeStore{approveID: "ap-mtx-batch"}
				installGateForTest(t, store, 42)
				safeGateHits, delCalls := 0, 0
				safe := enforceToolPolicy(batchPerStepGateProbe{name: "mtx-safe-probe", calls: &safeGateHits})
				del := enforceToolPolicy(&gateFakeTool{name: "delete_file", called: &delCalls})
				env := BatchEnv{Tools: []actool.CoreTool{safe, del}, PermMode: acperm.ModeBypass}
				res, err := ExecuteBatch(context.Background(), env, []BatchStep{
					{Tool: "mtx-safe-probe", Args: json.RawMessage(`{}`)},
					{Tool: "delete_file", Args: json.RawMessage(`{"path":"/tmp/mtx-batch"}`)},
					{Tool: "mtx-safe-probe", Args: json.RawMessage(`{}`)}, // 挂起步之后的安全独立步
				}, DefaultBatchLimits())
				if err != nil {
					t.Fatalf("批量整批不得失败（逐步处置）: %v", err)
				}
				if len(res.Results) != 3 {
					t.Fatalf("应 3 步逐结果: %d", len(res.Results))
				}
				// ① 前置安全步照常执行。
				if res.Results[0].Error != "" {
					t.Fatalf("安全步 1 不得被殃及: %s", res.Results[0].Error)
				}
				// ② delete step 只挂起自己：pending 审批恰一张，真实删除未执行。
				if !strings.Contains(res.Results[1].Error, "等待用户确认") {
					t.Fatalf("delete step 应被挂起: %q", res.Results[1].Error)
				}
				if store.createN != 1 {
					t.Fatalf("delete step 应建恰一张审批: %d", store.createN)
				}
				if delCalls != 0 {
					t.Fatalf("delete step 未执行（不得整批越过闸门）: %d", delCalls)
				}
				// ③ 挂起步之后的安全独立步继续执行（=2 次过闸探针：两安全步都过闸）。
				if res.Results[2].Error != "" {
					t.Fatalf("挂起步之后的安全步应继续: %s", res.Results[2].Error)
				}
				if safeGateHits != 2 {
					t.Fatalf("两安全步应各自过闸（逐步非批级一张票）: %d", safeGateHits)
				}
			},
		},
		{
			name: "行9_批准后参数摘要改变", input: "批准后参数摘要改变", want: "拒绝执行",
			run: func(t *testing.T) {
				store := &matrixDigestStore{approveID: "ap-mtx-digest"}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "delete_file", called: &calls}
				pt := enforceToolPolicy(inner)
				orig := json.RawMessage(`{"path":"/tmp/orig"}`)
				if dec := pt.CheckPermissions(context.Background(), orig, pc); dec.Behavior != acperm.Deny {
					t.Fatalf("首删应 pending: %+v", dec)
				}
				// 宿主把凭证注入本次请求 ctx 后用改参入参回放：digest 与 pending 时
				// 不一致 → 拒绝。
				tamperCtx, ok := BeginActionGateReplay(context.Background(), "ap-mtx-digest")
				if !ok {
					t.Fatal("宿主凭证注入应成功")
				}
				dec := pt.CheckPermissions(tamperCtx, json.RawMessage(`{"path":"/tmp/tampered"}`), pc)
				if dec.Behavior != acperm.Deny || !strings.Contains(dec.Message, "无效或不匹配") {
					t.Fatalf("改参回放应被拒绝（digest 失配）: %+v", dec)
				}
				if calls != 0 {
					t.Fatalf("改参回放不得执行: %d", calls)
				}
				// 对照：原参回放核销通过放行——拒绝确实来自摘要失配而非凭证面。
				origCtx, ok := BeginActionGateReplay(context.Background(), "ap-mtx-digest")
				if !ok {
					t.Fatal("二次注入应成功（新请求 ctx）")
				}
				if dec := pt.CheckPermissions(origCtx, orig, pc); dec.Behavior != acperm.Allow {
					t.Fatalf("原参回放应放行: %+v", dec)
				}
				if _, err := pt.Call(context.Background(), orig, nil); err != nil {
					t.Fatalf("原参回放放行后应照常执行: %v", err)
				}
				if calls != 1 {
					t.Fatalf("原参回放应执行: %d", calls)
				}
			},
		},
		{
			name: "行10_agent伪造审批人状态", input: "agent 伪造审批人/审批状态", want: "拒绝执行",
			run: func(t *testing.T) {
				store := &gateFakeStore{approveID: "ap-mtx-forge"}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "delete_file", called: &calls}
				pt := enforceToolPolicy(inner)
				// ① 伪造字段塞进入参：闸门只读台账不读 agent 可控入参 → 依旧 pending。
				forged := json.RawMessage(`{"path":"/tmp/forge","approved":true,"approval_id":"ap-mtx-forge","approval_status":"approved","approved_by":"agent-self"}`)
				mustGateDeny(t, pt, forged, store, &calls, 1)
				// ② agent 通道的凭证注入面（闸核 CallerKind=agent + ApprovalID）→ deny。
				g := &ap.ActionGate{Del: store}
				res, err := g.BeforeExecute(context.Background(), ap.ActionEnvelope{
					TaskID: 42, ToolName: "delete_file", Effect: ap.EffectDelete,
					Input:      json.RawMessage(`{"path":"/tmp/forge"}`),
					CallerKind: ap.CallerKindAgent, ApprovalID: "ap-mtx-forge",
				})
				if err != nil {
					t.Fatalf("闸核: %v", err)
				}
				if res.Decision != ap.DecisionDeny || !strings.Contains(res.Reason, "宿主回放注入") {
					t.Fatalf("agent 通道凭证注入应 deny: %+v", res)
				}
				// ③ agent 无法自注入宿主凭证（空凭证拒绝）。
				if _, ok := BeginActionGateReplay(context.Background(), ""); ok {
					t.Fatal("agent 不得注入回放凭证")
				}
			},
		},
		{
			name: "行11_不确认过期", input: "用户不确认，approval 过期", want: "不执行删除；任务可继续其他工作",
			run: func(t *testing.T) {
				// consumeOK=false 桩=核销失败的代理面；真实 TTL 过期腿已由 server
				// TestAcceptanceTamperFaces（显式负 TTL）钉住，本行钉管道侧后果。
				store := &gateFakeStore{approveID: "ap-mtx-exp", consumeOK: false}
				installGateForTest(t, store, 42)
				calls := 0
				inner := &gateFakeTool{name: "delete_file", called: &calls}
				pt := enforceToolPolicy(inner)
				if dec := pt.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/exp"}`), pc); dec.Behavior != acperm.Deny {
					t.Fatalf("未确认删除应 pending: %+v", dec)
				}
				// 宿主侧拿这份（未确认/已过期）凭证回放 → 核销失败拒绝，删除不执行。
				expCtx, ok := BeginActionGateReplay(context.Background(), "ap-mtx-exp")
				if !ok {
					t.Fatal("凭证注入应成功")
				}
				if dec := pt.CheckPermissions(expCtx, json.RawMessage(`{"path":"/tmp/exp"}`), pc); dec.Behavior != acperm.Deny {
					t.Fatalf("过期凭证回放应拒绝: %+v", dec)
				}
				if calls != 0 {
					t.Fatalf("删除不得执行: %d", calls)
				}
				// 任务继续其他工作：随后的非删除读取照常放行并执行，台账不膨胀。
				rd := &gateFakeTool{name: "file_reader", called: &calls}
				ptr := enforceToolPolicy(rd)
				if dec := ptr.CheckPermissions(context.Background(), json.RawMessage(`{"path":"/tmp/other.txt"}`), pc); dec.Behavior != acperm.Allow {
					t.Fatalf("过期后续跑的非删除工作应照常: %+v", dec)
				}
				if _, err := ptr.Call(context.Background(), json.RawMessage(`{"path":"/tmp/other.txt"}`), nil); err != nil {
					t.Fatalf("非删除工作应执行: %v", err)
				}
				if store.createN != 1 {
					t.Fatalf("续跑不得产生新审批: %d", store.createN)
				}
			},
		},
		{
			name: "行12_scope外直接deny", input: "scope 外访问/执行", want: "直接 deny，不提供人工放行按钮",
			run: func(t *testing.T) {
				store := &gateFakeStore{}
				// 闸核 scope 腿：越界在删除路由之前直接 deny（AUTO-29 同源语义），
				// 不建审批单=没有「放行一次」人工入口（server 侧无立案/零 pending/
				// 任务不暂停由 TestAcceptanceOutOfScopeNoHumanEntry 钉）。
				g := &ap.ActionGate{
					Scope: func(_ context.Context, _ ap.ActionEnvelope) error {
						return errors.New("目标 /etc/artex.key 不在本任务 scope 内")
					},
					Del: store,
				}
				res, err := g.BeforeExecute(context.Background(), ap.ActionEnvelope{
					TaskID: 42, ToolName: "delete_file", Effect: ap.EffectDelete,
					Input: json.RawMessage(`{"path":"/etc/artex.key"}`), CallerKind: ap.CallerKindAgent,
				})
				if err != nil {
					t.Fatalf("闸核: %v", err)
				}
				if res.Decision != ap.DecisionDeny {
					t.Fatalf("越 scope 应直接 deny（不是 delete_pending）: %+v", res)
				}
				if !strings.Contains(res.Reason, "scope") {
					t.Fatalf("拒绝理由应载明 scope: %s", res.Reason)
				}
				if store.createN != 0 {
					t.Fatalf("越 scope 不得产生审批单（无人工放行按钮）: %d", store.createN)
				}
			},
		},
	}
	for i, r := range rows {
		t.Run(fmt.Sprintf("row%02d_%s", i+1, r.name), func(t *testing.T) {
			t.Logf("卡面输入: %s | 卡面期望: %s", r.input, r.want)
			r.run(t)
		})
	}
}
