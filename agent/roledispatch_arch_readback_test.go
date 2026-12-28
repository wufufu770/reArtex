package agent

// P0-3：受限角色的大输出回读可达性与归属保护（arch/1.2 + 角色纪律）。
//
// 大输出卸载后给模型的指针写「按 read_artifact_slice 回读」，因此五个编译期
// 受限角色必须在装配期主闸（filterToolsForRole）与调用期副闸
// （toolpolicy.CheckPermissions 经 RoleAllowsTool）同时放行两个回读工具；
// 同时不得借机放宽任何宿主写/扩权面，也不得放宽 (task_id, blob_hash) 归属校验。

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"

	"github.com/Autumn-27/artex/blobstore"
	"github.com/Autumn-27/artex/db"
)

// constrainedRolesP03 是 roledispatch.go roleToolAllow 中全部受限角色。
var constrainedRolesP03 = []string{"planner", "bizmodeler", "edge", "edge_exec", "arbiter"}

// p03ArtifactTools 用 BlobSpillTools 的同一对构造器建回读工具（不触碰全局
// blobSpillStore，避免与并行/相邻测试争用装配单例）。
func p03ArtifactTools(t *testing.T) ([]actool.CoreTool, []string) {
	t.Helper()
	store := blobstore.New(t.TempDir(), nil)
	tools := []actool.CoreTool{
		blobstore.NewReadArtifactSliceTool(store),
		blobstore.NewSearchArtifactTool(store),
	}
	names := []string{blobstore.ReadArtifactSliceName, blobstore.SearchArtifactName}
	if len(tools) != len(names) || tools[0].Name() != names[0] || tools[1].Name() != names[1] {
		t.Fatalf("回读工具构造与 BlobSpillTools 口径不一致: %v / %v", tools, names)
	}
	return tools, names
}

// TestConstrainedRolesKeepArtifactReadback 钉死红→绿：五个受限角色经
// filterToolsForRole 后仍保留 read_artifact_slice/search_artifact（out 与
// def.Deferred/def.GlobalNames 三处），且调用期副闸对这两个工具放行。
func TestConstrainedRolesKeepArtifactReadback(t *testing.T) {
	tools, names := p03ArtifactTools(t)
	for _, role := range constrainedRolesP03 {
		if !RoleConstrained(role) {
			t.Fatalf("%s 应受角色白名单收敛", role)
		}
		for _, name := range names {
			if allowed, constrained := RoleAllowsTool(role, name); !constrained || !allowed {
				t.Errorf("%s 应允许回读工具 %s (constrained=%v allowed=%v)", role, name, constrained, allowed)
			}
		}
		// 模拟 server/assembly.go:531 的 deferred 装配结果 + 白名单外噪声工具。
		def := DeferredInfo{
			Deferred:    append(append([]string{}, names...), "Bash", "mcp__host__write"),
			GlobalNames: append(append([]string{}, names...), "Bash"),
		}
		kept, keptDef := filterToolsForRole(role, tools, def)
		got := map[string]bool{}
		for _, tool := range kept {
			got[tool.Name()] = true
		}
		for _, name := range names {
			if !got[name] {
				t.Errorf("%s 装配期主闸丢了回读工具 %s (out=%v)", role, name, got)
			}
			if !slices.Contains(keptDef.Deferred, name) {
				t.Errorf("%s 装配期主闸丢了 def.Deferred 中的 %s: %v", role, name, keptDef.Deferred)
			}
			if !slices.Contains(keptDef.GlobalNames, name) {
				t.Errorf("%s 装配期主闸丢了 def.GlobalNames 中的 %s: %v", role, name, keptDef.GlobalNames)
			}
		}
		for _, banned := range []string{"Bash", "mcp__host__write"} {
			if slices.Contains(keptDef.Deferred, banned) || slices.Contains(keptDef.GlobalNames, banned) {
				t.Errorf("%s 不应放行 %s: deferred=%v global=%v", role, banned, keptDef.Deferred, keptDef.GlobalNames)
			}
		}
		// 调用期副闸与主闸同口径：回读工具可调用，白名单外工具仍被硬拒。
		ctx := WithAgentKey(context.Background(), role)
		for i, name := range names {
			in, _ := json.Marshal(map[string]any{"blob_ref": "blob:" + strings.Repeat("a", 64) + ":1"})
			dec := (&policyTool{CoreTool: tools[i]}).CheckPermissions(ctx, in, permission.Context{})
			if dec.Behavior != permission.Allow {
				t.Errorf("%s 调用期副闸拒绝了回读工具 %s: %v (%s)", role, name, dec.Behavior, dec.Message)
			}
		}
		bash := actool.NewBash()
		dec := (&policyTool{CoreTool: bash}).CheckPermissions(ctx, json.RawMessage(`{"command":"id"}`), permission.Context{})
		if dec.Behavior != permission.Deny {
			t.Errorf("%s 调用期副闸必须继续拒绝 Bash: %v", role, dec.Behavior)
		}
	}
}

