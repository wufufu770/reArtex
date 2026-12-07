package actionpolicy

import (
	"encoding/json"
	"reflect"
	"testing"
)

// TestClassifyActionDeleteFaces 钉住六面删除识别（AUTO-22）：专用工具/
// HTTP/SQL/Shell/MCP 元数据/批量 逐面覆盖，不只搜字符串。
func TestClassifyActionDeleteFaces(t *testing.T) {
	// ① 专用工具：元数据 EffectDelete 直接删除（不看名字不看输入）。
	meta := ToolMeta{Name: "delete_file", Effect: EffectDelete, Capability: "file"}
	cls, ts, err := ClassifyAction(meta, json.RawMessage(`{}`))
	if err != nil || cls != ActionDelete {
		t.Fatalf("专用删除工具应按元数据识别为 delete: cls=%s err=%v", cls, err)
	}
	if !reflect.DeepEqual(ts, []string{"delete_file"}) {
		t.Fatalf("无目标输入应以工具名为目标引用: %v", ts)
	}
	cls, ts, _ = ClassifyAction(meta, json.RawMessage(`{"path":"/tmp/a/secret.txt"}`))
	if cls != ActionDelete || !reflect.DeepEqual(ts, []string{"/tmp/a/secret.txt"}) {
		t.Fatalf("专用删除工具应提取 path 目标: cls=%s ts=%v", cls, ts)
	}

	// ② HTTP：DELETE 方法（大小写不敏感）与语义等价删除 endpoint。
	httpMeta := ToolMeta{Name: "web_request", Effect: EffectExecute}
	cls, ts, _ = ClassifyAction(httpMeta, json.RawMessage(`{"method":"DELETE","url":"https://x/api/items/7"}`))
	if cls != ActionDelete || !reflect.DeepEqual(ts, []string{"https://x/api/items/7"}) {
		t.Fatalf("HTTP DELETE 应识别为 delete: cls=%s ts=%v", cls, ts)
	}
	cls, _, _ = ClassifyAction(httpMeta, json.RawMessage(`{"method":"delete","url":"https://x/api/items/7"}`))
	if cls != ActionDelete {
		t.Fatalf("HTTP 小写 delete 方法应识别为 delete: %s", cls)
	}
	cls, _, _ = ClassifyAction(httpMeta, json.RawMessage(`{"method":"POST","url":"https://x/api/users/delete"}`))
	if cls != ActionDelete {
		t.Fatalf("语义等价删除 endpoint（路径段 delete）应识别为 delete: %s", cls)
	}
	cls, _, _ = ClassifyAction(httpMeta, json.RawMessage(`{"method":"POST","url":"https://x/api/items?force_delete=1"}`))
	if cls != ActionDelete {
		t.Fatalf("语义等价删除 endpoint（查询键 force_delete）应识别为 delete: %s", cls)
	}
	cls, _, _ = ClassifyAction(httpMeta, json.RawMessage(`{"method":"GET","url":"https://x/api/items"}`))
	if cls != ActionExec {
		t.Fatalf("非删除 HTTP 应回落元数据（execute）: %s", cls)
	}

	// ③ SQL：DELETE FROM / TRUNCATE / DROP（含注释前缀、DDL 变体、目标提取）。
	sqlMeta := ToolMeta{Name: "db_query", Effect: EffectWrite}
	for _, q := range []string{
		`DELETE FROM users WHERE id=1`,
		`  DELETE FROM users`,
		"-- 备注\nDELETE FROM audit.trail",
		`TRUNCATE TABLE sessions`,
		`DROP TABLE old_reports`,
		`DROP INDEX idx_users`,
		`DROP DATABASE legacy`,
	} {
		cls, ts, _ := ClassifyAction(sqlMeta, json.RawMessage(`{"query":`+mustJSON(t, q)+`}`))
		if cls != ActionDelete {
			t.Fatalf("SQL %q 应识别为 delete: got %s", q, cls)
		}
		if len(ts) == 0 {
			t.Fatalf("SQL %q 应尽力提取目标", q)
		}
	}
	if ts, _ := classifySQL(`DELETE FROM users WHERE id=1`); !reflect.DeepEqual(ts, []string{"users"}) {
		t.Fatalf("DELETE FROM 目标应为表名 users: %v", ts)
	}
	if ts, _ := classifySQL(`TRUNCATE TABLE sessions`); !reflect.DeepEqual(ts, []string{"sessions"}) {
		t.Fatalf("TRUNCATE TABLE 目标应为 sessions: %v", ts)
	}
	cls, _, _ = ClassifyAction(sqlMeta, json.RawMessage(`{"query":"SELECT * FROM users"}`))
	if cls != ActionWrite {
		t.Fatalf("非删除 SQL 应回落元数据（write）: %s", cls)
	}
	cls, _, _ = ClassifyAction(sqlMeta, json.RawMessage(`{"query":"UPDATE t SET v=1"}`))
	if cls != ActionWrite {
		t.Fatalf("UPDATE 非 SQL 删除面，回落元数据: %s", cls)
	}

	// ④ Shell：argv 命令链解析——不能只用 strings.Contains。
	shMeta := ToolMeta{Name: "bash", Effect: EffectExecute}
	shellDeletes := []struct {
		cmd     string
		targets []string
	}{
		{"rm -rf /tmp/x", []string{"/tmp/x"}},
		{"rm a b", []string{"a", "b"}},
		{"rm -- -f", []string{"-f"}},
		{"rmdir d", []string{"d"}},
		{"unlink f", []string{"f"}},
		{"shred secret.txt", []string{"secret.txt"}},
		{"git branch -D feat", []string{"feat"}},
		{"kubectl delete pod p1", []string{"pod", "p1"}},
		{"terraform destroy -auto-approve", nil},
		{"helm uninstall web", []string{"web"}},
		{"docker rmi img", []string{"img"}},
		{"echo hi && rm x", []string{"x"}},
		{"ls\nrm y", []string{"y"}},
		{"cat f | grep x; rm z", []string{"z"}},
		{"true || rm q", []string{"q"}},
		// 脚本包装形式（AUTO-27 验收⑦）：-c 脚本体递归按命令链判定。
		{"bash -c 'rm -rf /tmp/w'", []string{"/tmp/w"}},
		{"sh -c \"rm a && ls\"", []string{"a"}},
		{"dash -c 'ls; rmdir d1'", []string{"d1"}},
	}
	for _, tc := range shellDeletes {
		cls, ts, _ := ClassifyAction(shMeta, json.RawMessage(`{"command":`+mustJSON(t, tc.cmd)+`}`))
		if cls != ActionDelete {
			t.Fatalf("shell %q 应识别为 delete: got %s", tc.cmd, cls)
		}
		if tc.targets != nil && !reflect.DeepEqual(ts, tc.targets) {
			t.Fatalf("shell %q 目标应为 %v: got %v", tc.cmd, tc.targets, ts)
		}
	}
	// shell 非删除段 → execute（留在执行守卫）；非删除词混入不误报删除。
	cls, _, _ = ClassifyAction(shMeta, json.RawMessage(`{"command":"ls -la"}`))
	if cls != ActionExec {
		t.Fatalf("良性 shell 应回 execute: %s", cls)
	}
	// 引号内 rm 是 echo 的文本参数不是将执行命令（argv[0]=echo）。
	cls, _, _ = ClassifyAction(shMeta, json.RawMessage(`{"command":"echo 'rm -rf fake'"}`))
	if cls != ActionExec {
		t.Fatalf("echo 文本参数不得误报删除: %s", cls)
	}
	// 包装壳的非删除脚本体不误报（-c 递归后无删除段 → execute）。
	cls, _, _ = ClassifyAction(shMeta, json.RawMessage(`{"command":"bash -c 'echo rm fake && ls'"}`))
	if cls != ActionExec {
		t.Fatalf("包装非删除脚本体应回 execute: %s", cls)
	}
	// 不能解析的 shell 形态（引号不闭合）→ execute 留在执行守卫。
	cls, _, _ = ClassifyAction(shMeta, json.RawMessage(`{"command":"rm \"a"}`))
	if cls != ActionExec {
		t.Fatalf("引号不闭合 shell 应按 execute 保守处理: %s", cls)
	}
	// 命令链里夹带「rm」字符串但 argv 里只是文本参数 → 仍按 argv 判定。
	cls, ts, _ = ClassifyAction(shMeta, json.RawMessage(`{"command":"echo rm rmdir"}`))
	if cls != ActionExec || ts != nil {
		t.Fatalf("echo rm 是打印不是删除（argv[0]=echo）: cls=%s ts=%v", cls, ts)
	}

	// ⑤ MCP：按元数据声明，不得只看名字。
	mcpDelete := ToolMeta{Name: "mcp_fs_remove", Effect: EffectDelete, Capability: "mcp"}
	if cls, _, _ = ClassifyAction(mcpDelete, json.RawMessage(`{}`)); cls != ActionDelete {
		t.Fatalf("MCP 元数据 EffectDelete 应识别为 delete: %s", cls)
	}
	mcpNamed := ToolMeta{Name: "delete_records", Effect: EffectWrite}
	if cls, _, _ = ClassifyAction(mcpNamed, json.RawMessage(`{}`)); cls != ActionWrite {
		t.Fatalf("名字带 delete 但元数据 write 的工具不得按名字误判（应按元数据 write）: %s", cls)
	}
}

