package db

// K-05（0.15.231）idscan 数据层的测试：指纹校验（无来源不入库）、指纹 CRUD、内置
// 指纹首插优先、候选落库（upsert / 复核结论保留 / 未命中清理 / 资产消失）、候选
// 列表排序与过滤、复核单向迁移且不产生 finding。
//
// 夹具一律带唯一后缀并在结束时清行（同一次执行内各用例共享派生库）；涉及全表的
// 断言（分面计数、limit）只比对增量或对本用例的行取子序列。

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

type idScanFixture struct {
	suffix   string
	product  string
	assetIDs []int64
}

func newIDScanFixture(t *testing.T, d *DB) *idScanFixture {
	t.Helper()
	s := strconv.FormatInt(time.Now().UnixNano(), 10)
	f := &idScanFixture{suffix: s[len(s)-9:]}
	f.product = "K05-测试产品-" + f.suffix
	t.Cleanup(func() {
		// 候选引用资产：先删候选再删资产；指纹按本用例的产品名前缀清。
		_, _ = d.Exec(`DELETE FROM idscan_candidates WHERE asset_id = ANY($1::bigint[])`, f.assetIDs)
		_, _ = d.Exec(`DELETE FROM idscan_candidates WHERE product LIKE $1`, f.product+"%")
		_, _ = d.Exec(`DELETE FROM idscan_signatures WHERE product LIKE $1`, f.product+"%")
		_, _ = d.Exec(`DELETE FROM assets WHERE id = ANY($1::bigint[])`, f.assetIDs)
	})
	return f
}

// asset 造一个带标题的 HTTP 服务资产（标题只用于区分，不参与指纹匹配）。
func (f *idScanFixture) asset(t *testing.T, d *DB, host string) int64 {
	t.Helper()
	id, err := d.Assets().UpsertHTTPService(UpsertHTTPServiceReq{
		URL: "https://" + host + "/", PageTitle: "K05 页面 " + f.suffix,
	})
	if err != nil {
		t.Fatalf("造资产 %s: %v", host, err)
	}
	f.assetIDs = append(f.assetIDs, id)
	return id
}

func idScanFindSignature(t *testing.T, d *DB, id int64) *IDScanSignature {
	t.Helper()
	sigs, err := d.ListIDScanSignatures()
	if err != nil {
		t.Fatalf("读指纹: %v", err)
	}
	for _, s := range sigs {
		if s.ID == id {
			return s
		}
	}
	return nil
}

// rows 取本用例资产的候选，按资产 id 归并。
func (f *idScanFixture) rows(t *testing.T, d *DB) map[int64][]*IDScanCandidate {
	t.Helper()
	cands, err := d.ListIDScanCandidates("", 2000, false)
	if err != nil {
		t.Fatalf("读候选: %v", err)
	}
	mine := map[int64]bool{}
	for _, id := range f.assetIDs {
		mine[id] = true
	}
	out := map[int64][]*IDScanCandidate{}
	for _, c := range cands {
		if mine[c.AssetID] {
			out[c.AssetID] = append(out[c.AssetID], c)
		}
	}
	return out
}

