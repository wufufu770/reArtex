package agent

import (
	"context"
	"iter"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
)

// identityProvider is a no-op backend: the bound provider wrapped around it is
// what publishes checkpoints, so the reply content does not matter here.
type identityProvider struct{}

func (identityProvider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func (identityProvider) Complete(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("ok")}}, "end_turn", llm.Usage{}, nil
}

// attachWithCapture attaches side capture and drives one model call so the
// publisher sees the checkpoint parent that was actually mounted.
func attachWithCapture(t *testing.T, ctx context.Context) (context.Context, *agentcore.Options, []sidequestion.Snapshot) {
	t.Helper()
	var mu sync.Mutex
	var snaps []sidequestion.Snapshot
	ctx = sidequestion.WithPublisher(ctx, func(s sidequestion.Snapshot) {
		mu.Lock()
		snaps = append(snaps, s)
		mu.Unlock()
	})
	opts := &agentcore.Options{Provider: sidequestion.Bind(identityProvider{}, sidequestion.Model{Model: "identity-fixture"})}
	ctx = attachSideCapture(ctx, opts)
	if opts.Deps.CallModelSync != nil {
		if _, _, _, err := opts.Deps.CallModelSync(ctx, llm.CompletionRequest{Messages: []llm.Message{llm.UserText("checkpoint")}}); err != nil {
			t.Fatal(err)
		}
	}
	return ctx, opts, snaps
}

// 会话优先：混合身份（群聊成员同时带 conversation 与 task）归一化成会话单臂，
// 而 RunInfo 本身原样保留给本次运行的其余部分。
func TestAttachSideCaptureConversationWinsAndKeepsRunInfo(t *testing.T) {
	ri := RunInfo{SessionID: "conv-12", TaskID: 3, ExplorationID: 4, IntentID: 5}
	ctx, opts, snaps := attachWithCapture(t, WithRunInfo(t.Context(), ri))
	if opts.Deps.CallModelSync == nil {
		t.Fatal("混合身份应挂载旁路捕获")
	}
	if got := RunInfoFrom(ctx); got != ri {
		t.Fatalf("RunInfo 被改写: %+v", got)
	}
	if len(snaps) == 0 {
		t.Fatal("没有发布 checkpoint")
	}
	for _, s := range snaps {
		if s.Parent != (sidequestion.Parent{ConversationID: 12}) {
			t.Fatalf("父身份不是会话单臂: %+v", s.Parent)
		}
	}
}

// 没有会话身份时必须同时有 task 与 exploration 才挂载。
func TestAttachSideCaptureWithoutSessionRequiresTaskAndExploration(t *testing.T) {
	for _, ri := range []RunInfo{{TaskID: 7}, {TaskID: 7, ExplorationID: 8}} {
		_, opts, snaps := attachWithCapture(t, WithRunInfo(t.Context(), ri))
		mounted := opts.Deps.CallModelSync != nil
		if ri.ExplorationID == 0 {
			if mounted || len(snaps) != 0 {
				t.Fatalf("只有 TaskID 不该挂载: %+v", ri)
			}
			continue
		}
		if !mounted || len(snaps) == 0 {
			t.Fatalf("task+exp 应挂载: %+v", ri)
		}
		for _, s := range snaps {
			if s.Parent != (sidequestion.Parent{TaskID: 7, ExplorationID: 8}) {
				t.Fatalf("任务单臂不对: %+v", s.Parent)
			}
		}
	}
}

// conv-0 / conv--5 / conv-x 都不是会话身份：不得产生 0 或负的 conversation id；
// 任务身份仍然可用，两者都没有时不挂载。
func TestAttachSideCaptureIgnoresNonPositiveConversationIDs(t *testing.T) {
	for _, session := range []string{"conv-0", "conv--5", "conv-x"} {
		t.Run(session, func(t *testing.T) {
			_, _, snaps := attachWithCapture(t, WithRunInfo(t.Context(), RunInfo{SessionID: session, TaskID: 8, ExplorationID: 9}))
			if len(snaps) == 0 {
				t.Fatal("任务身份应仍然挂载")
			}
			for _, s := range snaps {
				if s.Parent.ConversationID != 0 {
					t.Fatalf("%s 产生了会话 id: %+v", session, s.Parent)
				}
				if s.Parent != (sidequestion.Parent{TaskID: 8, ExplorationID: 9}) {
					t.Fatalf("任务单臂不对: %+v", s.Parent)
				}
			}
			_, opts, snaps := attachWithCapture(t, WithRunInfo(t.Context(), RunInfo{SessionID: session}))
			if opts.Deps.CallModelSync != nil || len(snaps) != 0 {
				t.Fatalf("%s 单独不该挂载", session)
			}
		})
	}
}
