package agent

import (
	"bytes"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// 与 config 的 DSN 同理：进程环境里留着明文 API key，agent 一条 env / printenv
// 就能读走。读入时抹除，缓存保重复调用可用。
func TestEnvAPIKeysUnsetProcessEnv(t *testing.T) {
	envKeysRead = false
	anthKeyCached, oaiKeyCached = "", ""
	t.Cleanup(func() {
		envKeysRead = false
		anthKeyCached, oaiKeyCached = "", ""
	})

	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret-value")
	t.Setenv("OPENAI_API_KEY", "sk-oai-secret-value")

	anth, oai := envAPIKeys()
	if anth != "sk-ant-secret-value" || oai != "sk-oai-secret-value" {
		t.Fatalf("首次读取应拿到值，得到 %q %q", anth, oai)
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("OPENAI_API_KEY") != "" {
		t.Fatal("读入后 API key 仍留在进程环境里")
	}
	anth2, oai2 := envAPIKeys()
	if anth2 != anth || oai2 != oai {
		t.Fatalf("缓存未生效: %q %q", anth2, oai2)
	}

	out, err := exec.Command("sh", "-c", "printf '%s|%s' \"${ANTHROPIC_API_KEY:-EMPTY}\" \"${OPENAI_API_KEY:-EMPTY}\"").Output()
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "EMPTY|EMPTY" {
		t.Fatalf("子进程仍能看到 API key: %q", out)
	}
}

// resetEnvKeyCache 复位「只读一次并缓存」的状态，让每条用例从干净起点起跑。
// envKeysRead/anthKeyCached/oaiKeyCached 是包级缓存，跨用例会串味。
func resetEnvKeyCache(t *testing.T) {
	t.Helper()
	envKeysRead = false
	anthKeyCached, oaiKeyCached = "", ""
	t.Cleanup(func() {
		envKeysRead = false
		anthKeyCached, oaiKeyCached = "", ""
	})
}

// captureLog 把标准 logger 的输出接到内存缓冲，供「确实产生了可观测行为」的断言。
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

// writeKeyFile 写一个密钥文件并返回其路径。
func writeKeyFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("写密钥文件失败: %v", err)
	}
	return p
}