func TestValidateIDScanSignature(t *testing.T) {
	valid := IDScanSignature{Product: "K05 产品", Field: IDScanFieldPageTitle, Pattern: "K05 控制台", Source: "https://example.invalid/k05"}
	cases := []struct {
		name    string
		mutate  func(*IDScanSignature)
		wantErr string // 错误文案须包含；空 = 应通过
		noSrc   bool   // 应回 ErrIDScanSourceRequired
	}{
		{"合规", func(s *IDScanSignature) {}, "", false},
		{"产品名为空", func(s *IDScanSignature) { s.Product = "  " }, "产品名不能为空", false},
		{"匹配值为空", func(s *IDScanSignature) { s.Pattern = "" }, "匹配值不能为空", false},
		{"字段不在枚举", func(s *IDScanSignature) { s.Field = "body_hash" }, "匹配字段只能是", false},
		{"置信度不在枚举", func(s *IDScanSignature) { s.Confidence = "certain" }, "置信度只能是", false},
		{"来源为空", func(s *IDScanSignature) { s.Source = "" }, "", true},
		{"来源只有空白", func(s *IDScanSignature) { s.Source = " \t " }, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := valid
			tc.mutate(&s)
			err := ValidateIDScanSignature(&s)
			if tc.wantErr == "" && !tc.noSrc {
				if err != nil {
					t.Fatalf("合规条目不应被拒: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("应被拒绝: %+v", s)
			}
			if tc.noSrc {
				if !errors.Is(err, ErrIDScanSourceRequired) {
					t.Fatalf("空来源应回 ErrIDScanSourceRequired: %v", err)
				}
			} else if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("错误不符: %v（应含 %q）", err, tc.wantErr)
			}
		})
	}

	// 就地规整：去空白、置信度小写、空置信度补 medium。
	s := IDScanSignature{Product: "  K05 产品 ", Field: " page_title ", Pattern: " K05 控制台 ", Confidence: " HIGH ", Source: " https://example.invalid/k05 "}
	if err := ValidateIDScanSignature(&s); err != nil {
		t.Fatalf("规整后应合规: %v", err)
	}
	if s.Product != "K05 产品" || s.Field != IDScanFieldPageTitle || s.Pattern != "K05 控制台" ||
		s.Confidence != IDScanConfidenceHigh || s.Source != "https://example.invalid/k05" {
		t.Fatalf("未就地规整: %+v", s)
	}
	s = IDScanSignature{Product: "K05 产品", Field: IDScanFieldTechnologies, Pattern: "GitLab", Source: "https://example.invalid/k05"}
	if err := ValidateIDScanSignature(&s); err != nil || s.Confidence != IDScanConfidenceMedium {
		t.Fatalf("空置信度应补 medium: conf=%q err=%v", s.Confidence, err)
	}
	for _, f := range []string{IDScanFieldFavicon, IDScanFieldTechnologies, IDScanFieldBuildPath} {
		s := IDScanSignature{Product: "K05 产品", Field: f, Pattern: "x", Source: "https://example.invalid/k05"}
		if err := ValidateIDScanSignature(&s); err != nil {
			t.Fatalf("字段 %s 应在枚举内: %v", f, err)
		}
	}
}

func TestIDScanSignatureCRUD(t *testing.T) {
	d := openTestDB(t)
	f := newIDScanFixture(t, d)

	sig := &IDScanSignature{Product: f.product, Field: IDScanFieldPageTitle, Pattern: " K05 控制台 ",
		Confidence: IDScanConfidenceHigh, Source: " https://example.invalid/k05/source "}
	id, err := d.SaveIDScanSignature(sig)
	if err != nil {
		t.Fatalf("存指纹: %v", err)
	}
	got := idScanFindSignature(t, d, id)
	if got == nil || got.Product != f.product || got.Field != IDScanFieldPageTitle || got.Pattern != "K05 控制台" ||
		got.Confidence != IDScanConfidenceHigh || got.Source != "https://example.invalid/k05/source" {
		t.Fatalf("回读不符: %+v", got)
	}

	// 同 (product, field, pattern) 再存 = 更新，不新增行。
	sig.Confidence = IDScanConfidenceLow
	id2, err := d.SaveIDScanSignature(sig)
	if err != nil || id2 != id {
		t.Fatalf("同键再存应回同一 id: id=%d id2=%d err=%v", id, id2, err)
	}
	if got := idScanFindSignature(t, d, id); got == nil || got.Confidence != IDScanConfidenceLow {
		t.Fatalf("更新未生效: %+v", got)
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM idscan_signatures WHERE product=$1`, f.product).Scan(&n); err != nil || n != 1 {
		t.Fatalf("同键不应产生第二行: n=%d err=%v", n, err)
	}

	// 带 id 改既有条目：按 id 更新——改匹配值不会变成新插一行、旧行残留。
	sig.ID = id
	sig.Pattern = "K05 改写后的匹配值"
	sig.Confidence = IDScanConfidenceMedium
	if id3, err := d.SaveIDScanSignature(sig); err != nil || id3 != id {
		t.Fatalf("带 id 保存应按 id 更新并回同一 id: id=%d id3=%d err=%v", id, id3, err)
	}
	if got := idScanFindSignature(t, d, id); got == nil || got.Pattern != "K05 改写后的匹配值" || got.Confidence != IDScanConfidenceMedium {
		t.Fatalf("按 id 更新未生效: %+v", got)
	}
	if err := d.QueryRow(`SELECT count(*) FROM idscan_signatures WHERE product=$1`, f.product).Scan(&n); err != nil || n != 1 {
		t.Fatalf("改匹配值不应新插一行: n=%d err=%v", n, err)
	}
	// 带 id 但来源被清空：同样拒绝，且不改库。
	stripped := *sig
	stripped.Source = ""
	if _, err := d.SaveIDScanSignature(&stripped); !errors.Is(err, ErrIDScanSourceRequired) {
		t.Fatalf("带 id 保存时空来源也应被拒绝: %v", err)
	}
	if got := idScanFindSignature(t, d, id); got == nil || got.Source != "https://example.invalid/k05/source" {
		t.Fatalf("被拒的保存不应改库: %+v", got)
	}
	// 带 id 改不存在的条目。
	ghost := *sig
	ghost.ID = id + 1_000_000
	if _, err := d.SaveIDScanSignature(&ghost); !errors.Is(err, ErrIDScanSignatureNotFound) {
		t.Fatalf("改不存在的指纹应回 ErrIDScanSignatureNotFound: %v", err)
	}

	// 无来源：拒绝，且不落库。
	bad := &IDScanSignature{Product: f.product + "-无来源", Field: IDScanFieldPageTitle, Pattern: "x", Source: "   "}
	if _, err := d.SaveIDScanSignature(bad); !errors.Is(err, ErrIDScanSourceRequired) {
		t.Fatalf("空来源应被拒绝入库: %v", err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM idscan_signatures WHERE product=$1`, f.product+"-无来源").Scan(&n); err != nil || n != 0 {
		t.Fatalf("被拒的指纹不应落库: n=%d err=%v", n, err)
	}

	// 删除。
	if err := d.DeleteIDScanSignature(id); err != nil {
		t.Fatalf("删指纹: %v", err)
	}
	if got := idScanFindSignature(t, d, id); got != nil {
		t.Fatalf("删除后仍能读到: %+v", got)
	}
	// 删不存在的行不报错（幂等）。
	if err := d.DeleteIDScanSignature(id); err != nil {
		t.Fatalf("重复删除应幂等: %v", err)
	}
}

