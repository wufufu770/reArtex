package pathguard

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Step3 九轮 A 分片 P2（A9-P2，Tier-0，需 A-16）：secretRoots 混有文件型秘密
// （/app/jwt.key、/app/.env、/app/config.json、/app/data/config.json），
// SearchFilterHitsSecretDir 曾整体当目录枚举，os.ReadDir 对文件 ENOTDIR 后
// fail-closed=true，误拒 Grep {"path":"/app","glob":"*.go"} 等宽根良性检索。
// 目录枚举只保留目录型秘密；文件型秘密仍由 path+glob 组合层严格覆盖。
func TestStep3_9SecretFilesNotEnumeratedAsDirs(t *testing.T) {
	base := t.TempDir()
	appDir := filepath.Join(base, "app")
	caDir := filepath.Join(appDir, "data", "traffic", "_ca")
	if err := os.MkdirAll(caDir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := []string{
		filepath.Join(appDir, "jwt.key"),
		filepath.Join(appDir, ".env"),
		filepath.Join(appDir, "config.json"),
		filepath.Join(appDir, "data", "config.json"),
		filepath.Join(caDir, "ca.pem"),
	}
	for _, f := range files {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	withSecretRoots(t, files[0], files[1], files[2], files[3], caDir)

	if SearchFilterHitsSecretDir(appDir, []string{"*.go"}) {
		t.Fatal("文件型秘密条目被当目录枚举，*.go 宽根良性检索误拒")
	}
	if !SearchFilterHitsSecretDir(appDir, []string{"*.pem"}) {
		t.Fatal("目录型秘密 _ca 下的真实文件名仍须被过滤位命中")
	}

	raw, _ := json.Marshal(map[string]string{"path": appDir, "glob": "*.go", "pattern": "x"})
	if err := Check("Grep", raw, ""); err != nil {
		t.Fatalf("宽根 *.go 检索不应被文件型秘密误拒: %v", err)
	}
	// 文件型秘密与目录型秘密的拒绝面均不得放宽。
	for _, g := range []string{"jwt.key", ".env", "config.json", "*.pem"} {
		raw, _ := json.Marshal(map[string]string{"path": appDir, "glob": g, "pattern": "x"})
		if err := Check("Grep", raw, ""); err == nil {
			t.Fatalf("秘密组合不得放行: glob=%q", g)
		}
	}
}

func TestStep3_9AppRootAndSlashRoot(t *testing.T) {
	// 生产 secretRoots 口径：宽根 /app + *.go 不再因文件型秘密 ENOTDIR 误拒。
	if SearchFilterHitsSecretDir("/app", []string{"*.go"}) {
		t.Fatal("生产 secretRoots 中的文件型秘密不得触发目录枚举误拒")
	}
	for _, tc := range []struct {
		glob     string
		wantDeny bool
	}{
		{"*.go", false},
		{"jwt.key", true},
	} {
		raw, _ := json.Marshal(map[string]string{"path": "/app", "glob": tc.glob, "pattern": "x"})
		err := Check("Grep", raw, "")
		if tc.wantDeny && err == nil {
			t.Fatalf(`{"path":"/app","glob":%q} 组合仍须命中秘密`, tc.glob)
		}
		if !tc.wantDeny && err != nil {
			t.Fatalf(`{"path":"/app","glob":%q} 宽根良性检索被误拒: %v`, tc.glob, err)
		}
	}

	// 根 "/" 无条件拒绝，与文件型秘密枚举收窄无关。
	for _, glob := range []string{"*.go", "jwt.key"} {
		raw, _ := json.Marshal(map[string]string{"path": "/", "glob": glob, "pattern": "x"})
		if err := Check("Grep", raw, ""); err == nil {
			t.Fatalf("根 / 递归搜索不得放行: glob=%q", glob)
		}
	}
	if err := denyReason("/", false); err == nil {
		t.Fatal("denyReason 对根 / 应无条件拒绝")
	}
	if err := checkRecursiveSearchRoot("Grep", map[string]any{"path": "/", "glob": "*.go"}, ""); err == nil {
		t.Fatal("checkRecursiveSearchRoot 对根 / 应无条件拒绝")
	}
}
