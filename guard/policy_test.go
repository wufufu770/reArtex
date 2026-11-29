package guard

// 预签名策略包测试（D-11-W1，0.15.147）。卡面三组：Verify 双路径（哈希匹配/
// 篡改拒绝）、TierFor 映射全表、fail_closed=false 拒绝加载；另加模板钉住与
// 结构校验的 fail-closed 边角。纯函数用例，不依赖数据库。
//
// 跨包护栏登记（D-11-W0 影响分析 §8.1 R2）：guard 不能 import agent（导入环），
// 「TierCategory 全集 × 映射非空」的穷举护栏测试只能在 agent/server 侧做——
// D-11-W2 实施时补（本文件的类别字面量与 agent.TierCategory 的 String 值
// 一一对应，漂移由那道跨包测试钉住）。

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// mustMarshalYAML 把策略包序列化成 yaml（与生产加载器同一反序列化方向，测试
// 走真实解析路径而不是手拼文本）。
func mustMarshalYAML(t *testing.T, p *PolicyPack) string {
	t.Helper()
	b, err := yaml.Marshal(p)
	if err != nil {
		t.Fatalf("yaml 序列化: %v", err)
	}
	return string(b)
}

// refreshSHA 在篡改字段后重算自洽哈希（专测「哈希自洽但结构非法」的拒载路径）。
func refreshSHA(t *testing.T, p *PolicyPack) {
	t.Helper()
	sha, err := PolicySHA256(p)
	if err != nil {
		t.Fatalf("计算哈希: %v", err)
	}
	p.SHA256 = sha
}

// validPolicyPack 构造一个通过全部校验的策略包（哈希用同一口径实算回填）。
func validPolicyPack(t *testing.T) *PolicyPack {
	t.Helper()
	p := &PolicyPack{
		Version:     1,
		FailClosed:  true,
		GeneratedAt: "2026-11-29T00:00:00Z",
		Profiles: map[string]PolicyProfile{
			"strict": {
				AllowedHosts:        nil,
				DeniedPathPatterns:  []string{`rm\s+-[rf]{1,2}\b.*\s/`, `/run/secrets/`},
				MaxActiveProbes:     8,
				AdjudicatorTimeoutS: 15,
			},
			"balanced":   {MaxActiveProbes: 16, AdjudicatorTimeoutS: 15},
			"aggressive": {MaxActiveProbes: 32, AdjudicatorTimeoutS: 15},
		},
	}
	sha, err := PolicySHA256(p)
	if err != nil {
		t.Fatalf("计算哈希: %v", err)
	}
	p.SHA256 = sha
	return p
}

// mustYAML 把策略包序列化成 yaml 字节（走 ReadPolicyPack 的真实解析路径）。
func mustYAML(t *testing.T, p *PolicyPack) []byte {
	t.Helper()
	// yaml 序列化借道 ReadPolicyPack 依赖同一结构——这里用最简方式：直接构造
	// 等价 yaml 文本太脆，用 yaml.Marshal（与生产加载器同一反序列化方向）。
	return []byte(mustMarshalYAML(t, p))
}

// TestPolicyVerify 双路径：哈希匹配通过；篡改任何策略字段后必须拒绝。
func TestPolicyVerify(t *testing.T) {
	p := validPolicyPack(t)
	if err := p.Verify(); err != nil {
		t.Fatalf("哈希匹配应通过校验: %v", err)
	}
	loaded, err := ReadPolicyPack(mustYAML(t, p))
	if err != nil {
		t.Fatalf("合法策略包应加载成功: %v", err)
	}
	if err := loaded.Verify(); err != nil {
		t.Fatalf("加载后再校验应通过: %v", err)
	}

	// 篡改路径1：改一个策略字段（allowed_hosts 加一条）——哈希必须失配。
	tampered := *loaded
	tampered.Profiles = map[string]PolicyProfile{}
	for k, v := range loaded.Profiles {
		tampered.Profiles[k] = v
	}
	bal := tampered.Profiles["balanced"]
	bal.AllowedHosts = []string{"example.org"}
	tampered.Profiles["balanced"] = bal
	if err := tampered.Verify(); err == nil {
		w1, _ := PolicySHA256(&tampered)
		t.Fatalf("篡改策略字段后校验必须失败（tampered 实算 %s，声明 %s，loaded 声明 %s）",
			w1, tampered.SHA256, loaded.SHA256)
	}

	// 篡改路径2：声明值换成垃圾——必须失配（而不是解析崩）。
	bad := *loaded
	bad.SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
	if err := bad.Verify(); err == nil || !strings.Contains(err.Error(), "哈希校验失败") {
		t.Fatalf("垃圾声明值应报哈希校验失败，实际 %v", err)
	}

	// 篡改路径3：声明值缺失——拒绝（空串不是「跳过校验」）。
	none := *loaded
	none.SHA256 = ""
	if err := none.Verify(); err == nil {
		t.Fatal("缺少自校验值必须拒绝加载")
	}

	// 规范哈希的确定性：同一内容两次计算字节一致（与 map 遍历序无关）。
	s1, err := PolicySHA256(loaded)
	if err != nil {
		t.Fatalf("实算哈希1: %v", err)
	}
	s2, err := PolicySHA256(loaded)
	if err != nil {
		t.Fatalf("实算哈希2: %v", err)
	}
	if s1 != s2 {
		t.Fatalf("规范哈希应确定（%s ≠ %s）", s1, s2)
	}
}

