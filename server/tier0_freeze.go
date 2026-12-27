package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/config"
	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/artex/pathguard"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// Tier-0 全局钩子冻结清单：只登记、不迁移进 RuntimeDeps。
//
// 这些钩子是进程级安全不变量（SoD 链、执行上下文读法、删除闸、平台秘密路径），
// 由多条调用路径共享且以 fail-closed 为底线，不能像普通运行时依赖那样按 Server
// 实例注入或回退。把它们集中登记在这里，是为了让「哪些全局钩子被冻结、
// 各自装在哪、启动期如何验证」只有一份真相源；checkTier0HooksInstalled 则把
// 清单里的必需项变成启动期硬门槛，杜绝「链没装上却照常服务」的假安全感。
type tier0FrozenHook struct {
	name      string // 全局钩子/槽位名
	installed string // 装配点
	whyFrozen string // 不迁移进 RuntimeDeps 的理由
	checkMode string // "required" / "conditional"
	probe     func() bool
}

const (
	tier0CheckRequired    = "required"    // 所有启动形态均必需
	tier0CheckConditional = "conditional" // 存在 config.json 时必需；无配置文件时不适用
)

// tier0FrozenHooks 是 Tier-0 全局钩子的冻结登记（顺序即自检顺序）。
var tier0FrozenHooks = []tier0FrozenHook{
	{
		name:      "sod.SetContextReader",
		installed: "server.New → sod.SetContextReader(s.sodContextReader())",
		whyFrozen: "链与执行器必须共享同一份运行上下文读法；读法缺失会让受管判定恒为不受管",
		checkMode: tier0CheckRequired,
		probe:     tier0ContextReaderInstalled,
	},
	{
		name:      "sodChainSlot",
		installed: "server.New → s.installSoDChain() → RegisterSoDChain()",
		whyFrozen: "进程级单例链，一次性凭证表只此一张；重复/分实例安装会让已批准动作全被拒",
		checkMode: tier0CheckRequired,
		probe:     SoDChainInstalled,
	},
	{
		name:      "WrapHookRunner",
		installed: "server.New → chatAgent.SetHookWrapper / engine.Guard / task_llm",
		whyFrozen: "SoD 链通过它挂到全部受管路径的 PreToolUse hook 上；未包装即无链运行",
		checkMode: tier0CheckRequired,
		probe:     tier0WrapHookRunnerInstalled,
	},
	{
		name:      "agent.InstallActionGate",
		installed: "server.New → wireAgentAugment()",
		whyFrozen: "删除动作的 Stage-1 宿主拦截与一次性回放核销，进程级唯一闸",
		checkMode: tier0CheckRequired,
		probe:     agent.ActionGateInstalled,
	},
	{
		name:      "pathguard.SetSecretConfigPath",
		installed: "cmd/artex.main + server.New → installTier0SecretConfigPath()（仅 config.json 存在时登记）",
		whyFrozen: "控制面秘密清单的启动期只读快照；部署形态决定是否有 config.json 可登记",
		checkMode: tier0CheckConditional,
		probe:     tier0SecretConfigPathInstalled,
	},
}

// tier0WitnessHookRunner 是自检用的空实现：只用来判断 WrapHookRunner 是否真的
// 给宿主 runner 套上了链（返回值与入参是否相同），不会有任何方法被调用。
type tier0WitnessHookRunner struct{}

func (tier0WitnessHookRunner) PreToolUse(context.Context, string, []byte) (bool, string, []byte) {
	return false, "", nil
}

func (tier0WitnessHookRunner) PostToolUse(context.Context, string, []byte, []byte, bool) {}

func (tier0WitnessHookRunner) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}

// 编译期断言：避免 witness 因 harness.HookRunner 签名漂移而失去探针意义。
var _ harness.HookRunner = tier0WitnessHookRunner{}

