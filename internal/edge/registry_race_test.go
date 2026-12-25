package edge

// AUDIT-P0-EDGE-REGISTRY-1：运行期 Upsert/Unregister 与 worker 选型并发读写
// 方法论注册表不得触发 concurrent map read and map write（不可 recover 的 fatal）。

import (
	"fmt"
	"sync"
	"testing"
)

func TestRegistryConcurrentUpsertReadUnregister(t *testing.T) {
	const workers = 8
	const rounds = 40
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < rounds; i++ {
				key := fmt.Sprintf("race-custom-%d-%d", id, i%5)
				_ = Upsert(Methodology{
					ID: key, Name: "并发条目", Tier: 3, EvidenceGrade: GradeMetaphor,
					HeuristicTags: []string{"tag"}, Enabled: true, Priority: 1,
				})
				if m, ok := Get(key); ok {
					m.Priority = 999 // 调用方改写副本不得污染全局
				}
				_ = ListEnabled()
				_ = ListAll()
				_ = IsBuiltin("stpa-uca")
				if _, ok := RestoreBuiltin("stpa-uca"); !ok {
					t.Errorf("内置条目备份缺失")
				}
				Unregister(key)
			}
		}(w)
	}
	wg.Wait()
	if m, ok := Get("stpa-uca"); !ok || m.Priority != 90 {
		t.Fatalf("内置本体应保持不变: %+v %v", m, ok)
	}
}
