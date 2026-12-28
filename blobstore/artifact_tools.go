package blobstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

const (
	// ReadArtifactSliceName / SearchArtifactName are the deferred readback tool
	// names advertised in the stable system-prompt block (task 1.2).
	ReadArtifactSliceName = "read_artifact_slice"
	SearchArtifactName    = "search_artifact"
	// maxSliceLines bounds a single slice call (capOutput is the outer net).
	maxSliceLines = 500
)

// FormatRef renders a logical blob reference for tool summaries. It never
// contains a filesystem path: all readback goes through (task_id, blob_hash).
func FormatRef(ref BlobRef) string {
	return "blob:" + ref.Hash + ":" + strconv.FormatInt(ref.Size, 10)
}

// ParseRef parses blob:<64hex>[:<size>] (or a bare hash). Size is -1 when the
// caller omitted it; ownership verification always fills it from the DB.
// Filesystem paths and any other string are refused (fail-closed).
func ParseRef(raw string) (BlobRef, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "blob:")
	if len(s) != 64 && (len(s) < 66 || s[64] != ':') {
		return BlobRef{}, ErrInvalidRef
	}
	hash := s[:64]
	if !blobHashRe.MatchString(hash) {
		return BlobRef{}, ErrInvalidRef
	}
	size := int64(-1)
	if len(s) == 66 {
		var err error
		size, err = strconv.ParseInt(s[65:], 10, 64)
		if err != nil || size < 0 {
			return BlobRef{}, ErrInvalidRef
		}
	}
	return BlobRef{Hash: hash, Size: size}, nil
}

// ResolveRef parses a blob_ref and resolves its exact size under the given
// task's (task_id, blob_hash) logical ownership row. No row ⇒ ErrBlobOwnership.
func (s *Store) ResolveRef(taskID int64, raw string) (BlobRef, error) {
	ref, err := ParseRef(raw)
	if err != nil {
		return BlobRef{}, err
	}
	if s == nil || s.DB == nil {
		return BlobRef{}, errors.New("blobstore 未装配数据库")
	}
	var size int64
	err = s.DB.QueryRow(`SELECT byte_size FROM blobstore_refs WHERE task_id=$1 AND blob_hash=$2`,
		taskID, ref.Hash).Scan(&size)
	if errors.Is(err, sql.ErrNoRows) {
		return BlobRef{}, ErrBlobOwnership
	}
	if err != nil {
		return BlobRef{}, err
	}
	if ref.Size >= 0 && ref.Size != size {
		return BlobRef{}, ErrBlobOwnership
	}
	ref.Size = size
	return ref, nil
}

func resolveToolRef(store BlobStore, taskID int64, raw string) (BlobRef, error) {
	if st, ok := store.(*Store); ok {
		return st.ResolveRef(taskID, raw)
	}
	ref, err := ParseRef(raw)
	if err != nil {
		return BlobRef{}, err
	}
	if ref.Size < 0 {
		return BlobRef{}, ErrInvalidRef
	}
	return ref, nil
}

// toolTaskID enforces that every readback is attributed to the current run's
// task and that an explicit task_id argument (when supplied) matches it.
func toolTaskID(tc *actool.ToolContext, explicit int64) (int64, error) {
	if tc == nil || tc.TaskID <= 0 {
		return 0, ErrBlobOwnership
	}
	if explicit != 0 && explicit != tc.TaskID {
		return 0, ErrBlobOwnership
	}
	return tc.TaskID, nil
}

