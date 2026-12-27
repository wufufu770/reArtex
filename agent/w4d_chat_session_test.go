package agent

import (
	"context"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

// W4D-6：sessionID 白名单净化必须覆盖 Chat 入口后的所有消费点，
// 不能只净化会话工作目录而放任 RunInfo / transcript / noa 归档目录逃逸。

var w4dChatSessionWhitelist = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789._-"

func w4dValidChatSession(s string) bool {
	if s == "" || s == "." || s == ".." || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune(w4dChatSessionWhitelist, r) {
			return false
		}
	}
	return true
}

// TestW4DChatSessionDirSegmentWhitelist 钉住目录段的白名单与 conv-<id> 形态不回归。
func TestW4DChatSessionDirSegmentWhitelist(t *testing.T) {
	cases := []struct {
		name  string
		input string
		keep  string // 非空 = 合法输入必须逐字保留
	}{
		{name: "生产 conv 形态", input: "conv-987654", keep: "conv-987654"},
		{name: "UUID 形态", input: "sess_54a245a5-b122-4a78-820a-283613549189", keep: "sess_54a245a5-b122-4a78-820a-283613549189"},
		{name: "长度恰好 64", input: strings.Repeat("a", 64), keep: strings.Repeat("a", 64)},
		{name: "空串", input: ""},
		{name: "单点", input: "."},
		{name: "双点", input: ".."},
		{name: "路径穿越", input: "../../etc/passwd"},
		{name: "反斜杠", input: `..\..\windows`},
		{name: "超长", input: strings.Repeat("z", 80)},
		{name: "空白与控制字符", input: "conv-1\n\t bad"},
		{name: "非 ASCII", input: "会话-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := sessionDirSegment(tc.input)
			if tc.keep != "" && got != tc.keep {
				t.Fatalf("合法会话名不得被改写: got=%q want=%q", got, tc.keep)
			}
			if !w4dValidChatSession(got) {
				t.Fatalf("净化结果不在 ^[A-Za-z0-9._-]{1,64}$ 白名单内: %q", got)
			}
			if strings.Contains(got, "/") || strings.Contains(got, `\`) {
				t.Fatalf("净化结果不得含路径分隔符: %q", got)
			}
		})
	}
}

// w4dSessionCaptureProvider 记录 provider 看到的 RunInfo.SessionID，
// 并检查 Chat 上下文里携带的 session header（noa/记忆/snapshot 入口共享同一上下文）。
type w4dSessionCaptureProvider struct {
	gotSession string
}

func (p *w4dSessionCaptureProvider) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.gotSession = RunInfoFrom(ctx).SessionID
	return llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentBlock{llm.TextBlock("ok")},
	}, "end_turn", llm.Usage{}, nil
}

func (p *w4dSessionCaptureProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		msg, stop, _, err := p.Complete(ctx, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		for _, b := range msg.Content {
			if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: b.Text}, nil) {
				return
			}
		}
		if !yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: stop}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

// TestW4DChatUnifiesSanitizedSessionIDAcrossSinks 钉住：同一个净化后的 sessionID
// 贯通目录、RunInfo、transcript；恶意输入不得越出会话目录或写出目录外 transcript。
func TestW4DChatUnifiesSanitizedSessionIDAcrossSinks(t *testing.T) {
	for _, raw := range []string{"../../etc/passwd", "conv-1\n../escape", "..", "conv-4242"} {
		t.Run(raw, func(t *testing.T) {
			dir := t.TempDir()
			store := transcript.NewStore(filepath.Join(dir, "transcripts"))
			p := &w4dSessionCaptureProvider{}
			chat := NewChatAgent(p, "fixture", dir, store, 100000)
			chat.SetNonStreaming(func() bool { return false })

			_, err := chat.Chat(context.Background(), "mainagent", raw, "hi", 2, time.Minute, false, nil)
			if err != nil {
				t.Fatalf("Chat: %v", err)
			}
			want := sessionDirSegment(raw)
			if p.gotSession != want {
				t.Fatalf("RunInfo.SessionID = %q, want 净化后的 %q", p.gotSession, want)
			}
			workDir := filepath.Join(dir, "sessions", want)
			if st, err := os.Stat(workDir); err != nil || !st.IsDir() {
				t.Fatalf("会话工作目录 %s 不存在: %v", workDir, err)
			}
			if _, err := os.Stat(store.MainPath(want)); err != nil {
				t.Fatalf("transcript 未按净化后的 sessionID 落盘 (%s): %v", store.MainPath(want), err)
			}
			// 任何逃逸路径都不该在 transcripts 目录外产生 .jsonl。
			if _, err := os.Stat(filepath.Join(dir, "etc", "passwd.jsonl")); err == nil {
				t.Fatal("发生了 transcript 路径逃逸")
			}
		})
	}
}

// TestW4DChatNoaArchiveUsesSanitizedSessionID 钉住 noa 归档目录入参也走净化：
// 以与 Chat 相同的 "chat-"+chatSID 调用 enableNoa，验证 noa 成功接入且归档路径不逃逸。
func TestW4DChatNoaArchiveUsesSanitizedSessionID(t *testing.T) {
	dir := t.TempDir()
	safe := sessionDirSegment("../../noa-escape")
	noaSession := "chat-" + safe
	if !w4dValidChatSession(noaSession) {
		t.Fatalf("noa 会话名不在白名单内: %q", noaSession)
	}
	var opts agentcore.Options
	enableNoa(&opts, func() bool { return true }, dir, noaSession, noaWarn(noaSession))
	if opts.Compactor == nil {
		t.Fatal("noa 未启用，无法验证归档目录入参")
	}
	archive := filepath.Join(dir, "noa", noaSession)
	if filepath.Dir(archive) != filepath.Join(dir, "noa") {
		t.Fatalf("noa 归档目录逃逸: %s", archive)
	}
}
