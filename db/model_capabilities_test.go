package db

// D 组 4A：model_capabilities 契约表单测（白名单 SQL 镜像对账 + 证明式读写生命周期）。
// 与 db/model_capabilities.go 同批交付，供隔离库 -run 'TestModelCapabilities' 门禁消费。

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestModelCapabilitiesWhitelistMirror(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("定位测试文件失败")
	}
	dir := filepath.Dir(self)
	sqlBytes, err := os.ReadFile(filepath.Join(dir, "schema_model_capabilities.sql"))
	if err != nil {
		t.Fatal(err)
	}
	sql := string(sqlBytes)
	for _, c := range ModelCapabilityWhitelist() {
		if !strings.Contains(sql, "'"+c+"'") {
			t.Errorf("schema_model_capabilities.sql 缺能力白名单项 %q", c)
		}
	}
	for _, p := range ModelCapabilityProvenances() {
		if !strings.Contains(sql, "'"+p+"'") {
			t.Errorf("schema_model_capabilities.sql 缺证明来源白名单项 %q", p)
		}
	}
	// 不触碰 thinking_flag.go 的 CHECK（只允许 reasoning_unsupported 一项）。
	tf, err := os.ReadFile(filepath.Join(dir, "thinking_flag.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(tf), "CHECK (flag IN ('reasoning_unsupported'))") {
		t.Fatal("db/thinking_flag.go 的 CHECK 被改动——本组不得触碰它")
	}

	// 非法证明组合被源码常量层拒绝。
	if ValidCapabilityProofPair(CapabilityReasoningUnsupported, ProvenanceProbeResponse) {
		t.Fatal("reasoning_unsupported 不得由 probe_response 证明")
	}
	if !ValidCapabilityProofPair(CapabilityReasoningUnsupported, ProvenanceProbe400) {
		t.Fatal("reasoning_unsupported 必须由 probe_400 证明")
	}
	if !ValidCapabilityProofPair(CapabilityCacheControl, ProvenanceProbeResponse) {
		t.Fatal("cache_control + probe_response 应合法")
	}
	if ValidCapabilityProofPair("model_name_policy", ProvenanceProbe400) {
		t.Fatal("白名单外能力不得写入")
	}
}

func TestModelCapabilitiesProofLifecycle(t *testing.T) {
	d := openTestDB(t)
	const profile = "cap_contract_test"
	if err := d.ClearModelCapabilities(profile); err != nil {
		t.Fatalf("清理契约行失败: %v", err)
	}
	t.Cleanup(func() { _ = d.ClearModelCapabilities(profile) })

	// 幂等建表：重复调用不得报错。
	if err := d.EnsureModelCapabilities(); err != nil {
		t.Fatalf("EnsureModelCapabilities: %v", err)
	}
	if err := d.EnsureModelCapabilities(); err != nil {
		t.Fatalf("EnsureModelCapabilities 二次幂等: %v", err)
	}

	// 非法组合不得落库。
	if err := d.RecordProvenModelCapability(profile, "https://gateway.test/v1", "m1",
		CapabilityReasoningUnsupported, ProvenanceProbeResponse); err == nil {
		t.Fatal("非法证明组合应被拒绝")
	}

	if err := d.RecordProvenModelCapability(profile, "https://gateway.test/v1", "m1",
		CapabilityReasoningUnsupported, ProvenanceProbe400); err != nil {
		t.Fatalf("写 reasoning_unsupported 失败: %v", err)
	}
	if err := d.RecordProvenModelCapability(profile, "https://gateway.test/v1", "m1",
		CapabilityCacheControl, ProvenanceProbeResponse); err != nil {
		t.Fatalf("写 cache_control 失败: %v", err)
	}
	// upsert 幂等 + provenance 覆盖（由证伪改为证实）。
	if err := d.RecordProvenModelCapability(profile, "https://gateway.test/v1", "m1",
		CapabilityCacheControl, ProvenanceProbe400); err != nil {
		t.Fatalf("覆盖写 cache_control 失败: %v", err)
	}
	got, err := d.ModelCapabilities(profile, "https://gateway.test/v1", "m1", "")
	if err != nil {
		t.Fatalf("读能力契约失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("期望 2 条能力行，实得 %d: %+v", len(got), got)
	}
	for _, c := range got {
		if c.Expires == nil || !c.Expires.After(time.Now()) {
			t.Errorf("契约行 %+v 缺有效 expires", c)
		}
		if c.Capability == CapabilityCacheControl && c.Provenance != ProvenanceProbe400 {
			t.Errorf("upsert 未覆盖 provenance: %+v", c)
		}
	}
	ok, err := d.HasModelCapability(profile, "https://gateway.test/v1", "m1", CapabilityReasoningUnsupported)
	if err != nil || !ok {
		t.Fatalf("HasModelCapability 应为 true: ok=%v err=%v", ok, err)
	}

	// 已过期行不得返回（ttl<=0 写 NULL，再把 expires 拨到过去模拟过期）。
	if err := d.RecordModelCapability(ModelCapability{
		Profile:    profile,
		Endpoint:   "https://gateway.test/v1",
		Model:      "m1",
		Capability: CapabilityStructuredOutput,
		Provenance: ProvenanceProbeResponse,
	}, 0); err != nil {
		t.Fatalf("写无过期行失败: %v", err)
	}
	if _, err := d.DB.Exec(`UPDATE model_capabilities SET expires=now() - interval '1 minute'
		WHERE profile=$1 AND capability=$2`, profile, CapabilityStructuredOutput); err != nil {
		t.Fatalf("模拟过期失败: %v", err)
	}
	ok, err = d.HasModelCapability(profile, "https://gateway.test/v1", "m1", CapabilityStructuredOutput)
	if err != nil || ok {
		t.Fatalf("过期行应被过滤: ok=%v err=%v", ok, err)
	}

	// 白名单外的 capability 查询直接拒绝。
	if _, err := d.ModelCapabilities(profile, "", "", "evil_cap"); err == nil {
		t.Fatal("白名单外能力查询应被拒绝")
	}
	if err := d.ClearModelCapabilities(profile); err != nil {
		t.Fatal(err)
	}
	got, err = d.ModelCapabilities(profile, "", "", "")
	if err != nil || len(got) != 0 {
		t.Fatalf("清理后应无行: got=%+v err=%v", got, err)
	}
}
