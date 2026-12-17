package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// PREFIX-1：四个 lane 的系统提示词缓存断点契约（确定性、零 DB/LLM）。
// 稳定段必须落在 boundary 之内；逐意图/逐轮段必须落在 boundary 之外；
// 无全局 MCP 工具时 boundary 仍 >= 1。

func joinedSegs(segs []string) string { return strings.Join(segs, "\n\n") }

func TestPromptCacheBoundaryDeferredSystemUnchanged(t *testing.T) {
	sys, boundary := deferredSystem("SYS", DeferredInfo{})
	if len(sys) != 1 || sys[0] != "SYS" || boundary != 0 {
		t.Fatalf("deferredSystem 既有行为被改: %v,%d", sys, boundary)
	}
}

func TestPromptCacheBoundaryWorker(t *testing.T) {
	const (
		dataDir = "/data"
		runDir  = "/data/tasks/42/i7"
	)
	stable, dynamic := workerSystem("", "", dataDir, runDir)
	if dynamic != "" {
		t.Fatalf("内置模板无 {{.Now}}，动态段应为空: %q", dynamic)
	}
	if !strings.Contains(stable, "中间产物输出规约") {
		t.Fatalf("worker 稳定段缺中间产物输出规约: %q", stable)
	}
	if strings.Contains(stable, runDir) {
		t.Fatalf("worker 稳定段不得含逐意图 runDir 路径 %q", runDir)
	}
	if !strings.Contains(workerRunDirNote(runDir), runDir) {
		t.Fatalf("workerRunDirNote 应承载 runDir: %q", workerRunDirNote(runDir))
	}
	intent := &db.Node{ID: 7, Payload: json.RawMessage("{\"summary\":\"probe\"}")}
	intentTask := renderIntentTask(intent)
	assetLine := "\n\n本意图 asset_ids 对应的目标资产：\n[]"

	// 无全局 MCP 工具：仍要有断点（boundary == 1），逐意图段在断点之后。
	system, boundary := workerSystemSegments(stable, runDir, intentTask, assetLine, DeferredInfo{}, dynamic)
	if boundary != 1 {
		t.Fatalf("无全局 MCP 时 boundary=%d，want 1", boundary)
	}
	if len(system) <= boundary {
		t.Fatalf("逐意图段应在断点之后: boundary=%d len=%d", boundary, len(system))
	}
	prefix := joinedSegs(system[:boundary])
	if !strings.Contains(prefix, "中间产物输出规约") {
		t.Fatalf("缓存前缀缺输出规约纪律句")
	}
	if strings.Contains(prefix, runDir) {
		t.Fatalf("缓存前缀不得含 runDir: %q", prefix)
	}
	if strings.Contains(prefix, "probe") {
		t.Fatalf("缓存前缀不得含逐意图内容: %q", prefix)
	}
	tail := joinedSegs(system[boundary:])
	for _, want := range []string{runDir, "probe", "本意图 asset_ids", "开始执行上面这条意图"} {
		if !strings.Contains(tail, want) {
			t.Fatalf("断点之后的尾段缺 %q: %q", want, tail)
		}
	}
	// 有全局 MCP 工具：stable + block 都留在断点之内，逐意图仍在断点之外。
	def := DeferredInfo{GlobalNames: []string{"mcp__x__probe"}}
	system, boundary = workerSystemSegments(stable, runDir, intentTask, assetLine, def, dynamic)
	if boundary != 2 || len(system) <= boundary {
		t.Fatalf("有全局 MCP 时 boundary=%d len=%d，want boundary=2 且尾部在断点后", boundary, len(system))
	}
	if strings.Contains(joinedSegs(system[:boundary]), runDir) {
		t.Fatal("有全局 MCP 时缓存前缀仍不得含 runDir")
	}
	if !strings.Contains(joinedSegs(system[boundary:]), runDir) {
		t.Fatal("有全局 MCP 时 runDir 应在断点之后")
	}
}

func TestPromptCacheBoundaryPlanner(t *testing.T) {
	const (
		dataDir = "/data"
		workDir = "/work/tasks/42"
	)
	stable, dynamic := plannerSystem("goal", dataDir, workDir)
	if !strings.Contains(stable, "中间产物输出规约") || !strings.Contains(stable, workDir) {
		t.Fatalf("planner 稳定段缺输出规约/workDir: %q", stable)
	}
	system, boundary := systemWithCachePrefix(stable, DeferredInfo{}, dynamic)
	if boundary < 1 {
		t.Fatalf("planner 无全局 MCP 时 boundary=%d，want >=1", boundary)
	}
	if !strings.Contains(joinedSegs(system[:boundary]), "中间产物输出规约") {
		t.Fatal("planner 稳定段应位于缓存前缀内")
	}
	// 动态时间行在断点之外（即使无全局 MCP）。
	const dynLine = "\n\n当前时间：2026-01-01 00:00:00 CST"
	system, boundary = systemWithCachePrefix(stable, DeferredInfo{}, dynLine)
	if boundary != 1 || len(system) != 2 || !strings.Contains(joinedSegs(system[boundary:]), "当前时间：") {
		t.Fatalf("planner 动态时间行应在断点之外: boundary=%d len=%d", boundary, len(system))
	}
	// 有全局 MCP：block 在断点内，动态行仍在断点外。
	def := DeferredInfo{GlobalNames: []string{"mcp__x__probe"}}
	system, boundary = systemWithCachePrefix(stable, def, dynLine)
	if boundary != 2 || len(system) != 3 {
		t.Fatalf("planner 有全局 MCP: boundary=%d len=%d，want 2/3", boundary, len(system))
	}
	if !strings.Contains(joinedSegs(system[:boundary]), "<available-deferred-tools>") {
		t.Fatal("planner 全局 MCP 块应在缓存前缀内")
	}
	if strings.Contains(joinedSegs(system[:boundary]), "当前时间：") {
		t.Fatal("planner 缓存前缀不得含动态时间行")
	}
}