func TestSeedIDScanSignaturesFirstInsertWins(t *testing.T) {
	d := openTestDB(t)
	builtins := BuiltinIDScanSignatures()
	if len(builtins) == 0 {
		t.Fatal("内置指纹不应为空")
	}
	// 内置条目自身逐条合规、逐条带来源（「来源不明不入库」对内置同样成立）。
	seen := map[string]bool{}
	for i := range builtins {
		if err := ValidateIDScanSignature(&builtins[i]); err != nil {
			t.Fatalf("内置指纹 %d 不合规: %v", i, err)
		}
		if !strings.HasPrefix(builtins[i].Source, "https://") {
			t.Fatalf("内置指纹 %d 来源应是可核实的出处: %q", i, builtins[i].Source)
		}
		key := builtins[i].Product + "|" + builtins[i].Field + "|" + builtins[i].Pattern
		if seen[key] {
			t.Fatalf("内置指纹重复: %s", key)
		}
		seen[key] = true
	}
	if _, err := d.SeedIDScanSignatures(); err != nil {
		t.Fatalf("内置指纹入库: %v", err)
	}
	// 全表每一条指纹都带来源（表里若有来源为空的行=有旁路写入口）。
	var noSource int
	if err := d.QueryRow(`SELECT count(*) FROM idscan_signatures WHERE source=''`).Scan(&noSource); err != nil || noSource != 0 {
		t.Fatalf("指纹库不应有来源为空的行: n=%d err=%v", noSource, err)
	}

	// 挑第一条内置做 operator 改写：首插优先，改写不被下次 seed 覆盖。
	v := builtins[0]
	id, err := d.SaveIDScanSignature(&IDScanSignature{Product: v.Product, Field: v.Field, Pattern: v.Pattern,
		Confidence: IDScanConfidenceLow, Source: "K05 测试改写"})
	if err != nil {
		t.Fatalf("改写内置指纹: %v", err)
	}
	t.Cleanup(func() { // 用例结束把内置条目还原
		_, _ = d.Exec(`DELETE FROM idscan_signatures WHERE id=$1`, id)
		_, _ = d.SeedIDScanSignatures()
	})
	n, err := d.SeedIDScanSignatures()
	if err != nil || n != 0 {
		t.Fatalf("全部已存在时 seed 不应再插入: n=%d err=%v", n, err)
	}
	if got := idScanFindSignature(t, d, id); got == nil || got.Confidence != IDScanConfidenceLow || got.Source != "K05 测试改写" {
		t.Fatalf("operator 改写不应被 seed 覆盖: %+v", got)
	}

	// 删掉后 seed 把内置条目补回。
	if err := d.DeleteIDScanSignature(id); err != nil {
		t.Fatalf("删内置指纹: %v", err)
	}
	if n, err := d.SeedIDScanSignatures(); err != nil || n != 1 {
		t.Fatalf("缺一条时应补回且只补一条: n=%d err=%v", n, err)
	}
	var restored IDScanSignature
	if err := d.QueryRow(`SELECT id, product, field, pattern, confidence, source FROM idscan_signatures
WHERE product=$1 AND field=$2 AND pattern=$3`, v.Product, v.Field, v.Pattern).
		Scan(&restored.ID, &restored.Product, &restored.Field, &restored.Pattern, &restored.Confidence, &restored.Source); err != nil {
		t.Fatalf("读补回的内置指纹: %v", err)
	}
	if restored.Confidence != v.Confidence || restored.Source != v.Source {
		t.Fatalf("补回的应是内置内容: %+v", restored)
	}
}