// TestPolicyTierForFullTable 映射全表：W0 §5.1 人工确认版逐行断言 + 未知组合
// 一律 Tier C 的 fail-closed 底座 + 全组合穷举（结果恒在 {A,B,C} 内）。
func TestPolicyTierForFullTable(t *testing.T) {
	// 类别字面量与 agent.TierCategory 的 String 值一一对应（跨包护栏见文件头）。
	cases := []struct {
		tier int
		cat  string
		want PolicyTier
		note string
	}{
		{1, "safe_read", TierA, "Tier1 只读清单直放"},
		{2, "scoped_write", TierA, "scope 内结构化写（条件已由判定器前置验证）"},
		{2, "proposal", TierA, "提议级写进隔离态"},
		{2, "egress_in_scope", TierB, "范围内出网是降档标注不是放行"},
		{3, "state_change", TierB, "非终态迁移交隔离裁决"},
		{3, "egress", TierB, "范围外出网按 allowed_hosts 硬边界裁决"},
		{3, "out_of_scope", TierC, "写范围外资产 → 人工"},
		{3, "adjudication", TierC, "裁决写 → 人工唯一裁决面"},
		{3, "scope_expansion", TierC, "扩权人工专属"},
		{3, "unlisted", TierC, "不在任何清单 → fail-closed 底座"},
	}
	for _, c := range cases {
		if got := TierFor(c.tier, c.cat); got != c.want {
			t.Fatalf("(%d,%s) 应为 %s，实际 %s（%s）", c.tier, c.cat, c.want, got, c.note)
		}
	}

	// fail-closed 底座：未知层级 / 未知类别 / 错配组合一律 C。
	for _, c := range []struct {
		tier int
		cat  string
	}{
		{0, "safe_read"}, {0, ""},
		{2, "safe_read"}, {1, "scoped_write"}, {1, "egress"},
		{3, "scoped_write"}, {2, "unlisted"}, {1, "proposal"},
		{3, "proposal"}, {2, "adjudication"},
		{99, "safe_read"}, {-1, "scoped_write"},
		{2, "totally_unknown"}, {3, ""},
	} {
		if got := TierFor(c.tier, c.cat); got != TierC {
			t.Fatalf("未知组合 (%d,%q) 必须 fail-closed 落 C，实际 %s", c.tier, c.cat, got)
		}
	}

	// 穷举护栏：全部类别 × 全层级，结果恒在 {A,B,C}（永不空、永不 panic）。
	allCats := []string{"safe_read", "scoped_write", "out_of_scope", "adjudication",
		"state_change", "egress", "egress_in_scope", "scope_expansion", "proposal", "unlisted"}
	legal := map[PolicyTier]bool{TierA: true, TierB: true, TierC: true}
	for _, tier := range []int{0, 1, 2, 3, 4} {
		for _, cat := range allCats {
			if got := TierFor(tier, cat); !legal[got] {
				t.Fatalf("穷举 (%d,%s) 得到非法档 %q", tier, cat, got)
			}
		}
	}

	// TierForVerdict：Tier2 未盖章 scope 落 B（显式收紧口径）；盖章后走基础映射。
	if got := TierForVerdict(2, "scoped_write", false); got != TierB {
		t.Fatalf("Tier2 未盖章 scope 应落 B，实际 %s", got)
	}
	if got := TierForVerdict(2, "scoped_write", true); got != TierA {
		t.Fatalf("Tier2 已盖章 scope 应落 A，实际 %s", got)
	}
	if got := TierForVerdict(2, "proposal", false); got != TierB {
		t.Fatalf("Tier2 proposal 未盖章同样落 B（显式收紧不区分类别），实际 %s", got)
	}
	if got := TierForVerdict(3, "unlisted", true); got != TierC {
		t.Fatalf("TierForVerdict 对 Tier3 不改判（仍 C），实际 %s", got)
	}
}

// TestPolicyFailClosedRejected fail_closed=false 拒绝加载——即使哈希自洽也拒
// （false 不是合法部署形态，铁律 1）。
func TestPolicyFailClosedRejected(t *testing.T) {
	p := validPolicyPack(t)
	p.FailClosed = false // 篡改总闸后再补一个「自洽」的哈希——仍必须拒。
	sha, err := PolicySHA256(p)
	if err != nil {
		t.Fatalf("计算哈希: %v", err)
	}
	p.SHA256 = sha
	if _, err := ReadPolicyPack(mustYAML(t, p)); err == nil {
		t.Fatal("fail_closed=false 必须拒绝加载")
	} else if !strings.Contains(err.Error(), "fail_closed=false") {
		t.Fatalf("错误应明示 fail_closed=false 被拒，实际 %v", err)
	}
}