func TestPromptCacheBoundaryMainAgent(t *testing.T) {
	const (
		dataDir = "/data"
		workDir = "/work/tasks/42"
	)
	stable, dynamic := mainAgentSystem("goal", dataDir, workDir)
	if !strings.Contains(stable, "中间产物输出规约") || !strings.Contains(stable, workDir) {
		t.Fatalf("mainagent 稳定段缺输出规约/workDir: %q", stable)
	}
	system, boundary := systemWithCachePrefix(stable, DeferredInfo{}, dynamic)
	if boundary < 1 {
		t.Fatalf("mainagent 无全局 MCP 时 boundary=%d，want >=1", boundary)
	}
	if !strings.Contains(joinedSegs(system[:boundary]), "中间产物输出规约") {
		t.Fatal("mainagent 稳定段应位于缓存前缀内")
	}
	const dynLine = "\n\n当前时间：2026-01-01 00:00:00 CST"
	system, boundary = systemWithCachePrefix(stable, DeferredInfo{}, dynLine)
	if boundary != 1 || len(system) != 2 || !strings.Contains(joinedSegs(system[boundary:]), "当前时间：") {
		t.Fatalf("mainagent 动态时间行应在断点之外: boundary=%d len=%d", boundary, len(system))
	}
}

func TestPromptCacheBoundaryChat(t *testing.T) {
	const (
		dataDir    = "/data"
		sessionDir = "/data/sessions/conv-9"
	)
	chatStable, chatDynamic := chatSystem("pentest-agent", dataDir, sessionDir)
	if !strings.Contains(chatStable, "文件输出规约") {
		t.Fatalf("chat 稳定段缺文件输出规约: %q", chatStable)
	}
	const (
		sheet   = "\n\nmarker-skill-cheatsheet"
		digest  = "\n\n【群聊消息】marker-group-digest"
		shared  = "\n\nmarker-shared-context"
		dynLine = "\n\n当前时间：2026-01-01 00:00:00 CST"
	)
	system, boundary := systemWithCachePrefix(chatStable+sheet, DeferredInfo{}, digest, shared, dynLine, chatDynamic)
	if boundary < 1 {
		t.Fatalf("chat 无全局 MCP 时 boundary=%d，want >=1", boundary)
	}
	prefix := joinedSegs(system[:boundary])
	if !strings.Contains(prefix, "文件输出规约") || !strings.Contains(prefix, "marker-skill-cheatsheet") {
		t.Fatalf("chat 稳定前缀缺稳定内容: %q", prefix)
	}
	for _, leak := range []string{"marker-group-digest", "marker-shared-context", "当前时间："} {
		if strings.Contains(prefix, leak) {
			t.Fatalf("chat 缓存前缀泄漏逐轮内容 %q: %q", leak, prefix)
		}
	}
	tail := joinedSegs(system[boundary:])
	gi := strings.Index(tail, "marker-group-digest")
	si := strings.Index(tail, "marker-shared-context")
	if gi < 0 || si < 0 || gi >= si {
		t.Fatalf("chat 群消息/共享读线应落在断点之后且保持相对顺序: %q", tail)
	}
	// 有全局 MCP：block 留在断点内，逐轮段仍在断点外。
	def := DeferredInfo{GlobalNames: []string{"mcp__x__probe"}}
	system, boundary = systemWithCachePrefix(chatStable+sheet, def, digest, shared, chatDynamic)
	if boundary != 2 {
		t.Fatalf("chat 有全局 MCP 时 boundary=%d，want 2", boundary)
	}
	prefix = joinedSegs(system[:boundary])
	if !strings.Contains(prefix, "<available-deferred-tools>") {
		t.Fatal("chat 全局 MCP 块应在缓存前缀内")
	}
	if strings.Contains(prefix, "marker-group-digest") || strings.Contains(prefix, "marker-shared-context") {
		t.Fatalf("chat 有全局 MCP 时缓存前缀仍不得含逐轮内容: %q", prefix)
	}
	if !strings.Contains(joinedSegs(system[boundary:]), "marker-group-digest") ||
		!strings.Contains(joinedSegs(system[boundary:]), "marker-shared-context") {
		t.Fatal("chat 群消息/共享读线应在断点之后")
	}
}
