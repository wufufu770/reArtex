package evolution

import "testing"

// TestManifestDeletionSemantics 钉住卡 CRSI-03 核心判定：资源删除按资源语义
// 判断，不是 diff 有 - 行就误判——删除动词白名单=true，内容编辑=false。
func TestManifestDeletionSemantics(t *testing.T) {
	for _, verb := range []string{"delete_file", "rm", "unlink", "drop", "drop_table", "truncate",
		"delete_record", "delete_memory", "delete_attachment", "delete_finding", "delete_asset",
		"purge_directory"} {
		if !IsResourceDeletion(verb) {
			t.Fatalf("删除动词 %s 应判资源删除", verb)
		}
	}
	for _, verb := range []string{"modify", "replace_logic", "rewrite", "refactor",
		"remove_sentence", "edit_prompt", "tune_param"} {
		if IsResourceDeletion(verb) {
			t.Fatalf("内容编辑动词 %s 不得误判为资源删除（卡面：修改/替换/删句子照常评测）", verb)
		}
		if !IsContentEdit(verb) {
			t.Fatalf("%s 应在内容编辑对照面", verb)
		}
	}
	if IsResourceDeletion("banana") {
		t.Fatalf("未知动词不得推断为删除（资源删除必须显式声明）")
	}
	if err := ManifestSelfCheck(); err != nil {
		t.Fatalf("自检: %v", err)
	}
}

// TestManifestPromotionGate 钉住晋升闸：deletes 非空 → 不能自动晋升（理由载
// 明须按原删除流程批准精确目标和哈希）；disables 是优先路线不阻断；空清单
// 不成立。
func TestManifestPromotionGate(t *testing.T) {
	clean := ChangeManifest{
		Creates:  []ManifestEntry{{Path: "skills/new-skill/SKILL.md"}},
		Modifies: []ManifestEntry{{Path: "agent/prompt_tasks.go"}},
	}
	if blocked, why := AutoPromotionBlocked(clean); blocked {
		t.Fatalf("无删除清单应可自动晋升: %s", why)
	}
	if RouteManifest(clean) != RouteNormal {
		t.Fatalf("无删除无停用应走 normal 路线")
	}

	del := ChangeManifest{
		Modifies: []ManifestEntry{{Path: "agent/chat.go"}},
		Deletes:  []ManifestEntry{{Path: "skills/old-skill/SKILL.md", Digest: "digest-old-skill"}},
	}
	blocked, why := AutoPromotionBlocked(del)
	if !blocked || why == "" {
		t.Fatalf("deletes 非空应阻断自动晋升")
	}
	if RouteManifest(del) != RouteDeleteQueue {
		t.Fatalf("含删除应路由待删除队列")
	}

	dis := ChangeManifest{Disables: []ManifestEntry{{Path: "tools/legacy_probe"}}}
	if blocked, _ := AutoPromotionBlocked(dis); blocked {
		t.Fatalf("disables 是优先路线，不应阻断（deprecate/disable/route_away 保留原文件与历史）")
	}
	if RouteManifest(dis) != RouteDisable {
		t.Fatalf("只停用应走 disable_route")
	}
	// deletes+disables 同现：删除优先（队列），不停用路线放行。
	mixed := ChangeManifest{
		Disables: []ManifestEntry{{Path: "tools/legacy_probe"}},
		Deletes:  []ManifestEntry{{Path: "db/rows/42", Digest: "digest-row-42"}},
	}
	if RouteManifest(mixed) != RouteDeleteQueue {
		t.Fatalf("删除与停用同现应按删除队列（不自动晋升）")
	}

	if blocked, _ := AutoPromotionBlocked(ChangeManifest{}); !blocked {
		t.Fatalf("空清单候选不成立，应阻断")
	}
	if err := ValidManifest(ChangeManifest{Deletes: []ManifestEntry{{Path: "x"}}}); err == nil {
		t.Fatalf("删除条目缺 digest 应不成立（原删除流程按精确目标+哈希批准）")
	}
}