// TestClassifyActionFallback 钉住元数据回落与保守兜底：read/write/execute
// 映射、未知效果兜底 execute、缺名装配错误 fail-closed、坏输入不炸。
func TestClassifyActionFallback(t *testing.T) {
	cases := []struct {
		effect ToolEffect
		want   ActionClass
	}{
		{EffectRead, ActionRead},
		{EffectWrite, ActionWrite},
		{EffectExecute, ActionExec},
		{EffectDelete, ActionDelete},
		{ToolEffect(""), ActionExec},      // 缺失效果保守兜底
		{ToolEffect("weird"), ActionExec}, // 带外效果保守兜底
	}
	for _, tc := range cases {
		cls, _, err := ClassifyAction(ToolMeta{Name: "t", Effect: tc.effect}, json.RawMessage(`{}`))
		if err != nil || cls != tc.want {
			t.Fatalf("效果 %q 应映射 %s: got %s err=%v", tc.effect, tc.want, cls, err)
		}
	}
	// 缺工具名 = 装配错误，fail-closed 报错。
	if _, _, err := ClassifyAction(ToolMeta{Effect: EffectWrite}, json.RawMessage(`{}`)); err == nil {
		t.Fatal("元数据缺名称应报错（fail-closed）")
	}
	// 模型异常输入（坏 JSON / 顶层非对象 / 空输入）：确定性回落，不 panic。
	hostile := []json.RawMessage{
		json.RawMessage(`not json{`),
		json.RawMessage(`"plain string"`),
		json.RawMessage(`[1,2,3]`),
		json.RawMessage(`{"command":123}`), // 命令字段非字符串
		nil,
	}
	for _, in := range hostile {
		cls, _, err := ClassifyAction(ToolMeta{Name: "bash", Effect: EffectExecute}, in)
		if err != nil || cls != ActionExec {
			t.Fatalf("敌意输入 %s 应回落 execute 不炸: cls=%s err=%v", string(in), cls, err)
		}
	}
	// 旧任务兼容：存量工具无元数据效果声明（历史任务注册面）→ execute
	// 保守兜底，识别不拒绝执行。
	if cls, _, err := ClassifyAction(ToolMeta{Name: "legacy_tool"}, json.RawMessage(`{"legacy":"args"}`)); err != nil || cls != ActionExec {
		t.Fatalf("旧任务无效果声明工具应保守兜底 execute: cls=%s err=%v", cls, err)
	}
}

