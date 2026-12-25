package report

import (
	"strings"
	"testing"
)

// TestDocxI18nComplete 钉三语字典键集完全一致，且无空值（缺省回退简体的兜底
// 不能掩盖漏译：任何一语漏键都会让交付稿出现混杂语言）。
func TestDocxI18nComplete(t *testing.T) {
	locales := SupportedDocxLocales()
	if len(locales) != 3 {
		t.Fatalf("应支持三语，得到 %v", locales)
	}
	base := docxDictionaries[LocaleZHCN]
	if len(base) < 50 {
		t.Fatalf("简体字典键数异常（%d）", len(base))
	}
	for _, loc := range locales {
		d, ok := docxDictionaries[loc]
		if !ok {
			t.Fatalf("缺语言字典 %s", loc)
		}
		for k, v := range base {
			got, ok := d[k]
			// en-US 的 "Page N of M" 结构没有页脚后缀，允许该键为空串。
			allowEmpty := k == "footer.after_pages" && got == ""
			if (!ok || strings.TrimSpace(got) == "") && !allowEmpty {
				t.Errorf("%s 缺键或空值: %s", loc, k)
				continue
			}
			if strings.TrimSpace(v) == "" {
				t.Errorf("%s 基准键为空: %s", loc, k)
			}
		}
		if len(d) != len(base) {
			t.Errorf("%s 键数 %d != 简体 %d（多余键或漏键）", loc, len(d), len(base))
		}
	}
	// 章节/表头/严重度/CVSS/页眉页脚五大类必须都在键集里。
	for _, k := range []string{
		"chapter.toc", "chapter.overview", "chapter.findings",
		"table.severity", "table.count", "table.summary",
		"severity.critical", "severity.high", "severity.medium", "severity.low", "severity.info",
		"cvss.version", "cvss.score", "cvss.vector",
		"header.report", "footer.before_page", "footer.between_pages", "footer.after_pages",
	} {
		if _, ok := base[k]; !ok {
			t.Errorf("缺少必需键 %s", k)
		}
	}
}

func TestDocxI18nLabelsAndFallback(t *testing.T) {
	if got := DocxLabel("zh-TW", "chapter.toc"); got != "目錄" {
		t.Fatalf("繁体目录: %q", got)
	}
	if got := DocxLabel("en-US", "chapter.toc"); got != "Table of Contents" {
		t.Fatalf("英文目录: %q", got)
	}
	if got := DocxLabel("fr-FR", "chapter.toc"); got != "目录" {
		t.Fatalf("未知语言应回退简体: %q", got)
	}
	if got := DocxLabel("zh-CN", "no.such.key"); got != "no.such.key" {
		t.Fatalf("未知键应回退键名（fail-visible）: %q", got)
	}
	if got := NormalizeDocxLocale("zh_hant"); got != LocaleZHTW {
		t.Fatalf("繁体别名: %q", got)
	}
	if got := NormalizeDocxLocale("EN_us"); got != LocaleENUS {
		t.Fatalf("英文别名: %q", got)
	}
	for sev, want := range map[string]string{
		"critical": "Critical", "high": "High", "medium": "Medium", "low": "Low", "info": "Info",
	} {
		if got := DocxSeverity("en-US", sev); got != want {
			t.Errorf("英文严重度 %s = %q, want %q", sev, got, want)
		}
	}
	if got := DocxSeverity("zh-TW", "info"); got != "資訊" {
		t.Fatalf("繁体 info: %q", got)
	}
	if got := DocxSeverity("en-US", "weird"); got != "weird" {
		t.Fatalf("未知严重度应原样返回: %q", got)
	}
	pre, mid, post := DocxFooterParts("en-US")
	if pre != "Page " || mid != " of " || post != "" {
		t.Fatalf("英文页脚组成部分: %q %q %q", pre, mid, post)
	}
}
