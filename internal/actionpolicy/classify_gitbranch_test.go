package actionpolicy

import (
	"encoding/json"
	"reflect"
	"testing"
)

func classifyGitShell(t *testing.T, cmd string) (ActionClass, []string, error) {
	t.Helper()
	payload, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		t.Fatalf("构造 shell 载荷失败 %q: %v", cmd, err)
	}
	return ClassifyAction(ToolMeta{Name: "bash", Effect: EffectExecute}, payload)
}

// TestGitBranchShortFlagDeleteUnchanged 钉住短旗标腿行为逐字不变：-d/-D
// 及任何含 d/D 的组合短旗标 bundle 仍是删除，目标提取仍走 argvTargets(argv[3+i:])。
// 安全边界：短旗标是 git branch 真实删除的主形态，这里漏判等于真实删除绕过删除闸。
func TestGitBranchShortFlagDeleteUnchanged(t *testing.T) {
	cases := []struct {
		cmd     string
		targets []string
		why     string
	}{
		{
			cmd:     "git branch -D feat",
			targets: []string{"feat"},
			why:     "既有断言 classify_test.go 的 -D 删除形态必须逐字不变，目标仍是分支名 feat（漏判会绕过删除闸）",
		},
		{
			cmd:     "git branch -d feat",
			targets: []string{"feat"},
			why:     "-d 是 git branch 的普通删除形态，必须仍识别为删除并提取分支名 feat",
		},
		{
			cmd:     "git branch -vd feat",
			targets: []string{"feat"},
			why:     "组合短旗标 bundle 含 d 仍属删除形态，目标仍取旗标后的分支名 feat",
		},
		{
			cmd:     "git branch -dD feat",
			targets: []string{"feat"},
			why:     "多个删除短旗标组合（-dD）仍属删除形态，目标仍取旗标后的分支名 feat",
		},
	}
	for _, tc := range cases {
		cls, ts, err := classifyGitShell(t, tc.cmd)
		if err != nil {
			t.Fatalf("%q: 安全边界=%s；分类不应报错 err=%v", tc.cmd, tc.why, err)
		}
		if cls != ActionDelete {
			t.Fatalf("%q: 安全边界=%s；必须识别为 delete，got %s（漏判真实删除会绕过删除闸直执行）", tc.cmd, tc.why, cls)
		}
		if !reflect.DeepEqual(ts, tc.targets) {
			t.Fatalf("%q: 安全边界=%s；目标提取必须保持 argvTargets(argv[3+i:]) 语义 got=%v want=%v", tc.cmd, tc.why, ts, tc.targets)
		}
	}
}

// TestGitBranchLongFlagDeleteAndAbbreviations 钉住长旗标腿：--delete 及其
// 唯一前缀缩写（git 长旗标支持唯一前缀缩写，git branch 中唯一以 --d 开头的
// 长旗标就是 --delete）仍识别为删除。安全边界：这是 --delete <name> 真实删除
// 形态的全部合法写法，缩写漏判会让 --de feat 之类真实删除绕过删除闸。
func TestGitBranchLongFlagDeleteAndAbbreviations(t *testing.T) {
	names := []string{"--delete", "--d", "--de", "--del", "--dele", "--delet"}
	for _, name := range names {
		cmd := "git branch " + name + " feat"
		cls, ts, err := classifyGitShell(t, cmd)
		if err != nil {
			t.Fatalf("%q: 安全边界=%s 是 --delete 的合法形态，分类不应报错 err=%v", cmd, name, err)
		}
		if cls != ActionDelete {
			t.Fatalf("%q: 安全边界=%s 是 --delete 的合法缩写/全写，必须识别为 delete，got %s（漏判真实删除会绕过删除闸）", cmd, name, cls)
		}
		if !reflect.DeepEqual(ts, []string{"feat"}) {
			t.Fatalf("%q: 安全边界=%s 删除的目标应仍由 argvTargets(argv[3+i:]) 提取为 [feat]，got=%v", cmd, name, ts)
		}
	}

	// --delete=… 是 git branch 实际不接受的形态，但按删除处理更保守。
	cls, _, err := classifyGitShell(t, "git branch --delete=feat")
	if err != nil {
		t.Fatalf("git branch --delete=feat: 安全边界=以 --delete 开头的形态按删除处理更保守，分类不应报错 err=%v", err)
	}
	if cls != ActionDelete {
		t.Fatalf("git branch --delete=feat: 安全边界=以 --delete 开头的形态按删除处理更保守，必须识别为 delete，got %s", cls)
	}
}

// TestGitBranchNonDeleteLongFlagsNotMisclassified 钉住本卡核心收益：不删除
// 任何东西的长旗标不再因含字母 d/D 被误判为删除。安全边界：这些命令
// 本身不删除分支，误判会走 ActionGate 停在 delete_pending 并浪费人工审批。
func TestGitBranchNonDeleteLongFlagsNotMisclassified(t *testing.T) {
	cmds := []string{
		"git branch --merged",
		"git branch --no-merged",
		"git branch --edit-description",
		"git branch --sort=-committerdate",
		"git branch --list",
		"git branch --all",
		"git branch --remotes",
		"git branch --verbose",
		"git branch --show-current",
		"git branch --merged feat",
		"git branch --no-merged main",
	}
	for _, cmd := range cmds {
		cls, ts, err := classifyGitShell(t, cmd)
		if err != nil {
			t.Fatalf("%q: 安全边界=非删除长旗标不应触发分类错误 err=%v", cmd, err)
		}
		if cls == ActionDelete {
			t.Fatalf("%q: 安全边界=该长旗标不删除任何分支，不得误判为 delete（误判会触发 delete_pending 卡住 agent 并浪费人工审批），got %s", cmd, cls)
		}
		if cls != ActionExec || ts != nil {
			t.Fatalf("%q: 安全边界=非删除长旗标应回落到普通 execute 且无删除目标，got cls=%s ts=%v", cmd, cls, ts)
		}
	}
}

// TestGitBranchBoundaryAndOtherGitSubcommands 钉住边界：无旗标/仅建分支/
// 选项终止符/其它非删除子命令均不判删除，且 git 其它子命令行为不变。
// 安全边界：收窄只允许减少误判，不得把边界命令误判为删除，也不得改变
// 非 branch 子命令的既有判定面。
func TestGitBranchBoundaryAndOtherGitSubcommands(t *testing.T) {
	cases := []struct {
		cmd string
		why string
	}{
		{"git branch", "无旗标只列分支，不删除任何东西"},
		{"git branch feat", "只创建分支 feat，不是删除"},
		{"git branch --", "-- 是选项终止符，不是删除旗标"},
		{"git branch -m old new", "-m 是重命名不是删除"},
		{"git branch -c old new", "-c 是复制不是删除"},
		{"git status", "非 branch 子命令，git 识别面只处理 branch 删除"},
		{"git push origin main", "git push 不在 git branch 删除识别面，行为与收窄前一致"},
	}
	for _, tc := range cases {
		cls, ts, err := classifyGitShell(t, tc.cmd)
		if err != nil {
			t.Fatalf("%q: 安全边界=%s；分类不应报错 err=%v", tc.cmd, tc.why, err)
		}
		if cls == ActionDelete {
			t.Fatalf("%q: 安全边界=%s；不得判为 delete，got %s", tc.cmd, tc.why, cls)
		}
		if cls != ActionExec || ts != nil {
			t.Fatalf("%q: 安全边界=%s；应回落 execute 且无删除目标，got cls=%s ts=%v", tc.cmd, tc.why, cls, ts)
		}
	}
}