func TestApplyIDScanCandidates(t *testing.T) {
	d := openTestDB(t)
	f := newIDScanFixture(t, d)
	a1 := f.asset(t, d, "k05-"+f.suffix+"-a.example.com")
	a2 := f.asset(t, d, "k05-"+f.suffix+"-b.example.com")

	// 首轮：两资产各一候选。
	n, err := d.ApplyIDScanCandidates([]*IDScanCandidate{
		{AssetID: a1, Product: f.product, Confidence: IDScanConfidenceHigh, MatchedOn: "page_title:x", SignatureID: 7},
		{AssetID: a2, Product: f.product, Confidence: IDScanConfidenceHigh, HasTraffic: true},
	})
	if err != nil || n != 2 {
		t.Fatalf("首轮落库: n=%d err=%v", n, err)
	}
	first := f.rows(t, d)
	if len(first) != 2 || len(first[a1]) != 1 || len(first[a2]) != 1 {
		t.Fatalf("首轮应恰有 2 条候选: %+v", first)
	}
	c1, c2 := first[a1][0], first[a2][0]
	if c1.Status != IDScanStatusPending || c2.Status != IDScanStatusPending || c1.ReviewedAt != nil || c2.ReviewedAt != nil {
		t.Fatalf("新候选应为未复核: %+v %+v", c1, c2)
	}
	if c1.HasTraffic || !c2.HasTraffic || c1.MatchedOn != "page_title:x" || c1.SignatureID != 7 {
		t.Fatalf("首轮字段不符: %+v", c1)
	}
	if c1.Asset == nil || !strings.HasPrefix(c1.Asset.URL, "https://k05-"+f.suffix+"-a.example.com") ||
		c1.Asset.Domain != "k05-"+f.suffix+"-a.example.com" || c1.Asset.Type == "" {
		t.Fatalf("候选应联表带出资产摘要: %+v", c1.Asset)
	}

	// 复核 a2 → confirmed。
	if err := d.ReviewIDScanCandidate(c2.ID, IDScanStatusConfirmed); err != nil {
		t.Fatalf("复核: %v", err)
	}

	// 第二轮：a1 仍命中（流量状态变了），a2 未命中。
	time.Sleep(2 * time.Millisecond) // updated_at = now()：保证与 created_at 可区分
	n, err = d.ApplyIDScanCandidates([]*IDScanCandidate{
		{AssetID: a1, Product: f.product, Confidence: IDScanConfidenceHigh, HasTraffic: true, MatchedOn: "page_title:y"},
	})
	if err != nil || n != 1 {
		t.Fatalf("第二轮落库: n=%d err=%v", n, err)
	}
	second := f.rows(t, d)
	if len(second[a1]) != 1 || len(second[a2]) != 1 {
		t.Fatalf("第二轮后两行都应在（命中的 upsert、复核过的保留）: %+v", second)
	}
	if r := second[a1][0]; r.ID != c1.ID || r.Status != IDScanStatusPending || !r.HasTraffic || r.MatchedOn != "page_title:y" ||
		!r.UpdatedAt.After(r.CreatedAt) {
		t.Fatalf("命中行应原行更新而非删了重插: %+v", r)
	}
	if r := second[a2][0]; r.ID != c2.ID || r.Status != IDScanStatusConfirmed || r.ReviewedAt == nil || !r.HasTraffic {
		t.Fatalf("未再命中的已复核候选应原样保留: %+v", r)
	}

	// 第三轮：a2 冒出一个未复核候选，随后未命中 → 被清理；已复核的邻居不受影响。
	if _, err := d.ApplyIDScanCandidates([]*IDScanCandidate{
		{AssetID: a1, Product: f.product, Confidence: IDScanConfidenceHigh, HasTraffic: true},
		{AssetID: a2, Product: f.product + "-临时", Confidence: IDScanConfidenceLow},
	}); err != nil {
		t.Fatalf("第三轮落库: %v", err)
	}
	if got := f.rows(t, d); len(got[a2]) != 2 {
		t.Fatalf("第三轮 a2 应有 2 条候选: %+v", got[a2])
	}
	if _, err := d.ApplyIDScanCandidates([]*IDScanCandidate{
		{AssetID: a1, Product: f.product, Confidence: IDScanConfidenceHigh, HasTraffic: true},
	}); err != nil {
		t.Fatalf("第四轮落库: %v", err)
	}
	third := f.rows(t, d)
	if len(third[a2]) != 1 || third[a2][0].Status != IDScanStatusConfirmed {
		t.Fatalf("未复核且未再命中的候选应被清理，已复核的保留: %+v", third[a2])
	}

	// 空结果一轮（非 nil 空切片）：pending 全清，复核过的留着。
	if n, err := d.ApplyIDScanCandidates([]*IDScanCandidate{}); err != nil || n != 0 {
		t.Fatalf("空结果一轮: n=%d err=%v", n, err)
	}
	if got := f.rows(t, d); len(got[a1]) != 0 || len(got[a2]) != 1 || got[a2][0].Status != IDScanStatusConfirmed {
		t.Fatalf("空结果应清掉全部 pending、保留已复核: %+v", got)
	}

	// 资产消失：其候选（含已复核的）不再有意义，下一轮一并清。
	if _, err := d.Exec(`DELETE FROM assets WHERE id=$1`, a2); err != nil {
		t.Fatalf("删资产: %v", err)
	}
	if _, err := d.ApplyIDScanCandidates([]*IDScanCandidate{}); err != nil {
		t.Fatalf("资产消失后的落库: %v", err)
	}
	if got := f.rows(t, d); len(got[a2]) != 0 {
		t.Fatalf("资产已不存在的候选应被清理: %+v", got[a2])
	}
}

