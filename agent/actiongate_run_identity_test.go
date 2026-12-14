package agent

// AUTO-59（A59-2）接线侧验收：checkActionGateWithWorkDir 的运行面身份投影。
// 钉住四条承诺：
//   - **T13 投影**：AgentKey / IntentID 取自 ctx（运行上下文），WorkingDir 取自
//     **执行期形参**；入参 JSON 里的同名字段是死字段（防伪造）；
//   - **旧入口 fail-closed**：checkActionGate（workingDir=""）建不出单 ⇒ 拒绝，
//     方向是删不了（不兜底填 cwd / "/" / 任务目录）；
//   - **T14 回放等价性**：同身份建单 → 回放 = 放行；换目录 / 换意图 / 换 lane ⇒
//     拒绝（凭证无效）；
//   - **两条腿同源**：建单落行的三面与回放绑定的三面逐字相等。
//
// 台账用纯测试替身 runIDStore（按 db 侧契约建模：三面齐全才落行、逐面精确相等才
// 命中），全用例**不触库、不发任何 LLM 请求**；真实台账的失配语义由 db/server
// 包用例覆盖。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	ap "github.com/Autumn-27/artex/internal/actionpolicy"
)

// runIDStore 是删除审批台账的测试替身：只建模与本卡相关的两条语义。
//   - CreatePending：三面任一「实质为空」即**拒建单且不落行**（与 db.CreateDeleteApproval
//     的 fail-closed 校验同形，含 TrimSpace 判空与 intent_id>0）；
//   - ConsumeApproval：三面与旧五面逐项精确相等才命中，命中即一次性销毁。
//
// 刻意不返回「看起来成功」的 ok：台账侧才是身份失配的拒绝点，替身必须同样拒绝，
// 否则用例会把生产上的 fail-closed 变成假绿。
type runIDStore struct {
	mu           sync.Mutex
	approveID    string
	created      map[string]ap.ApprovalBinding // 已落行的台账（键=审批 id）
	createCalls  int
	consumeCalls int
	lastEnv      ap.ActionEnvelope
	lastBind     ap.ApprovalBinding
	rejectReason string // 最近一次被拒建单的原因（空=没被拒）
}

func newRunIDStore() *runIDStore {
	return &runIDStore{approveID: "ap-run-id-1", created: map[string]ap.ApprovalBinding{}}
}

func (s *runIDStore) CreatePending(_ context.Context, a ap.ActionEnvelope, targets []string, digest string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.createCalls++
	s.lastEnv = a
	if strings.TrimSpace(a.AgentKey) == "" {
		s.rejectReason = "需要 agent_key"
		return "", errors.New("delete approval 需要 agent_key（建单侧运行面身份：哪条 lane）")
	}
	if a.IntentID <= 0 {
		s.rejectReason = "需要 intent_id > 0"
		return "", errors.New("delete approval 需要 intent_id > 0（建单侧运行面身份：哪个意图）")
	}
	if strings.TrimSpace(a.WorkingDir) == "" {
		s.rejectReason = "需要 working_dir"
		return "", errors.New("delete approval 需要 working_dir（建单侧运行面身份：哪个工作目录）")
	}
	s.rejectReason = ""
	s.created[s.approveID] = ap.ApprovalBinding{
		TaskID:     a.TaskID,
		SessionID:  a.SessionID,
		ToolName:   a.ToolName,
		TargetRefs: append([]string(nil), targets...),
		Digest:     digest,
		AgentKey:   a.AgentKey,
		IntentID:   a.IntentID,
		WorkingDir: a.WorkingDir,
	}
	return s.approveID, nil
}

func (s *runIDStore) ConsumeApproval(_ context.Context, approvalID string, bind ap.ApprovalBinding) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.consumeCalls++
	s.lastBind = bind
	row, ok := s.created[approvalID]
	if !ok {
		return false, nil // 不存在 / 已核销：凭证无效
	}
	if row.AgentKey != bind.AgentKey || row.IntentID != bind.IntentID || row.WorkingDir != bind.WorkingDir {
		return false, nil // 运行面身份失配 ⇒ 0 行
	}
	if row.TaskID != bind.TaskID || row.SessionID != bind.SessionID ||
		row.ToolName != bind.ToolName || row.Digest != bind.Digest {
		return false, nil
	}
	if strings.Join(row.TargetRefs, "\x00") != strings.Join(bind.TargetRefs, "\x00") {
		return false, nil
	}
	delete(s.created, approvalID) // 一次性：核销即销毁
	return true, nil
}

// runIdentityCtx 造「本次运行面」的 ctx：lane 与意图各打一条（与生产 lane 同款）。
func runIdentityCtx(agentKey string, intentID int64) context.Context {
	return WithRunInfo(WithAgentKey(context.Background(), agentKey), RunInfo{TaskID: 42, IntentID: intentID})
}