// tier0ContextReaderInstalled 用「见证上下文」验证 sod.SetContextReader 是否真的
// 绑定到了宿主读法：若未绑定，internal/sod 会退回内置 ctx 键，见证 ctx 没有该键 ⇒
// ManagedScopeOf 返回 false；绑定成功则能读出见证任务号与 agent key。
func tier0ContextReaderInstalled() bool {
	witness := agent.WithAgentKey(
		agent.WithRunInfo(context.Background(), agent.RunInfo{TaskID: 1}),
		"tier0-freeze-witness",
	)
	rc, ok := sod.ManagedScopeOf(witness)
	return ok && rc.TaskID == 1 && rc.AgentKey == "tier0-freeze-witness"
}

// tier0WrapHookRunnerInstalled 验证链已真的挂到 hook runner 外层：未装链时
// WrapHookRunner 原样返回 inner（server/sod_chain.go）。
func tier0WrapHookRunnerInstalled() bool {
	var inner harness.HookRunner = tier0WitnessHookRunner{}
	return WrapHookRunner(inner) != inner
}

// installTier0SecretConfigPath 按 cmd/artex/main.go 完全相同的口径幂等登记
// config.json 的绝对路径进 pathguard（仅文件存在时）。Tier-0 只登记不迁移——
// 这里不把它塞进 RuntimeDeps，只为保证不经 main -boot 的 Server 构造路径
// （嵌入式 / 测试）同样满足冻结自检，避免出现「同进程里有的 Server 装了、
// 有的没装」的漂移。
func installTier0SecretConfigPath() {
	cfg, err := config.PathErr()
	if err != nil {
		// server.New 不能改签名，沿用它在 checkTier0HooksInstalled 失败时的
		// fail-closed 口径：路径算不清 ⇒ 秘密清单无法登记 ⇒ 拒绝启动。
		log.Fatalf("[tier0] 确定配置文件路径失败，拒绝启动: %v", err)
	}
	if abs, err := filepath.Abs(cfg); err == nil {
		cfg = abs
	}
	if _, err := os.Stat(cfg); err == nil {
		pathguard.SetSecretConfigPath(cfg)
	}
}

// tier0SecretConfigPathInstalled 按条件验证 pathguard.SetSecretConfigPath：
// 有 config.json 时它必须已登记进 pathguard；没有配置文件则按 cmd/artex 的口径
// 无需登记（不存在无秘密可守）。pathguard 没有导出读面，这里以只读路径探针
// （不读文件内容）观察它是否会拒绝本实例的配置文件路径。
func tier0SecretConfigPathInstalled() bool {
	cfg, err := config.PathErr()
	if err != nil {
		return false // 路径算不清 ⇒ 无法证明秘密路径已登记，fail-closed
	}
	if abs, err := filepath.Abs(cfg); err == nil {
		cfg = abs
	}
	if _, err := os.Stat(cfg); err != nil {
		return true // 无配置文件 ⇒ 条件不适用
	}
	candidates := []string{cfg}
	if real, err := filepath.EvalSymlinks(cfg); err == nil && real != cfg {
		candidates = append(candidates, real)
	}
	for _, p := range candidates {
		input, err := json.Marshal(map[string]string{"file_path": p})
		if err != nil {
			continue
		}
		if err := pathguard.Check("Read", input, ""); err != nil &&
			strings.Contains(err.Error(), "ARTEX 平台自身的配置文件") {
			return true
		}
	}
	return false
}

// checkTier0HooksInstalled 启动自检：逐项核验冻结清单里的必需 Tier-0 钩子，
// 任一项缺失即返回明确错误（fail-closed）——宁可启动失败，也不产生「无链/无闸
// 运行」的假安全感。server.New 在装配末尾调用它，失败 log.Fatalf。
func checkTier0HooksInstalled() error {
	var missing []string
	for _, h := range tier0FrozenHooks {
		if h.probe == nil || h.probe() {
			continue
		}
		missing = append(missing, fmt.Sprintf("%s（%s；装配点：%s）", h.name, h.whyFrozen, h.installed))
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("Tier-0 全局钩子自检失败，拒绝在无链/无闸状态下启动：%s", strings.Join(missing, "；"))
}
