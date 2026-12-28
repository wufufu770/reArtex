package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// 任务 1.6：软警告进模型上下文 + 严格进展清零钩子。
//
// norma 分发器放行分支忽略 PreToolUse 的 message 参数（Tier-0），因此
// LoopGuardRunner 只落日志。这里在宿主侧（装配期装饰器，非 Tier-0）把
// LoopGuard 的第 2 次提醒追加到**工具返回值尾部**，由 harness 原样回传模型；
// 同时只在成功写入新去重事实/资产节点或实质状态变更时调用 ResetOnProgress。
// 纯备注（record_progress / record_memory / message_group）不在此集合内 ⇒ 不清零。

var loopguardProgressTools = map[string]bool{
	"record_fact":             true,
	"insert_assets":           true,
	"import_assets_from_file": true,
	"report_finding":          true,
	"add_intent":              true,
	"propose_intent":          true,
	"add_task_scope":          true,
	"add_company_scope":       true,
	"add_hint":                true,
	"add_task_hint":           true,
}

// loopguardResultWrap 是工具结果尾部注入与进展清零的宿主侧装饰器。
func loopguardResultWrap(t actool.CoreTool) actool.CoreTool {
	return &loopguardToolWrapper{CoreTool: t}
}

type loopguardToolWrapper struct{ actool.CoreTool }

func (w *loopguardToolWrapper) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	res, err := w.CoreTool.Call(ctx, in, tc)
	g := LoopGuardFromContext(ctx)
	if g == nil {
		return res, err
	}
	if err == nil && !res.IsError && loopguardProgressTools[w.Name()] {
		// 同一去重节点重复写回相同结果 ⇒ ResetOnProgress 因 key 已见而返回 false。
		h := sha256.Sum256([]byte(w.Name() + "\x00" + res.Flatten()))
		g.ResetOnProgress("progress:" + hex.EncodeToString(h[:16]))
	}
	if warn := g.TakePendingWarning(w.Name(), in); warn != "" {
		res = appendLoopguardWarning(res, warn)
	}
	return res, err
}

// appendLoopguardWarning 把提醒追加到工具返回值尾部（进入模型上下文）。
func appendLoopguardWarning(res actool.Result, warn string) actool.Result {
	tail := "\n\n" + warn
	for i := len(res.Content) - 1; i >= 0; i-- {
		if res.Content[i].Type == llm.BlockText {
			res.Content[i].Text += tail
			return res
		}
	}
	res.Content = append(res.Content, llm.TextBlock(strings.TrimSpace(tail)))
	return res
}
