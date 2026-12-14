package agent

// AUTO-59（A59-3）Tier-0 那一行的验收（T16）：policyTool.CheckPermissions 把
// acperm.Context.WorkingDir **原样**交给 checkActionGateWithWorkDir。
//
// 为什么这一行必须被钉住：WorkingDir 不在 ctx 里，只存在于 CheckPermissions 的
// 形参 pc；而 pc.WorkingDir 与工具真正执行时的 ToolContext.WorkingDir 同字段同源
// （都是 norma 的 l.in.WorkingDir），这正是「绑定执行期真正生效的目录」的支点。
// 若这一行退回旧入口（或有人把它写成常量），运行面身份第三面就恒为空 ⇒ 台账
// 拒建单 ⇒ 删除审批永远建不出、也核销不了（fail-closed，方向是删不了）。
//
// 三条承诺：
//   1. 逐字转交：封套里的 WorkingDir 与传入的 pc.WorkingDir **逐字相等**——含空格、
//      含非 ASCII、以及一个与进程 cwd 不同的目录（防「写成常量 / 拿 cwd 顶替」）；
//   2. 空值不兜底：pc.WorkingDir == "" 就照实传到台账（不变成 "/"、进程 cwd、
//      任务目录），由台账侧拒建单；
//   3. 入参不可伪造：入参 JSON 里的 working_dir 字段不影响最终投影（采信它等于
//      让调用方自报身份）。
//
// 观测点用**台账侧收到的封套**（runIDStore.lastEnv，见 actiongate_run_identity_test.go）
// ——它是被闸核 BeforeExecute 送进 CreatePending 的同一个 ap.ActionEnvelope，也就是
// 投影的最终形态；替身按 db 侧契约建模（三面任一为空即拒建单且不落行），
// 全用例不触库、不发任何 LLM 请求。

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	acperm "github.com/Autumn-27/norma/permission"
)

// t16ProbeDir 是本用例的「意图级」工作目录（与进程 cwd 无关）。
const t16ProbeDir = "/srv/work-data/intent-7"

// t16Delete 造一个删除面探测工具并包上策略装饰器。工具名用既有夹具已登记
// EffectDelete 的 delete_file，走与生产同一条 Stage-1 路径（pathguard →
// 入参路径 → ActionGate），不绕任何一腿。
func t16Delete() *policyTool {
	return enforceToolPolicy(&gateFakeTool{name: "delete_file"}).(*policyTool)
}

// TestPolicyToolPassesWorkingDirVerbatim 钉承诺 1：pc.WorkingDir 逐字到达台账。
func TestPolicyToolPassesWorkingDirVerbatim(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("取进程 cwd 失败: %v", err)
	}

	cases := []struct {
		name string
		dir  string
	}{
		// 空格 + 非 ASCII：任何「按空白切分后再拼」或「转义/归一化」的实现都会在这里露馅。
		{name: "含空格与非 ASCII 的目录", dir: "/srv/artex work/意图-7/输出"},
		// 与进程 cwd 不同的目录：防「拿 cwd 顶替」或「写成常量」。
		{name: "与进程 cwd 不同的目录", dir: filepath.Join(cwd, "artex-t16-not-cwd")},
	}

	input := json.RawMessage(`{"path":"/srv/work-data/intent-7/out.bin"}`)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.dir == cwd {
				t.Fatalf("用例前提不成立：目录等于进程 cwd（%q）", c.dir)
			}
			store := newRunIDStore()
			installGateForTest(t, store, 42)

			dec := t16Delete().CheckPermissions(runIdentityCtx("worker", 7), input,
				acperm.Context{Mode: acperm.ModeBypass, WorkingDir: c.dir})

			// 删除必须仍被 Stage-1 拦成待审批：本卡只放行「目录能被送达」，
			// 不放行「删除本身」——动作语义一字未动。
			if dec.Behavior != acperm.Deny {
				t.Fatalf("删除应被拦为待审批: %+v", dec)
			}
			if !strings.Contains(dec.Message, "等待用户确认") || !strings.Contains(dec.Message, "ap-run-id-1") {
				t.Fatalf("待审批消息应含等待语义与审批 id: %q", dec.Message)
			}
			if store.createCalls != 1 {
				t.Fatalf("应恰建一张审批: %d（拒建原因: %q）", store.createCalls, store.rejectReason)
			}

			// 最终投影：封套里的目录与形参逐字相等。
			if got := store.lastEnv.WorkingDir; got != c.dir {
				t.Fatalf("封套 WorkingDir 必须与 pc.WorkingDir 逐字相等: got %q want %q", got, c.dir)
			}
			// 落行的目录同源（适配器原样透传，没有二次加工）。
			row, ok := store.created["ap-run-id-1"]
			if !ok {
				t.Fatalf("应已落行: %q", store.rejectReason)
			}
			if row.WorkingDir != c.dir {
				t.Fatalf("台账落行的 WorkingDir 应与形参一致: got %q want %q", row.WorkingDir, c.dir)
			}
			// 另两面仍来自运行上下文（本卡未动）。
			if store.lastEnv.AgentKey != "worker" || store.lastEnv.IntentID != 7 {
				t.Fatalf("lane/意图应仍取自 ctx: agent=%q intent=%d", store.lastEnv.AgentKey, store.lastEnv.IntentID)
			}
		})
	}
}