func TestListIDScanCandidates(t *testing.T) {
	d := openTestDB(t)
	f := newIDScanFixture(t, d)
	a1 := f.asset(t, d, "k05-"+f.suffix+"-a.example.com")
	a2 := f.asset(t, d, "k05-"+f.suffix+"-b.example.com")

	before, err := d.CountIDScanCandidates()
	if err != nil {
		t.Fatalf("分面计数: %v", err)
	}
	// 四条候选：无流量在前、置信度高的在前。
	prod := map[string]string{
		"高无流量": f.product + "-高无流量", "中无流量": f.product + "-中无流量",
		"低无流量": f.product + "-低无流量", "高有流量": f.product + "-高有流量",
	}
	if _, err := d.ApplyIDScanCandidates([]*IDScanCandidate{
		{AssetID: a1, Product: prod["高无流量"], Confidence: IDScanConfidenceHigh},
		{AssetID: a2, Product: prod["中无流量"], Confidence: IDScanConfidenceMedium},
		{AssetID: a1, Product: prod["低无流量"], Confidence: IDScanConfidenceLow},
		{AssetID: a2, Product: prod["高有流量"], Confidence: IDScanConfidenceHigh, HasTraffic: true},
	}); err != nil {
		t.Fatalf("落候选: %v", err)
	}
	byProduct := map[string]*IDScanCandidate{}
	for _, list := range f.rows(t, d) {
		for _, c := range list {
			byProduct[c.Product] = c
		}
	}
	if err := d.ReviewIDScanCandidate(byProduct[prod["中无流量"]].ID, IDScanStatusConfirmed); err != nil {
		t.Fatalf("复核 confirmed: %v", err)
	}
	if err := d.ReviewIDScanCandidate(byProduct[prod["低无流量"]].ID, IDScanStatusFalsePositive); err != nil {
		t.Fatalf("复核 false_positive: %v", err)
	}

	// order 取本用例行的产品名子序列（表里还有别的用例的行）。
	order := func(status string, onlyNoTraffic bool, limit int) []string {
		cands, err := d.ListIDScanCandidates(status, limit, onlyNoTraffic)
		if err != nil {
			t.Fatalf("读候选 status=%q no_traffic=%v: %v", status, onlyNoTraffic, err)
		}
		out := []string{}
		for _, c := range cands {
			if strings.HasPrefix(c.Product, f.product+"-") {
				out = append(out, strings.TrimPrefix(c.Product, f.product+"-"))
			}
		}
		return out
	}
	eq := func(name string, got, want []string) {
		t.Helper()
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("%s: got=%v want=%v", name, got, want)
		}
	}
	// has_traffic ASC → 置信度序 → id DESC。
	eq("全部", order("", false, 2000), []string{"高无流量", "中无流量", "低无流量", "高有流量"})
	eq("pending", order(IDScanStatusPending, false, 2000), []string{"高无流量", "高有流量"})
	eq("confirmed", order(IDScanStatusConfirmed, false, 2000), []string{"中无流量"})
	eq("false_positive", order(IDScanStatusFalsePositive, false, 2000), []string{"低无流量"})
	eq("只看无流量", order("", true, 2000), []string{"高无流量", "中无流量", "低无流量"})
	eq("pending 且无流量", order(IDScanStatusPending, true, 2000), []string{"高无流量"})
	// limit 生效（表非空）。
	if cands, _ := d.ListIDScanCandidates("", 1, false); len(cands) != 1 {
		t.Fatalf("limit=1 应恰回 1 行: %d", len(cands))
	}

	after, err := d.CountIDScanCandidates()
	if err != nil {
		t.Fatalf("分面计数: %v", err)
	}
	if dp, dc, df, dn := after.Pending-before.Pending, after.Confirmed-before.Confirmed,
		after.FalsePositive-before.FalsePositive, after.NoTraffic-before.NoTraffic; dp != 2 || dc != 1 || df != 1 || dn != 1 {
		t.Fatalf("分面计数增量不符: pending+%d confirmed+%d false_positive+%d no_traffic+%d", dp, dc, df, dn)
	}

	// 资产已不存在的候选行（两轮扫描之间才会出现）：列表不崩，资产摘要为空。
	if _, err := d.Exec(`INSERT INTO idscan_candidates(asset_id, product, confidence) VALUES ($1, $2, 'medium')`,
		-987654321, f.product+"-孤儿"); err != nil {
		t.Fatalf("造孤儿候选: %v", err)
	}
	var orphan *IDScanCandidate
	all, err := d.ListIDScanCandidates("", 2000, false)
	if err != nil {
		t.Fatalf("读候选: %v", err)
	}
	for _, c := range all {
		if c.Product == f.product+"-孤儿" {
			orphan = c
			if c.Asset != nil {
				t.Fatalf("资产不存在时不应带出摘要: %+v", c.Asset)
			}
		}
	}
	if orphan == nil {
		t.Fatal("孤儿候选应能被列出（LEFT JOIN 不丢行）")
	}
}