// TestCheckActionGateWithWorkDirProjectsRunIdentity 钉 T13：三面取值来源固定为
// 「ctx 的 lane + ctx 的意图 + 形参的目录」，入参 JSON 自报身份一律无效。
func TestCheckActionGateWithWorkDirProjectsRunIdentity(t *testing.T) {
	store := newRunIDStore()
	installGateForTest(t, store, 42) // 既有夹具：装闸 + 注册 delete_file 元数据 + 复位清理

	ctx := runIdentityCtx("worker", 7)
	// 入参里塞满同名伪造字段：身份只能由宿主送进来，调用方自报一律无效。
	input := json.RawMessage(`{"path":"/work/intent-7/out.bin","agent_key":"planner","intent_id":99,"working_dir":"/etc"}`)
	reason := checkActionGateWithWorkDir(ctx, "delete_file", input, "/work/intent-7")
	if reason == "" {
		t.Fatal("删除必须被 Stage-1 拦为待审批（不得放行）")
	}
	if !strings.Contains(reason, "等待用户确认") || !strings.Contains(reason, "ap-run-id-1") {
		t.Fatalf("待审批消息应含等待语义与审批 id: %q", reason)
	}
	if store.createCalls != 1 {
		t.Fatalf("应恰建一张审批: %d", store.createCalls)
	}
	env := store.lastEnv
	if env.AgentKey != "worker" || env.IntentID != 7 || env.WorkingDir != "/work/intent-7" {
		t.Fatalf("封套三面应取自 ctx + 形参: agent=%q intent=%d dir=%q",
			env.AgentKey, env.IntentID, env.WorkingDir)
	}
	// 任务/会话仍由 TaskOf 提供（本卡未动）。
	if env.TaskID != 42 || env.SessionID != "sess-gate-1" {
		t.Fatalf("任务/会话口径不得变: task=%d session=%q", env.TaskID, env.SessionID)
	}
	// 落行身份与封套逐字一致（适配器透传没有二次加工）。
	row, ok := store.created["ap-run-id-1"]
	if !ok {
		t.Fatalf("应已落行: %v", store.rejectReason)
	}
	if row.AgentKey != "worker" || row.IntentID != 7 || row.WorkingDir != "/work/intent-7" {
		t.Fatalf("台账落行的三面应与封套一致: agent=%q intent=%d dir=%q",
			row.AgentKey, row.IntentID, row.WorkingDir)
	}
	// 防御性：任务目录 / 伪造目录都没有被采信。
	if row.WorkingDir == "/etc" || row.WorkingDir == "/work" {
		t.Fatalf("工作目录必须是执行期形参，不得是入参或任务目录: %q", row.WorkingDir)
	}
}

// TestCheckActionGateOldEntryFailsClosed 钉「旧入口 fail-closed」：checkActionGate
// 传空工作目录 ⇒ 台账侧拒建单（不落行）⇒ 接线层 fail-closed 拒绝。方向是删不了。
func TestCheckActionGateOldEntryFailsClosed(t *testing.T) {
	store := newRunIDStore()
	installGateForTest(t, store, 42)

	ctx := runIdentityCtx("worker", 7)
	reason := checkActionGate(ctx, "delete_file", json.RawMessage(`{"path":"/work/intent-7/out.bin"}`))
	if reason == "" {
		t.Fatal("旧入口（working_dir 空）必须拒绝：建不出单就绝不能放行")
	}
	if !strings.Contains(reason, "fail-closed") {
		t.Fatalf("旧入口应按闸核故障 fail-closed 拒绝: %q", reason)
	}
	if !strings.Contains(reason, "working_dir") {
		t.Fatalf("拒绝应指出缺 working_dir（根因可见）: %q", reason)
	}
	if len(store.created) != 0 {
		t.Fatalf("旧入口不得落行: %v", store.created)
	}
	if store.lastEnv.WorkingDir != "" {
		t.Fatalf("工作目录不得被兜底填上: %q", store.lastEnv.WorkingDir)
	}
	// lane 与意图照常投影（只有目录缺）——证明拒绝来自目录，而不是身份整体没接。
	if store.lastEnv.AgentKey != "worker" || store.lastEnv.IntentID != 7 {
		t.Fatalf("lane/意图应正常投影: agent=%q intent=%d", store.lastEnv.AgentKey, store.lastEnv.IntentID)
	}
	if store.consumeCalls != 0 {
		t.Fatalf("建单被拒时不得尝试核销: %d", store.consumeCalls)
	}
}