func artifactReadOnly(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

func artifactAlways(json.RawMessage) bool { return true }

// NewReadArtifactSliceTool builds the deferred read_artifact_slice tool:
// 1-based inclusive [start_line, end_line] line slice of an owned blob.
func NewReadArtifactSliceTool(store BlobStore) actool.CoreTool {
	return actool.Build(actool.Spec{
		Name:        ReadArtifactSliceName,
		Description: "按行区间回读本任务已卸载的大工具输出（由 blob_ref 指向）。需先大输出触发卸载后由 <persisted-output> 指针获得 blob_ref。",
		Prompt:      "blob_ref 来自 <persisted-output>；start_line/end_line 为 1 基闭区间；仅可读取当前任务归属的 blob。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"blob_ref":   map[string]any{"type": "string", "description": "blob:<sha256>:<size> 指针。"},
				"start_line": map[string]any{"type": "integer", "description": "1 基起始行（默认 1）。"},
				"end_line":   map[string]any{"type": "integer", "description": "1 基结束行（默认 start_line+199，单次至多 500 行）。"},
				"task_id":    map[string]any{"type": "integer", "description": "归属任务 id（须与当前运行任务一致）。"},
			},
			"required": []any{"blob_ref"},
		},
		ReadOnly:    artifactAlways,
		Concurrent:  artifactAlways,
		Permissions: artifactReadOnly,
		Run: func(_ context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			var args struct {
				BlobRef   string `json:"blob_ref"`
				StartLine int    `json:"start_line"`
				EndLine   int    `json:"end_line"`
				TaskID    int64  `json:"task_id"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return actool.Errorf("Error: " + err.Error()), nil
			}
			taskID, err := toolTaskID(tc, args.TaskID)
			if err != nil {
				return actool.Errorf("Error: " + ErrBlobOwnership.Error()), nil
			}
			if args.StartLine == 0 {
				args.StartLine = 1
			}
			if args.EndLine == 0 {
				args.EndLine = args.StartLine + 199
			}
			if args.EndLine-args.StartLine+1 > maxSliceLines {
				return actool.Errorf(fmt.Sprintf("Error: 单次切片至多 %d 行，请收窄区间", maxSliceLines)), nil
			}
			ref, err := resolveToolRef(store, taskID, args.BlobRef)
			if err != nil {
				return actool.Errorf("Error: " + ErrBlobOwnership.Error()), nil
			}
			data, err := store.ReadSlice(taskID, ref, args.StartLine, args.EndLine)
			if err != nil {
				return actool.Errorf("Error: " + err.Error()), nil
			}
			lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
			var b strings.Builder
			fmt.Fprintf(&b, "blob_ref=%s lines=[%d,%d]\n", FormatRef(ref), args.StartLine, args.StartLine+len(lines)-1)
			for i, line := range lines {
				fmt.Fprintf(&b, "%6d\t%s\n", args.StartLine+i, line)
			}
			return actool.Text(b.String()), nil
		},
	})
}

// NewSearchArtifactTool builds the deferred search_artifact tool: regex search
// with context lines over an owned blob (bounded by blobstore.MaxMatches).
func NewSearchArtifactTool(store BlobStore) actool.CoreTool {
	return actool.Build(actool.Spec{
		Name:        SearchArtifactName,
		Description: "在本任务已卸载的大工具输出 blob 内按正则检索并回传命中行及上下文。",
		Prompt:      "blob_ref 来自 <persisted-output>；pattern 为 Go 正则；仅可检索当前任务归属的 blob。",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"blob_ref":      map[string]any{"type": "string", "description": "blob:<sha256>:<size> 指针。"},
				"pattern":       map[string]any{"type": "string", "description": "Go 正则检索式。"},
				"context_lines": map[string]any{"type": "integer", "description": "命中行前后上下文行数（0..20，默认 2）。"},
				"task_id":       map[string]any{"type": "integer", "description": "归属任务 id（须与当前运行任务一致）。"},
			},
			"required": []any{"blob_ref", "pattern"},
		},
		ReadOnly:    artifactAlways,
		Concurrent:  artifactAlways,
		Permissions: artifactReadOnly,
		Run: func(_ context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
			var args struct {
				BlobRef      string `json:"blob_ref"`
				Pattern      string `json:"pattern"`
				ContextLines int    `json:"context_lines"`
				TaskID       int64  `json:"task_id"`
			}
			if err := json.Unmarshal(in, &args); err != nil {
				return actool.Errorf("Error: " + err.Error()), nil
			}
			taskID, err := toolTaskID(tc, args.TaskID)
			if err != nil {
				return actool.Errorf("Error: " + ErrBlobOwnership.Error()), nil
			}
			if args.ContextLines == 0 {
				args.ContextLines = 2
			}
			ref, err := resolveToolRef(store, taskID, args.BlobRef)
			if err != nil {
				return actool.Errorf("Error: " + ErrBlobOwnership.Error()), nil
			}
			matches, err := store.Search(taskID, ref, args.Pattern, args.ContextLines)
			if err != nil {
				return actool.Errorf("Error: " + err.Error()), nil
			}
			var b strings.Builder
			fmt.Fprintf(&b, "blob_ref=%s matches=%d\n", FormatRef(ref), len(matches))
			for _, m := range matches {
				for _, l := range m.Before {
					b.WriteString("  " + l + "\n")
				}
				fmt.Fprintf(&b, "L%d: %s\n", m.Line, m.Text)
				for _, l := range m.After {
					b.WriteString("  " + l + "\n")
				}
			}
			return actool.Text(b.String()), nil
		},
	})
}