// TestPolicyToolEmptyWorkingDirIsNotBackfilled 钉承诺 2：空目录照实传下去，
// 由台账侧拒建单——接线层不得填任何「看起来像身份」的兜底值。
func TestPolicyToolEmptyWorkingDirIsNotBackfilled(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("取进程 cwd 失败: %v", err)
	}
	store := newRunIDStore()
	installGateForTest(t, store, 42)

	dec := t16Delete().CheckPermissions(runIdentityCtx("worker", 7),
		json.RawMessage(`{"path":"/srv/work-data/out.bin"}`),
		acperm.Context{Mode: acperm.ModeBypass}) // WorkingDir 留空

	// 建单被台账拒 ⇒ 接线层 fail-closed 拒绝，方向仍是删不了。
	if dec.Behavior != acperm.Deny {
		t.Fatalf("空工作目录必须拒绝（建不出单就绝不能放行）: %+v", dec)
	}
	if !strings.Contains(dec.Message, "fail-closed") || !strings.Contains(dec.Message, "working_dir") {
		t.Fatalf("拒绝应指出缺 working_dir（根因可见）: %q", dec.Message)
	}

	got := store.lastEnv.WorkingDir
	if got != "" {
		t.Fatalf("空目录不得被兜底填上: %q", got)
	}
	for _, forbidden := range []string{"/", cwd, ".", t16ProbeDir} {
		if got == forbidden {
			t.Fatalf("工作目录被兜底成 %q —— 兜底值等于伪造身份", forbidden)
		}
	}
	if len(store.created) != 0 {
		t.Fatalf("空目录不得落行: %v", store.created)
	}
	// lane 与意图照常投影：拒绝来自目录，不是身份整体没接上。
	if store.lastEnv.AgentKey != "worker" || store.lastEnv.IntentID != 7 {
		t.Fatalf("lane/意图应正常投影: agent=%q intent=%d", store.lastEnv.AgentKey, store.lastEnv.IntentID)
	}
}

// TestPolicyToolIgnoresInputWorkingDirField 钉承诺 3：入参 JSON 里的
// working_dir / agent_key / intent_id 都是死字段——身份只能由宿主运行上下文
// 与执行期形参送进来。
func TestPolicyToolIgnoresInputWorkingDirField(t *testing.T) {
	store := newRunIDStore()
	installGateForTest(t, store, 42)

	// 调用方自报一个「另一个意图」的目录与身份。
	input := json.RawMessage(`{"path":"/srv/work-data/intent-7/out.bin","working_dir":"/srv/work-data/intent-99","agent_key":"planner","intent_id":99}`)
	dec := t16Delete().CheckPermissions(runIdentityCtx("worker", 7), input,
		acperm.Context{Mode: acperm.ModeBypass, WorkingDir: t16ProbeDir})

	if dec.Behavior != acperm.Deny || !strings.Contains(dec.Message, "等待用户确认") {
		t.Fatalf("删除应仍被拦为待审批: %+v", dec)
	}
	env := store.lastEnv
	if env.WorkingDir != t16ProbeDir {
		t.Fatalf("工作目录只能来自执行期形参: got %q want %q", env.WorkingDir, t16ProbeDir)
	}
	if env.WorkingDir == "/srv/work-data/intent-99" {
		t.Fatal("入参 JSON 的 working_dir 被采信了——调用方自报身份")
	}
	if env.AgentKey != "worker" || env.IntentID != 7 {
		t.Fatalf("lane/意图只能来自 ctx: agent=%q intent=%d", env.AgentKey, env.IntentID)
	}
}