func TestReviewIDScanCandidate(t *testing.T) {
	d := openTestDB(t)
	f := newIDScanFixture(t, d)
	a1 := f.asset(t, d, "k05-"+f.suffix+"-a.example.com")
	if _, err := d.ApplyIDScanCandidates([]*IDScanCandidate{
		{AssetID: a1, Product: f.product, Confidence: IDScanConfidenceHigh},
		{AssetID: a1, Product: f.product + "-二", Confidence: IDScanConfidenceLow},
	}); err != nil {
		t.Fatalf("落候选: %v", err)
	}
	first := f.rows(t, d)[a1]
	if len(first) != 2 {
		t.Fatalf("应有 2 条候选: %+v", first)
	}
	c1, c2 := first[0], first[1]

	var findingsBefore int
	if err := d.QueryRow(`SELECT count(*) FROM findings`).Scan(&findingsBefore); err != nil {
		t.Fatalf("数 findings: %v", err)
	}

	// 目标状态不在枚举：拒绝，不动库。
	if err := d.ReviewIDScanCandidate(c1.ID, "pending"); err == nil {
		t.Fatal("复核成 pending 应被拒绝")
	}
	if err := d.ReviewIDScanCandidate(c1.ID, ""); err == nil {
		t.Fatal("空状态应被拒绝")
	}
	if err := d.ReviewIDScanCandidate(-1, IDScanStatusConfirmed); !errors.Is(err, ErrIDScanAlreadyReviewed) {
		t.Fatalf("不存在的候选应回 ErrIDScanAlreadyReviewed: %v", err)
	}

	// 按 id 读：复核前 pending；不存在的回 nil。
	if got, err := d.GetIDScanCandidate(c1.ID); err != nil || got == nil || got.Status != IDScanStatusPending || got.Asset != nil {
		t.Fatalf("按 id 读候选不符: %+v err=%v", got, err)
	}
	if got, err := d.GetIDScanCandidate(-1); err != nil || got != nil {
		t.Fatalf("不存在的候选应回 nil: %+v err=%v", got, err)
	}

	// pending → confirmed（一次）。
	if err := d.ReviewIDScanCandidate(c1.ID, IDScanStatusConfirmed); err != nil {
		t.Fatalf("复核 confirmed: %v", err)
	}
	got := f.rows(t, d)[a1]
	if len(got) != 2 {
		t.Fatalf("复核后仍应有 2 条候选: %+v", got)
	}
	var reviewed *IDScanCandidate
	for _, c := range got {
		if c.ID == c1.ID {
			reviewed = c
		}
	}
	if reviewed == nil || reviewed.Status != IDScanStatusConfirmed || reviewed.ReviewedAt == nil || reviewed.Product != f.product {
		t.Fatalf("复核后状态不符: %+v", reviewed)
	}

	// 单向：已复核的不能再改（哪怕换个目标状态）。
	if err := d.ReviewIDScanCandidate(c1.ID, IDScanStatusFalsePositive); !errors.Is(err, ErrIDScanAlreadyReviewed) {
		t.Fatalf("二次复核应回 ErrIDScanAlreadyReviewed: %v", err)
	}
	if err := d.ReviewIDScanCandidate(c1.ID, IDScanStatusConfirmed); !errors.Is(err, ErrIDScanAlreadyReviewed) {
		t.Fatalf("重复确认应回 ErrIDScanAlreadyReviewed: %v", err)
	}
	// 另一条 → false_positive。
	if err := d.ReviewIDScanCandidate(c2.ID, IDScanStatusFalsePositive); err != nil {
		t.Fatalf("复核 false_positive: %v", err)
	}

	var findingsAfter int
	if err := d.QueryRow(`SELECT count(*) FROM findings`).Scan(&findingsAfter); err != nil {
		t.Fatalf("数 findings: %v", err)
	}
	if findingsAfter != findingsBefore {
		t.Fatalf("复核不得产生 finding: before=%d after=%d", findingsBefore, findingsAfter)
	}
	for _, c := range f.rows(t, d)[a1] {
		switch c.ID {
		case c1.ID:
			if c.Status != IDScanStatusConfirmed {
				t.Fatalf("二改不应生效: %+v", c)
			}
		case c2.ID:
			if c.Status != IDScanStatusFalsePositive || c.ReviewedAt == nil {
				t.Fatalf("误报复核状态不符: %+v", c)
			}
		}
	}
}

func TestListIDScanAssets(t *testing.T) {
	d := openTestDB(t)
	f := newIDScanFixture(t, d)
	a1 := f.asset(t, d, "k05-"+f.suffix+"-a.example.com")
	assets, err := d.ListIDScanAssets()
	if err != nil {
		t.Fatalf("读可匹配资产: %v", err)
	}
	var mine *Asset
	for _, a := range assets {
		if a.ID == a1 {
			mine = a
		}
		// 每一行都至少有一个可匹配字段非空（否则等于白读）。
		if a.FaviconMMH3 == "" && a.PageTitle == "" && a.URL == "" && len(a.Technologies) == 0 {
			t.Fatalf("无可匹配字段的资产不应被读出: %+v", a)
		}
	}
	if mine == nil || !strings.HasPrefix(mine.URL, "https://k05-"+f.suffix+"-a.example.com") ||
		mine.PageTitle != "K05 页面 "+f.suffix || mine.Domain != "k05-"+f.suffix+"-a.example.com" {
		t.Fatalf("夹具资产应被读出且字段完整: %+v", mine)
	}
}