// 文件来源：ANTHROPIC_API_KEY_FILE / OPENAI_API_KEY_FILE 指向的文件是密钥来源。
// 读入即抹掉磁盘副本；进程环境里的同名明文变量被抹成空。
func TestEnvAPIKeysFromFile(t *testing.T) {
	resetEnvKeyCache(t)
	dir := t.TempDir()
	anthPath := writeKeyFile(t, dir, "anthropic_api_key", "  sk-ant-from-file\n")
	oaiPath := writeKeyFile(t, dir, "openai_api_key", "sk-oai-from-file\n")

	t.Setenv("ARTEX_LLM_PROVIDER", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY_FILE", anthPath)
	t.Setenv("OPENAI_API_KEY_FILE", oaiPath)

	cfg, ok := FromEnv()
	if !ok {
		t.Fatal("文件来源应解析出 Anthropic 密钥")
	}
	if cfg.APIKey != "sk-ant-from-file" {
		t.Fatal("应取密钥文件里的值（已 TrimSpace）")
	}
	if cfg.Provider() != "anthropic" {
		t.Fatalf("provider 应按密钥推断为 anthropic，得到 %q", cfg.Provider())
	}
	// 进程环境里的明文变量必须被抹掉。
	if os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("OPENAI_API_KEY") != "" {
		t.Fatal("读入后明文 API key 仍留在进程环境里")
	}
	// 两个来源都在第一次调用里解析完并缓存。
	anth, oai := envAPIKeys()
	if anth != "sk-ant-from-file" || oai != "sk-oai-from-file" {
		t.Fatal("两个 provider 的文件来源都应被解析并缓存")
	}
	// 读入即抹掉磁盘副本：可写文件应已被删除。
	if _, err := os.Stat(anthPath); !os.IsNotExist(err) {
		t.Fatalf("密钥文件读入后应被抹掉，stat err=%v", err)
	}
	if _, err := os.Stat(oaiPath); !os.IsNotExist(err) {
		t.Fatalf("密钥文件读入后应被抹掉，stat err=%v", err)
	}
}

// 文件与环境变量同时存在 → 文件值胜出；环境变量那份照旧被 scrub 掉。
func TestEnvAPIKeysFileWinsOverEnv(t *testing.T) {
	resetEnvKeyCache(t)
	dir := t.TempDir()
	p := writeKeyFile(t, dir, "anthropic_api_key", "sk-ant-from-file")

	t.Setenv("ARTEX_LLM_PROVIDER", "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-from-env")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY_FILE", p)
	t.Setenv("OPENAI_API_KEY_FILE", "")

	cfg, ok := FromEnv()
	if !ok {
		t.Fatal("应解析出密钥")
	}
	if cfg.APIKey != "sk-ant-from-file" {
		t.Fatal("文件来源应优先于环境变量")
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		t.Fatal("环境变量那份明文 key 应被 scrub 掉")
	}
}

// 回归护栏：两个 *_FILE 都没设、只有环境变量时，行为与改动前逐字一致。
func TestEnvAPIKeysEnvOnlyUnchanged(t *testing.T) {
	resetEnvKeyCache(t)
	t.Setenv("ARTEX_LLM_PROVIDER", "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret-value")
	t.Setenv("OPENAI_API_KEY", "sk-oai-secret-value")
	t.Setenv("ANTHROPIC_API_KEY_FILE", "")
	t.Setenv("OPENAI_API_KEY_FILE", "")

	cfg, ok := FromEnv()
	if !ok {
		t.Fatal("环境变量来源应解析出密钥")
	}
	if cfg.APIKey != "sk-ant-secret-value" {
		t.Fatal("应取环境变量里的值")
	}
	if cfg.Provider() != "anthropic" {
		t.Fatalf("provider 应按密钥推断为 anthropic，得到 %q", cfg.Provider())
	}
	if os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("OPENAI_API_KEY") != "" {
		t.Fatal("读入后明文 API key 仍留在进程环境里")
	}
	// 缓存语义不变：第二次调用不再读盘，值保持一致。
	anth, oai := envAPIKeys()
	if anth != "sk-ant-secret-value" || oai != "sk-oai-secret-value" {
		t.Fatal("缓存未生效")
	}
}

// *_FILE 指向不存在的路径：不 panic，FromEnv 视为无 key，并留下可观测日志
// （只含路径，不含任何密钥内容）。
func TestEnvAPIKeysFileMissingTolerated(t *testing.T) {
	resetEnvKeyCache(t)
	dir := t.TempDir()
	missing := filepath.Join(dir, "no-such-key")
	buf := captureLog(t)

	t.Setenv("ARTEX_LLM_PROVIDER", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY_FILE", missing)
	t.Setenv("OPENAI_API_KEY_FILE", "")

	cfg, ok := FromEnv()
	if ok {
		t.Fatal("密钥文件不存在时应视为无 key")
	}
	if cfg.APIKey != "" {
		t.Fatal("无 key 时不应带出任何密钥内容")
	}
	out := buf.String()
	if !strings.Contains(out, missing) {
		t.Fatalf("日志应包含失败路径 %q，实际日志：%s", missing, out)
	}
}

// 文件来源失败时按「该来源无 key」处理：既有部署靠环境变量供给的那条路仍能
// 起得来（向后兼容），且日志里不得出现密钥的值。
func TestEnvAPIKeysFileMissingFallsBackToEnv(t *testing.T) {
	resetEnvKeyCache(t)
	dir := t.TempDir()
	missing := filepath.Join(dir, "no-such-key")
	buf := captureLog(t)

	t.Setenv("ARTEX_LLM_PROVIDER", "")
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-env-secret")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY_FILE", missing)
	t.Setenv("OPENAI_API_KEY_FILE", "")

	cfg, ok := FromEnv()
	if !ok {
		t.Fatal("文件来源失败时应回落到环境变量来源")
	}
	if cfg.APIKey != "sk-ant-env-secret" {
		t.Fatal("回落时应取环境变量里的值")
	}
	out := buf.String()
	if !strings.Contains(out, missing) {
		t.Fatalf("日志应包含失败路径 %q，实际日志：%s", missing, out)
	}
	if strings.Contains(out, "sk-ant-env-secret") {
		t.Fatal("日志里不得出现密钥的值")
	}
}

// 文件内容为空：按该来源无 key 处理（不 panic、不 fatal），并留下只含路径的日志。
func TestEnvAPIKeysEmptyFileTreatedAsNoKey(t *testing.T) {
	resetEnvKeyCache(t)
	dir := t.TempDir()
	p := writeKeyFile(t, dir, "empty_api_key", "   \n")
	buf := captureLog(t)

	t.Setenv("ARTEX_LLM_PROVIDER", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY_FILE", p)
	t.Setenv("OPENAI_API_KEY_FILE", "")

	if _, ok := FromEnv(); ok {
		t.Fatal("密钥文件为空时应视为无 key")
	}
	out := buf.String()
	if !strings.Contains(out, p) {
		t.Fatalf("日志应包含文件路径 %q，实际日志：%s", p, out)
	}
}

// 只读挂载（docker compose 的 secret 是只读的）：清零与删除都必然失败。
// 那不是错误——密钥仍应可用，绝不能因此让启动失败。
func TestEnvAPIKeysReadOnlyFileStillUsable(t *testing.T) {
	resetEnvKeyCache(t)
	dir := t.TempDir()
	p := writeKeyFile(t, dir, "ro_api_key", "sk-ant-readonly")
	if err := os.Chmod(p, 0o400); err != nil {
		t.Fatalf("改权限失败: %v", err)
	}

	t.Setenv("ARTEX_LLM_PROVIDER", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY_FILE", p)
	t.Setenv("OPENAI_API_KEY_FILE", "")

	cfg, ok := FromEnv()
	if !ok {
		t.Fatal("只读密钥文件也应解析出密钥")
	}
	if cfg.APIKey != "sk-ant-readonly" {
		t.Fatal("应取只读密钥文件里的值")
	}
	// 抹不掉时，文件要么已被删、要么已被清零——不允许盘上留着明文。
	if b, err := os.ReadFile(p); err == nil && len(b) != 0 {
		t.Fatal("密钥文件既没被删除也没被清零")
	}
}

// ScrubSecretEnv 必须无条件抹掉明文 key：即使命中缓存（envAPIKeys 直接返回），
// 进程环境里也不能留明文。
func TestScrubSecretEnvUnsetsKeysUnconditionally(t *testing.T) {
	resetEnvKeyCache(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-scrub")
	t.Setenv("OPENAI_API_KEY", "sk-oai-scrub")
	t.Setenv("ANTHROPIC_API_KEY_FILE", "")
	t.Setenv("OPENAI_API_KEY_FILE", "")

	ScrubSecretEnv()
	if os.Getenv("ANTHROPIC_API_KEY") != "" || os.Getenv("OPENAI_API_KEY") != "" {
		t.Fatal("ScrubSecretEnv 后明文 key 不应留在进程环境里")
	}

	// 缓存命中路径：再塞一次明文，scrub 仍须抹掉。
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-scrub")
	ScrubSecretEnv()
	if os.Getenv("ANTHROPIC_API_KEY") != "" {
		t.Fatal("缓存命中时 ScrubSecretEnv 仍须抹掉明文 key")
	}
}