// TestCheckActionGateIntentZeroFailsClosed 钉「planner / mainagent / chat 无意图 ⇒
// 建不出删除审批单」（A59-1 已认账的可用性收窄，方向是删不了）——本卡不为这些
// lane 设计替代身份，也不拿任务级身份顶替意图级身份。
func TestCheckActionGateIntentZeroFailsClosed(t *testing.T) {
	store := newRunIDStore()
	installGateForTest(t, store, 42)

	// lane 有、意图为 0：形参目录给了完整值，仍必须拒建单。
	ctx := WithAgentKey(context.Background(), "planner") // 无 RunInfo ⇒ IntentID=0
	reason := checkActionGateWithWorkDir(ctx, "delete_file",
		json.RawMessage(`{"path":"/work/out.bin"}`), "/work")
	if reason == "" {
		t.Fatal("意图为 0 必须拒绝（不得用任务级身份顶替）")
	}
	if !strings.Contains(reason, "fail-closed") || !strings.Contains(reason, "intent_id") {
		t.Fatalf("拒绝应指出缺 intent_id: %q", reason)
	}
	if len(store.created) != 0 {
		t.Fatalf("意图为 0 不得落行: %v", store.created)
	}
	if store.lastEnv.IntentID != 0 {
		t.Fatalf("意图不得被兜底: %d", store.lastEnv.IntentID)
	}
}

// TestCheckActionGateReplayRunIdentityEquivalence 钉 T14：回放的运行面必须与建单
// 时**同一批三面**。同身份 ⇒ 放行；换目录 / 换意图 / 换 lane ⇒ 拒绝。
// （用测试替身驱动闸核回放，不造 invoker。）
func TestCheckActionGateReplayRunIdentityEquivalence(t *testing.T) {
	const (
		intentDir = "/work/intent-7"
		taskDir   = "/work" // 任务级目录：不得顶替意图级工作目录
	)
	delInput := json.RawMessage(`{"path":"/work/intent-7/out.bin"}`)

	cases := []struct {
		name       string
		agentKey   string
		intentID   int64
		workingDir string
		wantAllow  bool
	}{
		{name: "同身份回放应放行", agentKey: "worker", intentID: 7, workingDir: intentDir, wantAllow: true},
		{name: "换工作目录（任务目录）应拒绝", agentKey: "worker", intentID: 7, workingDir: taskDir},
		{name: "换意图应拒绝", agentKey: "worker", intentID: 8, workingDir: intentDir},
		{name: "换 lane 应拒绝", agentKey: "planner", intentID: 7, workingDir: intentDir},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			store := newRunIDStore()
			installGateForTest(t, store, 42)

			// 建单：worker / intent 7 / intentDir。
			createCtx := runIdentityCtx("worker", 7)
			if r := checkActionGateWithWorkDir(createCtx, "delete_file", delInput, intentDir); !strings.Contains(r, "等待用户确认") {
				t.Fatalf("建单应转待审批: %q", r)
			}
			if _, ok := store.created["ap-run-id-1"]; !ok {
				t.Fatalf("建单应落行: %v", store.rejectReason)
			}

			// 回放：按用例给的运行面注入一次性凭证。
			replayCtx := runIdentityCtx(c.agentKey, c.intentID)
			replayCtx, ok := BeginActionGateReplay(replayCtx, "ap-run-id-1")
			if !ok {
				t.Fatal("注入回放凭证失败")
			}
			reason := checkActionGateWithWorkDir(replayCtx, "delete_file", delInput, c.workingDir)

			if c.wantAllow {
				if reason != "" {
					t.Fatalf("同身份回放应放行: %q", reason)
				}
				// 两条腿同源：核销绑定的三面 == 建单时的三面。
				bind := store.lastBind
				if bind.AgentKey != "worker" || bind.IntentID != 7 || bind.WorkingDir != intentDir {
					t.Fatalf("回放绑定应与建单同源: agent=%q intent=%d dir=%q",
						bind.AgentKey, bind.IntentID, bind.WorkingDir)
				}
				if store.consumeCalls != 1 {
					t.Fatalf("应恰核销一次: %d", store.consumeCalls)
				}
				return
			}

			if reason == "" {
				t.Fatal("运行面不符必须拒绝（凭证不得跨目录/跨意图/跨 lane 借用）")
			}
			if !strings.Contains(reason, "凭证无效") {
				t.Fatalf("应按台账核销不命中拒绝: %q", reason)
			}
			// 绑定的确是本次运行面的值（不是被兜底回去的建单值）。
			bind := store.lastBind
			if bind.AgentKey != c.agentKey || bind.IntentID != c.intentID || bind.WorkingDir != c.workingDir {
				t.Fatalf("绑定应如实投影本次运行面: agent=%q intent=%d dir=%q",
					bind.AgentKey, bind.IntentID, bind.WorkingDir)
			}
			// 失配不得先把台账行销毁（0 行 ⇒ 一次性的销毁语义不触发）。
			if _, still := store.created["ap-run-id-1"]; !still {
				t.Fatal("身份失配不得核销台账行")
			}
		})
	}
}