// TestPolicyStructuralRejections 结构校验的 fail-closed 边角：缺档 / 坏正则 /
// 非法超时 / 未知版本，全部拒载。
func TestPolicyStructuralRejections(t *testing.T) {
	// 缺 aggressive 档。
	p := validPolicyPack(t)
	delete(p.Profiles, "aggressive")
	refreshSHA(t, p)
	if _, err := ReadPolicyPack(mustYAML(t, p)); err == nil || !strings.Contains(err.Error(), "缺少 aggressive") {
		t.Fatalf("缺档应拒载并点名缺哪档，实际 %v", err)
	}

	// 非法正则。
	p = validPolicyPack(t)
	st := p.Profiles["strict"]
	st.DeniedPathPatterns = []string{`rm\s+[unclosed`}
	p.Profiles["strict"] = st
	refreshSHA(t, p)
	if _, err := ReadPolicyPack(mustYAML(t, p)); err == nil || !strings.Contains(err.Error(), "非法正则") {
		t.Fatalf("坏正则应拒载，实际 %v", err)
	}

	// 超时归零（裁决立即失败或永不满超时，都不可接受）。
	p = validPolicyPack(t)
	st = p.Profiles["strict"]
	st.AdjudicatorTimeoutS = 0
	p.Profiles["strict"] = st
	refreshSHA(t, p)
	if _, err := ReadPolicyPack(mustYAML(t, p)); err == nil || !strings.Contains(err.Error(), "adjudicator_timeout_s") {
		t.Fatalf("非法超时应拒载，实际 %v", err)
	}

	// 未知版本。
	p = validPolicyPack(t)
	p.Version = 2
	refreshSHA(t, p)
	if _, err := ReadPolicyPack(mustYAML(t, p)); err == nil || !strings.Contains(err.Error(), "version") {
		t.Fatalf("未知版本应拒载，实际 %v", err)
	}

	// 文件不存在：LoadPolicyPack 报错（不是 panic、不是空包）。
	if _, err := LoadPolicyPack("/nonexistent/policy.yaml"); err == nil {
		t.Fatal("文件缺失应报错（调用方据此拒绝启动）")
	}
}

// TestPolicyTemplateVerifies 仓库模板钉住：config/policy.yaml 必须能加载、能过
// 哈希校验、三档齐全、卡面钉死参数正确。模板内容或哈希漂移 → 这里红（失败
// 信息会带实算哈希，照抄回填即可）。
func TestPolicyTemplateVerifies(t *testing.T) {
	data, err := os.ReadFile("../config/policy.yaml")
	if err != nil {
		t.Fatalf("读仓库模板: %v", err)
	}
	p, err := ReadPolicyPack(data)
	if err != nil {
		t.Fatalf("模板应加载成功（若为哈希失配，按错误信息里的实算值回填 policy_sha256）: %v", err)
	}
	if p.Version != 1 || !p.FailClosed {
		t.Fatalf("模板头两行纪律字段被改: version=%d fail_closed=%v", p.Version, p.FailClosed)
	}
	for _, name := range policyProfileNames {
		prof, ok := p.Profiles[name]
		if !ok {
			t.Fatalf("模板缺 %s 档", name)
		}
		if prof.AdjudicatorTimeoutS != 15 {
			t.Fatalf("卡面钉死：adjudicator_timeout_s 恒 15，%s 档实际 %d", name, prof.AdjudicatorTimeoutS)
		}
	}
	if got := p.Profiles["strict"].MaxActiveProbes; got != 8 {
		t.Fatalf("strict 档 max_active_probes 应为 8（模板草案值），实际 %d", got)
	}
	if len(p.Profiles["strict"].DeniedPathPatterns) == 0 {
		t.Fatal("strict 档应含破坏性/宿主敏感路径特征（第二道确认面）")
	}
	// 模板的 allowed_hosts 恒空（无预签名出网 ⇒ 出网全部落 B/C 的 strict 口径）。
	if len(p.Profiles["strict"].AllowedHosts) != 0 {
		t.Fatalf("模板 strict 档不应预签出网目的地，实际 %v", p.Profiles["strict"].AllowedHosts)
	}
}

// TestPolicySanitizeHost 归一化口径钉住（比对期与加载期同一函数，不漂移）。
func TestPolicySanitizeHost(t *testing.T) {
	cases := map[string]string{
		" example.org ":  "example.org",
		"HTTPS://X.COM/": "x.com",
		"http://a.b/c/":  "a.b/c",
		"":               "",
	}
	for in, want := range cases {
		if got := SanitizeHost(in); got != want {
			t.Fatalf("SanitizeHost(%q)=%q，应 %q", in, got, want)
		}
	}
}
