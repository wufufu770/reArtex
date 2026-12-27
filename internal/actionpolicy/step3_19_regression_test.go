package actionpolicy

// Step3 十九轮 A 分片 P0-2（Tier-0，需 A-16）：
//   - ANSI-C 引用 $'...' 把删除旗标/命令名包起来时，执行面（shellcmd.Parse
//     解码 argv）看见的是 -D / -d / git / clean，而旧 classifyShell 走 legacy
//     tokenizeArgv 只看见 $-D / $git / $clean ⇒ ClassifyAction 落 ActionExec
//     而 gitReadOnly 按解码形态又可能判只读，形成「既非删除、又只读」双重放行，
//     绕过 DeleteApproval 人工审批闸。
//   - 本文件先钉死断言，再要求 classifyShell/classifyArgv 使用与执行面一致的
//     shellcmd.Parse 解码 argv（P0-1 词法层同步增加 ANSI-C 解码），无法安全
//     解析时 fail-closed 交完整扫描/审批；textField 折叠键与纯只读语义不变。
import (
	"encoding/json"
	"reflect"
	"testing"
)

func step3_19Classify(t *testing.T, cmd string) (ActionClass, []string) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		t.Fatalf("构造 shell 载荷失败 %q: %v", cmd, err)
	}
	cls, ts, err := ClassifyAction(ToolMeta{Name: "Bash", Effect: EffectExecute}, payload)
	if err != nil {
		t.Fatalf("ClassifyAction(%q) 不应报错: %v", cmd, err)
	}
	return cls, ts
}

// TestStep3_19ANSICQuotedDeleteLegs 钉住 P0-2 绕过面：ANSI-C 引用的删除
// 旗标与命令名均必须命中既有删除腿，目标提取口径逐字不变。
func TestStep3_19ANSICQuotedDeleteLegs(t *testing.T) {
	cases := []struct {
		cmd     string
		targets []string
		why     string
	}{
		{
			cmd:     `git branch $'-D' main`,
			targets: []string{"main"},
			why:     "执行面解码 $'-D' 得 -D，旧分类面见 $-D 漏掉 branch 删除腿",
		},
		{
			cmd:     `$'git' branch -D main`,
			targets: []string{"main"},
			why:     "执行面解码 $'git' 得 git，旧分类面见 $git 漏掉整个 case git",
		},
		{
			cmd:     `git tag $'-d' v1`,
			targets: []string{"v1"},
			why:     "执行面解码 $'-d' 得 -d，旧分类面见 $-d 漏掉 tag 删除腿",
		},
		{
			cmd:     `$'git' clean -fd`,
			targets: nil,
			why:     "执行面解码 $'git' 得 git，clean 为无条件删除腿（参数全是旗标，无目标）",
		},
		{
			cmd:     `$'rm' -rf /tmp/s319`,
			targets: []string{"/tmp/s319"},
			why:     "ANSI-C 引用的无参删除命令同样必须命中 shellDeleteCommands",
		},
	}
	for _, tc := range cases {
		cls, ts := step3_19Classify(t, tc.cmd)
		if cls != ActionDelete {
			t.Errorf("%q 必须识别为 ActionDelete（%s），got %s", tc.cmd, tc.why, cls)
		}
		if !reflect.DeepEqual(ts, tc.targets) {
			t.Errorf("%q 目标应为 %v（%s），got %v", tc.cmd, tc.targets, tc.why, ts)
		}
	}
}

// TestStep3_19UnparseableANSICFailClosed 钉住 fail-closed 边界：ANSI-C 引用
// 不闭合/词法层无法安全还原时不得降级为可直放的 ActionExec；普通不闭合引号
// 仍维持既有「留在执行守卫」口径。
func TestStep3_19UnparseableANSICFailClosed(t *testing.T) {
	if cls, _ := step3_19Classify(t, `git branch $'-D main`); cls != ActionDelete {
		t.Errorf("未闭合 ANSI-C 引用必须 fail-closed 交删除审批，got %s", cls)
	}
	if cls, _ := step3_19Classify(t, `rm "a`); cls != ActionExec {
		t.Errorf("普通不闭合引号仍按既有口径留执行守卫，got %s", cls)
	}
}

// TestStep3_19ReadOnlyAndFoldedKeysUnchanged 钉住纯只读语义与 textField
// 折叠键 fail-closed 口径不被词法归一改动。
func TestStep3_19ReadOnlyAndFoldedKeysUnchanged(t *testing.T) {
	for _, cmd := range []string{
		`git status`,
		`echo hi`,
		`echo $'-D'`,
		`git status $'-D'`,
		`git branch --merged`,
	} {
		if cls, ts := step3_19Classify(t, cmd); cls != ActionExec || len(ts) != 0 {
			t.Errorf("纯只读/非删除命令不得误判删除: %q → cls=%s ts=%v", cmd, cls, ts)
		}
	}
	// textField 折叠键：重复 command/COMMAND 键复合串仍须命中删除腿。
	folded := []byte(`{"command":"echo hi","COMMAND":"git branch $'-D' main"}`)
	cls, _, err := ClassifyAction(ToolMeta{Name: "Bash", Effect: EffectExecute}, folded)
	if err != nil || cls != ActionDelete {
		t.Fatalf("重复折叠键 + ANSI-C 删除腿应 fail-closed 判 delete: cls=%s err=%v", cls, err)
	}
}
