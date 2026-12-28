package harness

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// Task 1.2: harness passes the run's task identity into ToolContext so the spill
// hook can attribute persisted output, and capOutput bounds every tool by the
// unified 8KB / 200-line rule at the single choke point.
func TestExecOnePassesTaskIDAndCapsArtifact(t *testing.T) {
	var hookTaskID int64
	var hookBytes int
	tool.SetSpillHook(func(taskID int64, data []byte) (string, error) {
		hookTaskID = taskID
		hookBytes = len(data)
		return "blob:0000000000000000000000000000000000000000000000000000000000000001:1", nil
	})
	defer tool.SetSpillHook(nil)

	var gotTaskID int64
	var lines []string
	for i := 1; i <= 220; i++ {
		lines = append(lines, "line")
	}
	big := strings.Join(lines, "\n")
	ct := tool.Build(tool.Spec{
		Name:   "BigOut",
		Schema: map[string]any{"type": "object"},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Decision{Behavior: permission.Allow}
		},
		Run: func(_ context.Context, _ json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
			gotTaskID = tc.TaskID
			return tool.Text(big), nil
		},
	})
	l := &loop{ctx: context.Background(), in: QueryInput{
		Tools:          tool.NewRegistry(ct),
		PermissionMode: permission.ModeBypass,
		TaskID:         42,
	}}
	res, _ := l.execOne(llm.ContentBlock{
		Type: llm.BlockToolUse, ID: "toolu_art", Name: ct.Name(), Input: json.RawMessage(`{}`),
	}, nil)
	if gotTaskID != 42 {
		t.Fatalf("TaskID not passed into ToolContext: got %d, want 42", gotTaskID)
	}
	if hookTaskID != 42 || hookBytes != len(big) {
		t.Fatalf("SpillHook got taskID=%d bytes=%d, want 42/%d", hookTaskID, hookBytes, len(big))
	}
	out := res.Content[0].Text
	if len(out) >= len(big) || !strings.Contains(out, "<persisted-output>") ||
		!strings.Contains(out, "total_lines=220") || !strings.Contains(out, "blob_ref=blob:") {
		t.Fatalf("capOutput did not offload 220-line output: len=%d out=%q", len(out), out)
	}
}
