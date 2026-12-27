package db

// W3E 导出完整性回归：发现导出超过 2000 条必须显式带 Truncated 标志；
// 资产树 20k 行与范围 id 的上限截断不得静默吞掉。

import (
	"fmt"
	"testing"
	"time"
)

// seedW3EFindings 用一条集合 Insert 快速造 n 条同批次发现，返回清理用的 vulnclass。
func seedW3EFindings(t *testing.T, d *DB, n int) string {
	t.Helper()
	vc := fmt.Sprintf("__w3e_export_%d__", time.Now().UnixNano())
	if _, err := d.Exec(`INSERT INTO findings(vulnclass, name, severity, summary, evidence, worker, asset_ids)
SELECT $1, 'finding ' || g, 'high', 'summary ' || g, '', 'w3e', '[]'::jsonb FROM generate_series(1, $2) g`,
		vc, n); err != nil {
		t.Fatalf("seed %d findings: %v", n, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM findings WHERE vulnclass=$1`, vc) })
	return vc
}

// TestW3EFindingExportTruncationFlag 钉住 ListFindingsForExportResult 的
// Truncated 语义：>2000 行截断并置位，<=2000 不置位。
func TestW3EFindingExportTruncationFlag(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	vc := seedW3EFindings(t, d, findingExportMaxRows+3)
	res, err := d.ListFindingsForExportResult(FindingFilter{VulnClass: vc}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Findings) != findingExportMaxRows {
		t.Fatalf("导出行数=%d，期望上限 %d", len(res.Findings), findingExportMaxRows)
	}
	if !res.Truncated {
		t.Fatal("超过 2000 条时 Truncated 必须为 true，不能静默截断")
	}
	// 兼容包装保持旧签名与行数不变。
	legacy, err := d.ListFindingsForExport(FindingFilter{VulnClass: vc}, nil)
	if err != nil || len(legacy) != findingExportMaxRows {
		t.Fatalf("兼容包装返回 (%d,%v)，期望 (%d,nil)", len(legacy), err, findingExportMaxRows)
	}

	smallVC := seedW3EFindings(t, d, 5)
	small, err := d.ListFindingsForExportResult(FindingFilter{VulnClass: smallVC}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(small.Findings) != 5 || small.Truncated {
		t.Fatalf("未超上限时不应截断: rows=%d truncated=%v", len(small.Findings), small.Truncated)
	}
}

// TestW3EFindingAssetCapsSurfaceTruncation 钉住 db/finding_assets.go 四处
// 20000 上限截断都以显式标志上抛，不再静默丢行。
func TestW3EFindingAssetCapsSurfaceTruncation(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		t.Skipf("postgres unavailable (%v) — skipping", err)
	}
	defer d.Close()

	// ① loadFindingAssetRows：>20000 个 id 被截断时返回 truncated=true。
	ids := make(map[int64]bool, findingAssetMaxRows+3)
	for i := int64(1); i <= findingAssetMaxRows+3; i++ {
		ids[900000000+i] = true
	}
	_, truncated, err := d.loadFindingAssetRows(ids)
	if err != nil || !truncated {
		t.Fatalf("loadFindingAssetRows 超 20k id 应显式截断: truncated=%v err=%v", truncated, err)
	}

	// ② loadAssetsByHost：宿主列表被截断时返回 truncated=true。
	want := missingHosts{services: make([]string, findingAssetMaxRows+3)}
	for i := range want.services {
		want.services[i] = fmt.Sprintf("cap-%d.example", i)
	}
	_, truncated, err = d.loadAssetsByHost(want, map[int64]*assetRow{})
	if err != nil || !truncated {
		t.Fatalf("loadAssetsByHost 超 20k 宿主应显式截断: truncated=%v err=%v", truncated, err)
	}

	// ③ attachCompanyNodes：企业 id 数超限返回 truncated=true。
	nodes := make(map[string]*FindingAssetNode, findingAssetMaxRows+3)
	for i := int64(1); i <= findingAssetMaxRows+3; i++ {
		key := "a:" + fmt.Sprint(i)
		nodes[key] = &FindingAssetNode{Key: key, Kind: "root_domain", CompanyID: 900000000 + i}
	}
	truncated, err = d.attachCompanyNodes(nodes, map[string]string{})
	if err != nil || !truncated {
		t.Fatalf("attachCompanyNodes 超 20k 企业应显式截断: truncated=%v err=%v", truncated, err)
	}

	// ④ capScopeAssetIDs：子树 id 超 20k 时置 assetTruncated，供导出面置 Truncated。
	big := make([]int64, findingAssetMaxRows+3)
	for i := range big {
		big[i] = int64(900000000 + i)
	}
	scoped := capScopeAssetIDs(FindingFilter{assetIDs: big})
	if !scoped.assetTruncated || len(scoped.assetIDs) != findingAssetMaxRows {
		t.Fatalf("capScopeAssetIDs 超 20k 子树 id 应置位并限幅: truncated=%v len=%d",
			scoped.assetTruncated, len(scoped.assetIDs))
	}
}