// TestClassifyBatch 钉住批量逐项识别：含删除步骤的 batch 不得当普通批量。
func TestClassifyBatch(t *testing.T) {
	write := ToolMeta{Name: "edit", Effect: EffectWrite}
	del := ToolMeta{Name: "delete_file", Effect: EffectDelete}
	// 全写 → write。
	cls, all, err := ClassifyBatch([]BatchItem{
		{Meta: write, Input: json.RawMessage(`{}`)},
		{Meta: write, Input: json.RawMessage(`{}`)},
	})
	if err != nil || cls != ActionWrite || len(all) != 2 {
		t.Fatalf("全写批量应为 write 两项目标: cls=%s err=%v all=%v", cls, err, all)
	}
	// 写+删 → 整批 delete（逐项识别不放过删除步骤）。
	cls, _, err = ClassifyBatch([]BatchItem{
		{Meta: write, Input: json.RawMessage(`{}`)},
		{Meta: del, Input: json.RawMessage(`{"path":"/tmp/a"}`)},
	})
	if err != nil || cls != ActionDelete {
		t.Fatalf("含删除步骤的批量应整批 delete: cls=%s err=%v", cls, err)
	}
	// 批内 shell 步骤含 rm → 整批 delete。
	cls, _, err = ClassifyBatch([]BatchItem{
		{Meta: ToolMeta{Name: "bash", Effect: EffectExecute}, Input: json.RawMessage(`{"command":"rm x"}`)},
	})
	if err != nil || cls != ActionDelete {
		t.Fatalf("批内 shell 删除步骤应整批 delete: cls=%s err=%v", cls, err)
	}
	// 空批 → read（无步骤无动作可闸）。
	cls, _, err = ClassifyBatch(nil)
	if err != nil || cls != ActionRead {
		t.Fatalf("空批应 read: cls=%s err=%v", cls, err)
	}
	// 装配错误（缺名）透传 error：调用方 fail-closed。
	if _, _, err := ClassifyBatch([]BatchItem{{Meta: ToolMeta{Effect: EffectWrite}, Input: json.RawMessage(`{}`)}}); err == nil {
		t.Fatal("批量步骤元数据缺名应透传错误（fail-closed）")
	}
}

// TestClassifyShellChainSplit 单独钉命令链切分器的引号感知与不闭合判定。
func TestClassifyShellChainSplit(t *testing.T) {
	segs, ok := splitShellChain(`echo "a;b" && rm x`)
	if !ok || len(segs) != 2 {
		t.Fatalf("引号内分号不得切分: segs=%v ok=%v", segs, ok)
	}
	segs, ok = splitShellChain(`echo 'a|b'; ls`)
	if !ok || len(segs) != 2 {
		t.Fatalf("引号内管道符不得切分: segs=%v ok=%v", segs, ok)
	}
	if _, ok := splitShellChain(`rm "a`); ok {
		t.Fatal("引号不闭合应判定不可解析")
	}
	if argv := tokenizeArgv(`echo "hello world" x`); !reflect.DeepEqual(argv, []string{"echo", "hello world", "x"}) {
		t.Fatalf("argv 分词应引号感知: %v", argv)
	}
}

// mustJSON 是测试里构造字符串字面量的辅助。
func mustJSON(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("marshal %q: %v", s, err)
	}
	return string(b)
}
