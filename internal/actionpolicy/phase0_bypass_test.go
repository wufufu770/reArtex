package actionpolicy

// AUTO-39（Phase 0 安全底座+删除闸门）缺口腿：删除语义的 shell 旁路变体
// ——绝对路径基名（/bin/rm）、env 赋值前缀（FOO=1 rm）、提权/包装前缀
// （sudo/env/nohup/…）在收口前落 ActionExec=删除直执行旁路（完成条件
// 「所有删除路径先 pending、不可能直接执行」被绕开）。生产收口在
// classify.go classifyArgv（前缀剥离+基名归一）；本文件钉住：
//   ① 旁路变体全判 delete 且目标不丢；
//   ② 非删除命令带前缀照常 exec（不过判成 delete——收口只收紧不放松）；
//   ③ 闸面 /bin/rm 与 sudo rm 照旧 delete_pending（建单恰一张、目标在册）。
// 卡面其余四条（A 类修复清单/ToolMeta+ActionGate 全形态覆盖/delete_approvals
// 表+API+digest/intercept ask 与 delete approval 分离）为既有已钉面——
// 分别由 118 线各 A 卡专测、AUTO-24/25/26/27/34 矩阵、AUTO-24/31 台账与
// digest 回放、AUTO-31/33 L-01 分档承载，引用不重复。

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// TestPhaseZeroShellDeleteBypassVariants ①+②：旁路变体 delete 判定与
// 非删除控制。
func TestPhaseZeroShellDeleteBypassVariants(t *testing.T) {
	for _, tc := range []struct {
		line    string
		targets []string
	}{
		{"/bin/rm -rf /tmp/x", []string{"/tmp/x"}},
		{"/usr/bin/unlink /tmp/y", []string{"/tmp/y"}},
		{"/bin/shred /tmp/s", []string{"/tmp/s"}},
		{"FOO=1 rm x", []string{"x"}},
		{"sudo rm -rf /var/tmp/z", []string{"/var/tmp/z"}},
		{"env FOO=1 /bin/rm x", []string{"x"}},
		{"nohup rm a b", []string{"a", "b"}},
		{"command rmdir /tmp/d", []string{"/tmp/d"}},
		{"/bin/bash -c 'rm -rf /tmp/w'", []string{"/tmp/w"}},
		{"sudo /bin/bash -c 'rm a && ls'", []string{"a"}},
	} {
		cls, ts := classifyShell(tc.line)
		if cls != ActionDelete {
			t.Fatalf("%q 应识别为 delete（旁路收口），got %q", tc.line, cls)
		}
		if !reflect.DeepEqual(ts, tc.targets) {
			t.Fatalf("%q 目标 = %v, want %v", tc.line, ts, tc.targets)
		}
	}
	// 非删除控制：前缀+非删除命令照常 exec，不因前缀剥离而扩大删除判定。
	for _, line := range []string{
		"sudo apt-get install foo",
		"env FOO=1 /bin/echo hi",
		"/bin/echo hi",
		"nohup make build",
		"FOO=1 ls -la",
	} {
		if cls, _ := classifyShell(line); cls == ActionDelete {
			t.Fatalf("%q 是非删除命令，不得判成 delete（收口不得放松）", line)
		}
	}
}

// TestPhaseZeroGatePendingOnBypassVariants ③：闸面腿——旁路变体进闸照旧
// delete_pending（建单恰一张、目标在册、scope 腿在删除路由之前照常生效）。
func TestPhaseZeroGatePendingOnBypassVariants(t *testing.T) {
	ctx := context.Background()
	for _, cmd := range []string{"/bin/rm -rf /tmp/pz-a", "sudo rm /tmp/pz-b"} {
		store := &fakeDeleteStore{approveID: "ap-pz"}
		gate := &ActionGate{
			Scope: func(ctx context.Context, a ActionEnvelope) error { return nil },
			Del:   store,
		}
		res, err := gate.BeforeExecute(ctx, ActionEnvelope{TaskID: 41, ToolName: "shell",
			Effect: EffectExecute, Input: json.RawMessage(`{"command":"` + cmd + `"}`)})
		if err != nil || res.Decision != DecisionDeletePending {
			t.Fatalf("%q 进闸应 delete_pending: res=%v err=%v", cmd, res.String(), err)
		}
		if store.createCalls != 1 || !reflect.DeepEqual(store.lastTargets, []string{afterFlag(cmd)}) {
			t.Fatalf("%q 建单面不符: create=%d targets=%v", cmd, store.createCalls, store.lastTargets)
		}
	}
	// 对照：scope 越界时旁路变体在删除路由之前就被 deny（不建审批单）。
	store := &fakeDeleteStore{}
	gate := &ActionGate{
		Scope: func(ctx context.Context, a ActionEnvelope) error { return errors.New("越 scope") },
		Del:   store,
	}
	res, err := gate.BeforeExecute(ctx, ActionEnvelope{TaskID: 41, ToolName: "shell",
		Effect: EffectExecute, Input: json.RawMessage(`{"command":"/bin/rm -rf /tmp/pz-c"}`)})
	if err != nil || res.Decision != DecisionDeny || store.createCalls != 0 {
		t.Fatalf("越 scope 应先 deny 不建单: res=%v err=%v create=%d", res.String(), err, store.createCalls)
	}
}

// afterFlag 取命令行的最后一个参数当目标（测试小助手——上表形态的
// 目标恒为末参）。
func afterFlag(line string) string {
	for i := len(line) - 1; i >= 0; i-- {
		if line[i] == ' ' {
			return line[i+1:]
		}
	}
	return line
}
