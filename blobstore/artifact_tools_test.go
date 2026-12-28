package blobstore

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

func callTool(t *testing.T, tool actool.CoreTool, taskID int64, args map[string]any) actool.Result {
	t.Helper()
	in, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	res, err := tool.Call(context.Background(), in, &actool.ToolContext{TaskID: taskID})
	if err != nil {
		t.Fatalf("tool.Call: %v", err)
	}
	return res
}

// Task 1.2: read_artifact_slice / search_artifact are CoreTools on top of
// ReadSlice/Search, forced to the current task's ownership.
func TestArtifactToolsReadSliceAndSearch(t *testing.T) {
	s, _, taskA, _ := testStore(t, 1<<20)
	var b strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&b, "line-%03d %s\n", i, map[bool]string{true: "NEEDLE", false: "plain"}[i == 25])
	}
	ref, err := s.Put(taskA, []byte(b.String()))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	blobRef := FormatRef(ref)

	slice := NewReadArtifactSliceTool(s)
	if slice.Name() != ReadArtifactSliceName {
		t.Fatalf("unexpected tool name %q", slice.Name())
	}
	out := callTool(t, slice, taskA, map[string]any{"blob_ref": blobRef, "start_line": 24, "end_line": 26})
	if out.IsError || !strings.Contains(out.Flatten(), "line-025 NEEDLE") || strings.Contains(out.Flatten(), "line-001") {
		t.Fatalf("slice wrong: err=%v out=%q", out.IsError, out.Flatten())
	}

	search := NewSearchArtifactTool(s)
	if search.Name() != SearchArtifactName {
		t.Fatalf("unexpected tool name %q", search.Name())
	}
	hits := callTool(t, search, taskA, map[string]any{"blob_ref": blobRef, "pattern": "NEEDLE", "context_lines": 1})
	if hits.IsError || !strings.Contains(hits.Flatten(), "25") || !strings.Contains(hits.Flatten(), "line-024") {
		t.Fatalf("search wrong: err=%v out=%q", hits.IsError, hits.Flatten())
	}
}

// Task 1.2: cross-task readback and explicit task_id mismatch are refused
// without leaking content; raw filesystem paths are never accepted.
func TestArtifactToolsCrossTaskAndRawPathRefused(t *testing.T) {
	s, _, taskA, taskB := testStore(t, 1<<20)
	body := "public\nTOP_SECRET_TOKEN=do-not-leak\n"
	ref, err := s.Put(taskA, []byte(body))
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	blobRef := FormatRef(ref)
	slice := NewReadArtifactSliceTool(s)
	search := NewSearchArtifactTool(s)

	for _, tc := range []struct {
		name   string
		tool   actool.CoreTool
		taskID int64
		args   map[string]any
	}{
		{"slice cross task", slice, taskB, map[string]any{"blob_ref": blobRef, "start_line": 1, "end_line": 2}},
		{"search cross task", search, taskB, map[string]any{"blob_ref": blobRef, "pattern": "TOP_SECRET"}},
		{"slice mismatched task_id", slice, taskA, map[string]any{"blob_ref": blobRef, "task_id": taskB, "start_line": 1, "end_line": 2}},
		{"slice no task identity", slice, 0, map[string]any{"blob_ref": blobRef, "start_line": 1, "end_line": 2}},
		{"slice raw path", slice, taskA, map[string]any{"blob_ref": blobFilePath(s.Root, ref.Hash), "start_line": 1, "end_line": 2}},
	} {
		res := callTool(t, tc.tool, tc.taskID, tc.args)
		if !res.IsError {
			t.Fatalf("%s should be refused", tc.name)
		}
		if strings.Contains(res.Flatten(), "TOP_SECRET_TOKEN") {
			t.Fatalf("%s leaked content: %q", tc.name, res.Flatten())
		}
	}
}
