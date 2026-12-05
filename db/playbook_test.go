package db

// I-02 测试（db 层）：SimHash 确定性与汉明距离、同簇查找、playbook upsert
// （同键 success_count+1 不重复建）、指纹就近 Top-N。

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestComputeAssetSimHashDeterministic(t *testing.T) {
	feats := []string{"type:service", "svc:http", "tech:nginx", "path:api", "path:login", "param:user"}
	a := ComputeAssetSimHash(feats)
	b := ComputeAssetSimHash(append([]string{}, feats...))
	if a != b {
		t.Fatalf("同一特征集两次计算指纹必须一致: %d vs %d", a, b)
	}
	if ComputeAssetSimHash(nil) != 0 {
		t.Fatal("空特征集指纹应为 0")
	}
	// 明显不同的特征集（全不相交）⇒ 指纹汉明距离大（远离同簇）。
	other := ComputeAssetSimHash([]string{"type:app", "svc:other", "tech:flutter", "path:mobile", "title:bank", "cat:finance"})
	if SimHashHammingDistance(a, other) <= AssetSimHashThresholdDefault {
		t.Fatalf("明显不同的端点距离应 > 阈值: %d", SimHashHammingDistance(a, other))
	}
	// 同栈同路径模式（大量共同特征 + 仅 1 词不同）⇒ 距离 ≤ 阈值（同簇）。
	// 共同特征越多单词差异的相对权重越小——真实端点（技术栈+标题+路径+参数）
	// 的特征量就是这个量级；这也是阈值 3 默认值成立的特征量。
	shared := []string{"type:service", "svc:http", "tech:nginx", "tech:php", "tech:mysql",
		"tech:jquery", "tech:bootstrap", "tech:redis", "path:api", "path:login", "path:user",
		"path:session", "param:user", "param:pass", "param:token", "title:portal", "title:login",
		"title:admin", "cat:web", "cat:auth"}
	for i := 0; i < 60; i++ {
		shared = append(shared, fmt.Sprintf("common-%02d", i))
	}
	similar := ComputeAssetSimHash(append(append([]string{}, shared...), "path:register"))
	base2 := ComputeAssetSimHash(append(append([]string{}, shared...), "path:signup"))
	if SimHashHammingDistance(similar, base2) > AssetSimHashThresholdDefault {
		t.Fatalf("同栈同模式的端点应同簇（距离 %d > %d）", SimHashHammingDistance(similar, base2), AssetSimHashThresholdDefault)
	}
}

func TestUpsertPlaybookDedupesByKey(t *testing.T) {
	d := snapTestDB(t)
	e := &PlaybookEntry{
		PlaybookKey:  "pb-dedupe-test",
		Severity:     "critical",
		VulnClass:    "RCE",
		ChainSteps:   []string{"扫描端点", "注入命令", "验证回显"},
		AppliesTo:    []string{"type:service", "svc:http"},
		ValidateMark: "validate:tok-1:pass",
		Fingerprint:  12345,
	}
	id, created, err := d.UpsertPlaybook(e)
	if err != nil {
		t.Fatal(err)
	}
	if !created || id <= 0 {
		t.Fatalf("首次沉淀应新建: created=%v id=%d", created, id)
	}
	got, err := d.GetPlaybookByKey("pb-dedupe-test")
	if err != nil || got == nil {
		t.Fatalf("读回失败: %v", err)
	}
	if got.SuccessCount != 1 || len(got.ChainSteps) != 3 || got.VulnClass != "RCE" {
		t.Fatalf("首条字段不一致: %+v", got)
	}
	// 同键再沉淀：不新建，success_count+1。
	id2, created2, err := d.UpsertPlaybook(&PlaybookEntry{
		PlaybookKey: "pb-dedupe-test", Severity: "critical", VulnClass: "RCE",
		ChainSteps: []string{"扫描端点", "注入命令", "验证回显"}, ValidateMark: "validate:tok-2:pass",
	})
	if err != nil {
		t.Fatal(err)
	}
	if created2 || id2 != id {
		t.Fatalf("同键应复用条目: created=%v id=%d vs %d", created2, id2, id)
	}
	got2, _ := d.GetPlaybookByKey("pb-dedupe-test")
	if got2.SuccessCount != 2 {
		t.Fatalf("同键命中应 success_count+1: %d", got2.SuccessCount)
	}
	if got2.ValidateMark != "validate:tok-2:pass" {
		t.Fatalf("validate_mark 应随最近验证刷新: %s", got2.ValidateMark)
	}
	// 非法 severity / 空 chain 拒。
	if _, _, err := d.UpsertPlaybook(&PlaybookEntry{PlaybookKey: "pb-bad", Severity: "medium", ChainSteps: []string{"x"}}); err == nil {
		t.Fatal("medium 应被 CHECK 拒")
	}
	if _, _, err := d.UpsertPlaybook(&PlaybookEntry{PlaybookKey: "pb-bad2", Severity: "high"}); err == nil {
		t.Fatal("空 chain_steps 应拒")
	}
}

func TestListPlaybooksByFingerprintTopN(t *testing.T) {
	d := snapTestDB(t)
	base := uint64(ComputeAssetSimHash([]string{"type:service", "svc:http", "tech:nginx", "path:api"}))
	suffix := fmt.Sprintf("%d", len(t.Name())*31%100000)
	// 同簇高成功、同簇低成功、远簇三条。
	rows := []*PlaybookEntry{
		{PlaybookKey: "pb-fp-near-lo-" + suffix, Severity: "high", VulnClass: "SSRF", ChainSteps: []string{"a"}, Fingerprint: base, SuccessCount: 1},
		{PlaybookKey: "pb-fp-near-hi-" + suffix, Severity: "critical", VulnClass: "RCE", ChainSteps: []string{"b"}, Fingerprint: base ^ 1, SuccessCount: 7},
		{PlaybookKey: "pb-fp-far-" + suffix, Severity: "high", VulnClass: "XSS", ChainSteps: []string{"c"}, Fingerprint: 0xDEADBEEF << 20, SuccessCount: 99},
	}
	for _, r := range rows {
		if _, _, err := d.UpsertPlaybook(r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := d.ListPlaybooksByFingerprint(base, AssetSimHashThresholdDefault, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 {
		t.Fatal("同簇应命中至少 1 条")
	}
	if got[0].PlaybookKey != "pb-fp-near-hi-"+suffix {
		t.Fatalf("Top-1 应按成功次数降序: %s (n=%d)", got[0].PlaybookKey, len(got))
	}
	for _, e := range got {
		if e.PlaybookKey == "pb-fp-far-"+suffix {
			t.Fatal("远簇条目不应入选")
		}
	}
	var raw string
	_ = d.QueryRow(`SELECT chain_steps::text FROM playbooks WHERE playbook_key=$1`, "pb-fp-near-lo-"+suffix).Scan(&raw)
	var steps []string
	if err := json.Unmarshal([]byte(raw), &steps); err != nil || len(steps) != 1 {
		t.Fatalf("chain_steps 应为 JSON 数组: %s (%v)", raw, err)
	}
}