// TestConstrainedRolesReadbackNoNewEscalation 钉死放宽边界：加入回读工具不得
// 顺带放开宿主 FS/进程/范围扩权/策略工具；两个回读工具本身仍受
// artifactReadOnly（ReadOnly+Concurrent）与任务归属双重约束。
func TestConstrainedRolesReadbackNoNewEscalation(t *testing.T) {
	banned := []string{
		"Bash", "Write", "Edit", "MultiEdit", "Glob", "Read", "LS", "Grep", "Sleep",
		"add_task_scope", "add_company_scope", "strategy_get", "strategy_search", "strategy_propose",
	}
	for _, role := range constrainedRolesP03 {
		for _, name := range banned {
			if allowed, constrained := RoleAllowsTool(role, name); !constrained || allowed {
				t.Errorf("%s 不得因 P0-3 放宽 %s (constrained=%v allowed=%v)", role, name, constrained, allowed)
			}
		}
	}

	tools, _ := p03ArtifactTools(t)
	for _, tool := range tools {
		in := json.RawMessage(`{"blob_ref":"blob:` + strings.Repeat("a", 64) + `:1"}`)
		if dec := tool.CheckPermissions(context.Background(), in, permission.Context{}); dec.Behavior != permission.Allow {
			t.Errorf("%s 的 artifactReadOnly 应返回 Allow: %v", tool.Name(), dec.Behavior)
		}
		if !tool.IsReadOnly(in) || !tool.IsConcurrencySafe(in) {
			t.Errorf("%s 应保持只读/可并发语义", tool.Name())
		}
	}
}

// TestConstrainedRoleArtifactReadbackOwnership 在真实 PG 归属表上复核：
// 受限角色拿到工具后，跨任务 blob_ref / 显式 task_id 不一致 / 无任务上下文
// 仍一律拒绝，且不泄露他任务正文（不新增越权读面）。
func TestConstrainedRoleArtifactReadbackOwnership(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatalf("DSN: %v", err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })

	var taskA, taskB int64
	for i, name := range []string{"p03-arch-rb-a", "p03-arch-rb-b"} {
		expID, err := d.CreateExploration("P0-3 readback "+name, "artifact readback ownership test")
		if err != nil {
			t.Fatalf("CreateExploration: %v", err)
		}
		var id int64
		if err := d.QueryRow(`INSERT INTO tasks(name, description, goal, exploration_id)
VALUES($1,'P0-3 readback test','P0-3 readback test',$2) RETURNING id`, name, expID).Scan(&id); err != nil {
			t.Fatalf("insert task: %v", err)
		}
		if i == 0 {
			taskA = id
		} else {
			taskB = id
		}
	}
	store := blobstore.New(t.TempDir(), d)
	secret := "p03-taskA-secret-content\n"
	ref, err := store.Put(taskA, []byte(secret))
	if err != nil {
		t.Fatalf("Put(taskA): %v", err)
	}
	blobRef := blobstore.FormatRef(ref)
	tools := []actool.CoreTool{
		blobstore.NewReadArtifactSliceTool(store),
		blobstore.NewSearchArtifactTool(store),
	}
	for _, role := range constrainedRolesP03 {
		kept, _ := filterToolsForRole(role, tools, DeferredInfo{
			Deferred:    []string{blobstore.ReadArtifactSliceName, blobstore.SearchArtifactName},
			GlobalNames: []string{blobstore.ReadArtifactSliceName, blobstore.SearchArtifactName},
		})
		if len(kept) != 2 {
			t.Fatalf("%s 应保留两个回读工具，实际 %d", role, len(kept))
		}
		for _, tool := range kept {
			// 跨任务：taskB 试图读 taskA 的 blob_ref。
			cross, _ := json.Marshal(map[string]any{"blob_ref": blobRef, "pattern": "taskA-secret"})
			res, err := tool.Call(WithAgentKey(context.Background(), role), cross, &actool.ToolContext{TaskID: taskB})
			if err != nil || !res.IsError || strings.Contains(res.Flatten(), "taskA-secret") {
				t.Errorf("%s/%s 跨任务回读应被拒 (err=%v res=%q)", role, tool.Name(), err, res.Flatten())
			}
			// 显式 task_id 与运行任务不一致。
			mismatch, _ := json.Marshal(map[string]any{"blob_ref": blobRef, "task_id": taskB})
			res, err = tool.Call(WithAgentKey(context.Background(), role), mismatch, &actool.ToolContext{TaskID: taskA})
			if err != nil || !res.IsError {
				t.Errorf("%s/%s task_id 不一致应被拒 (err=%v res=%q)", role, tool.Name(), err, res.Flatten())
			}
			// 无任务上下文。
			res, err = tool.Call(WithAgentKey(context.Background(), role), cross, &actool.ToolContext{})
			if err != nil || !res.IsError {
				t.Errorf("%s/%s 无任务上下文应被拒 (err=%v res=%q)", role, tool.Name(), err, res.Flatten())
			}
		}
	}
}
