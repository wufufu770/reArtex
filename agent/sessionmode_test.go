package agent

// H-01 单循环硬锁测试：剥离核（StripSpawnTools）、分发层确定性拒绝核
// （CheckSpawnAllowed）、清单确定性。装配层接线（server/assembly.go 的锁定分支
// 剥 spawn_task）由 server/selfloop_test.go 的 TestSingleLoopStripsSpawnTask
// 钉住——本文件只测 agent 侧纯函数。

import (
	"errors"
	"reflect"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// namesOf 取工具名列表。工具桩复用本包 schemafingerprint_test.go 的 fakeTool
// （键名字面量，勿用位置字面量）。
func namesOf(tools []actool.CoreTool) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Name())
	}
	return out
}

func TestStripSpawnToolsSingleLoop(t *testing.T) {
	base := []actool.CoreTool{
		fakeTool{name: "spawn_task"}, fakeTool{name: "Read"}, fakeTool{name: "propose_task_escalation"},
		fakeTool{name: "Bash"}, fakeTool{name: "Skill"},
	}
	got := StripSpawnTools(base, SessionModeSingleLoop)
	want := []string{"Read", "propose_task_escalation", "Bash", "Skill"}
	if !reflect.DeepEqual(namesOf(got), want) {
		t.Fatalf("single_loop 剥离后应只剩 %v，得到 %v", want, namesOf(got))
	}
	// propose_task_escalation 是 UI 提案卡（不建任务），按卡面边界条款必须保留。
	for _, n := range namesOf(got) {
		if n == "spawn_task" {
			t.Fatal("spawn_task 不应出现在单循环工具面")
		}
	}
}

func TestStripSpawnToolsPassthrough(t *testing.T) {
	base := []actool.CoreTool{fakeTool{name: "spawn_task"}, fakeTool{name: "Read"}}
	for _, mode := range []SessionMode{"", "other_mode"} {
		got := StripSpawnTools(base, mode)
		if !reflect.DeepEqual(namesOf(got), []string{"spawn_task", "Read"}) {
			t.Fatalf("mode %q 应原样透传，得到 %v", mode, namesOf(got))
		}
	}
	// nil / 空面不 panic。
	if got := StripSpawnTools(nil, SessionModeSingleLoop); len(got) != 0 {
		t.Fatalf("空面应返回空，得到 %v", got)
	}
}

func TestCheckSpawnAllowedCode(t *testing.T) {
	err := CheckSpawnAllowed(SessionModeSingleLoop, "spawn_task")
	if err == nil {
		t.Fatal("单循环 + spawn_task 应被拒绝")
	}
	var fe *SingleLoopForbiddenError
	if !errors.As(err, &fe) || fe.Code != ErrSingleLoopSpawnForbidden {
		t.Fatalf("拒绝应带结构化码 %s，得到 %v", ErrSingleLoopSpawnForbidden, err)
	}
	if err.Error() == "" || fe.Tool != "spawn_task" {
		t.Fatalf("错误应带工具名: %v", fe)
	}
	// 非派生工具放行；非单循环模式全放行。
	if err := CheckSpawnAllowed(SessionModeSingleLoop, "Read"); err != nil {
		t.Fatalf("单循环普通工具应放行: %v", err)
	}
	if err := CheckSpawnAllowed("", "spawn_task"); err != nil {
		t.Fatalf("非单循环模式不归本守卫管: %v", err)
	}
}

func TestSingleLoopForbiddenToolNames(t *testing.T) {
	// 清单与本仓现实钉死：卡面骨架的 create_task/dispatch_task/spawn_agent 在
	// 本仓不存在，实名只有 spawn_task（差异已在 sessionmode.go 登记）。新增
	// spawn 类工具时改这里 + 评审，防止「常驻/锁面」悄悄漂移。
	got := SingleLoopForbiddenToolNames()
	if !reflect.DeepEqual(got, []string{"spawn_task"}) {
		t.Fatalf("剥离清单应为 [spawn_task]（卡面其余名字本仓不存在），得到 %v", got)
	}
	// 排序稳定：两次调用逐字节相同（Disallowed 注入与测试都依赖确定性）。
	if !reflect.DeepEqual(got, SingleLoopForbiddenToolNames()) {
		t.Fatal("清单应排序稳定")
	}
}

func TestDescribeForbiddenMentionsCode(t *testing.T) {
	msg := DescribeForbidden("spawn_task")
	if len(msg) == 0 || !strContains(msg, ErrSingleLoopSpawnForbidden) {
		t.Fatalf("审计说明应含错误码 %s: %s", ErrSingleLoopSpawnForbidden, msg)
	}
}

// strContains 与本包既有的 contains（tools_message_group_test.go）重名，换名。
func strContains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
