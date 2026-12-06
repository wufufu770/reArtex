package agent

// K-05（0.15.231）idscan 匹配内核的单测：纯函数、四种字段的匹配规则、同产品
// 多命中聚合、输出与指纹表顺序无关、覆盖率 host 归一化。

import (
	"reflect"
	"slices"
	"testing"

	"github.com/Autumn-27/artex/db"
)

var idScanSigs = []db.IDScanSignature{
	{ID: 1, Product: "Kubernetes Dashboard", Field: db.IDScanFieldPageTitle, Pattern: "Kubernetes Dashboard", Confidence: "high"},
	{ID: 2, Product: "Swagger UI", Field: db.IDScanFieldPageTitle, Pattern: "Swagger UI", Confidence: "high"},
	{ID: 3, Product: "Jenkins", Field: db.IDScanFieldPageTitle, Pattern: "- Jenkins", Confidence: "medium"},
	{ID: 4, Product: "Apache Tomcat Manager", Field: db.IDScanFieldBuildPath, Pattern: "/manager/html", Confidence: "high"},
	{ID: 5, Product: "WordPress", Field: db.IDScanFieldBuildPath, Pattern: "/wp-login.php", Confidence: "high"},
	{ID: 6, Product: "WordPress", Field: db.IDScanFieldPageTitle, Pattern: "— WordPress", Confidence: "medium"},
	{ID: 7, Product: "Grafana（测试指纹）", Field: db.IDScanFieldFavicon, Pattern: "131942263", Confidence: "high"},
	{ID: 8, Product: "GitLab（测试指纹）", Field: db.IDScanFieldTechnologies, Pattern: "GitLab", Confidence: "high"},
}

func TestMatchIDScanSignatures(t *testing.T) {
	cases := []struct {
		name  string
		asset db.Asset
		want  []db.IDScanCandidate
	}{
		{
			name:  "标题子串，不分大小写",
			asset: db.Asset{ID: 11, PageTitle: "kubernetes dashboard"},
			want: []db.IDScanCandidate{{AssetID: 11, Product: "Kubernetes Dashboard", Confidence: "high",
				SignatureID: 1, MatchedOn: "page_title:Kubernetes Dashboard"}},
		},
		{
			name:  "favicon 等值",
			asset: db.Asset{ID: 12, FaviconMMH3: "131942263"},
			want: []db.IDScanCandidate{{AssetID: 12, Product: "Grafana（测试指纹）", Confidence: "high",
				SignatureID: 7, MatchedOn: "favicon_mmh3:131942263"}},
		},
		{
			name:  "favicon 不等不命中",
			asset: db.Asset{ID: 13, FaviconMMH3: "999"},
			want:  nil,
		},
		{
			name:  "技术栈任一元素等值",
			asset: db.Asset{ID: 14, Technologies: []string{"Nginx", "gitlab"}},
			want: []db.IDScanCandidate{{AssetID: 14, Product: "GitLab（测试指纹）", Confidence: "high",
				SignatureID: 8, MatchedOn: "technologies:GitLab"}},
		},
		{
			name:  "build_path 对 URL 子串",
			asset: db.Asset{ID: 15, URL: "http://10.0.0.5:8080/MANAGER/html?x=1"},
			want: []db.IDScanCandidate{{AssetID: 15, Product: "Apache Tomcat Manager", Confidence: "high",
				SignatureID: 4, MatchedOn: "build_path:/manager/html"}},
		},
		{
			name:  "同产品多命中聚合：置信度取最高，命中依据全列",
			asset: db.Asset{ID: 16, URL: "https://x.test/wp-login.php", PageTitle: "Log In ‹ X — WordPress"},
			want: []db.IDScanCandidate{{AssetID: 16, Product: "WordPress", Confidence: "high",
				SignatureID: 5, MatchedOn: "build_path:/wp-login.php; page_title:— WordPress"}},
		},
		{name: "空字段不匹配任何指纹", asset: db.Asset{ID: 18}, want: nil},
		{name: "标题相近但不子串不命中", asset: db.Asset{ID: 19, PageTitle: "Kubernetes"}, want: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := MatchIDScanSignatures(tc.asset, idScanSigs)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("候选不符:\n got=%+v\nwant=%+v", got, tc.want)
			}
		})
	}

	// 空指纹表：不命中。
	if got := MatchIDScanSignatures(db.Asset{ID: 20, PageTitle: "Kubernetes Dashboard"}, nil); got != nil {
		t.Fatalf("空指纹表不应产出候选: %+v", got)
	}

	// 多产品命中：产品名序；指纹表顺序变化不影响输出。
	multi := db.Asset{ID: 21, PageTitle: "Kubernetes Dashboard - Jenkins", URL: "http://h.test/manager/html"}
	got := MatchIDScanSignatures(multi, idScanSigs)
	products := make([]string, 0, len(got))
	for _, c := range got {
		products = append(products, c.Product)
	}
	if want := []string{"Apache Tomcat Manager", "Jenkins", "Kubernetes Dashboard"}; !slices.Equal(products, want) {
		t.Fatalf("多产品命中应按产品名序 %v: %v", want, products)
	}
	reversed := slices.Clone(idScanSigs)
	slices.Reverse(reversed)
	if !reflect.DeepEqual(got, MatchIDScanSignatures(multi, reversed)) {
		t.Fatal("输出不应随指纹表顺序漂移")
	}
	// 纯函数：不修改入参指纹表。
	if idScanSigs[0].ID != 1 || idScanSigs[0].Pattern != "Kubernetes Dashboard" {
		t.Fatalf("匹配不应修改入参: %+v", idScanSigs[0])
	}
}

func TestIDScanHostOf(t *testing.T) {
	cases := []struct {
		asset db.Asset
		want  string
	}{
		{db.Asset{Domain: " Console.Example.COM ", IP: "10.0.0.1", URL: "http://other.test/"}, "console.example.com"},
		// 域名/IP 带端口（其他入库路径的写法）与录制侧归一化到同一主机名。
		{db.Asset{Domain: "Host.Test:8443"}, "host.test"},
		{db.Asset{IP: "10.0.0.1:8080"}, "10.0.0.1"},
		{db.Asset{Domain: "[::1]:443"}, "::1"},
		{db.Asset{IP: "10.0.0.1", URL: "http://other.test/"}, "10.0.0.1"},
		{db.Asset{URL: "https://Host.Test:8443/x"}, "host.test"},
		{db.Asset{}, ""},
		{db.Asset{URL: "::bad url"}, ""},
	}
	for _, tc := range cases {
		if got := IDScanHostOf(tc.asset); got != tc.want {
			t.Fatalf("IDScanHostOf(%+v) = %q, want %q", tc.asset, got, tc.want)
		}
	}
}

func TestIDScanCoveredHosts(t *testing.T) {
	got := IDScanCoveredHosts([]string{"Example.com:8443", "10.0.0.1", "[::1]:80", "  ", "example.com"})
	want := map[string]bool{"example.com": true, "10.0.0.1": true, "::1": true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("归一化不符: got=%v want=%v", got, want)
	}
}
