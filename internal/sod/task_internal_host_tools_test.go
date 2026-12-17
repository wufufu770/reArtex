package sod

import (
	"slices"
	"testing"

	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// TestTaskInternalHostToolsClassified 钉住 0.18.67 reporter 跨任务只读 host
// 工具的识别面：list_task_worker_traces / search_task_worker_traces 已登记为
// 任务内表条目（目标是任务引用而非主机，豁免的只是 LLM 规整），但仍然进 SoD
// 链（不在 sodpolicy.NotGatedTools 放行清单），且匹配是精确查表、不是前缀/
// 模糊匹配。
func TestTaskInternalHostToolsClassified(t *testing.T) {
	hostTools := []string{"list_task_worker_traces", "search_task_worker_traces"}
	for _, name := range hostTools {
		if !TaskInternalWrite(name) {
			t.Errorf("%q 应在任务内表（reporter 跨任务只读，目标是任务引用而非主机）", name)
		}
		if !GatedTool(name) {
			t.Errorf("%q 仍应进 SoD 链（GatedTool=true），不得移出管辖", name)
		}
		if slices.Contains(sodpolicy.NotGatedTools, name) {
			t.Errorf("%q 不得进 sodpolicy.NotGatedTools 放行清单（那会把工具移出 SoD 链）", name)
		}
	}
	// 未登记的相近名必须不命中：钉死精确查表，不是前缀/模糊匹配。
	for _, name := range []string{
		"search_all_task_worker_traces",
		"list_task_worker_trace",
		"search_task_worker_trace",
		"task_worker_traces",
		"list_task_worker_traces_v2",
	} {
		if TaskInternalWrite(name) {
			t.Errorf("%q 未登记，不得命中任务内表（不是前缀/模糊匹配）", name)
		}
	}
}
