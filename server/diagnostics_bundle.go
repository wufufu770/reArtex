package server

// 脱敏诊断包（0.15.43，#8 收尾件）：GET /api/diagnostics/bundle 打包一份
// 排障 zip——版本/任务统计/SoD 裁决摘要/最近活动摘要，全部文本过敏感面
// （sodpolicy.SensitiveHit，命中整段打码——诊断包宁可保守）。绝不包含：
// 凭据/令牌、payload 原文、活动 detail blob、LLM 配置密钥位。
//
// 用途：远程部署排障（交接文档流程里「把现场状态带回开发」的确定性载体），
// 替代手工截图/复制粘贴的不完整描述。

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// zipBuffer 是诊断包的内存 zip 载体（单次响应写完即弃）。
type zipBuffer struct{ buf bytes.Buffer }

func newZipBuffer() *zipBuffer                   { return &zipBuffer{} }
func (z *zipBuffer) Write(p []byte) (int, error) { return z.buf.Write(p) }
func (z *zipBuffer) bytes() []byte               { return z.buf.Bytes() }

// diagnosticsSettingsSafeKeys 是诊断包里允许出现的 settings 键白名单
// （布尔位/数值/非凭据 URL——与 settings GET 回显同一纪律：密钥类永不出）。
var diagnosticsSettingsSafeKeys = []string{
	"amber_enabled", "notify_enabled", "notify_digest_interval_min",
	"web_search_backend", "feishu_bridge_url", "wecom_webhook_set",
}

// registerDiagnosticsRoutes 注册诊断包端点（0.15.43）。
func (s *Server) registerDiagnosticsRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/diagnostics/bundle", s.diagnosticsBundle)
}

// redactText 是诊断包的统一脱敏口：命中敏感面整段打码（宁可保守）。
// 打码文本【不回显命中片段】——片段本身就是敏感特征（如 id_rsa），回显即泄漏。
func redactText(s string) string {
	if s == "" {
		return ""
	}
	if sodpolicy.SensitiveHit([]byte(s)) != "" {
		return "[已脱敏：命中敏感面]"
	}
	return s
}

func (s *Server) diagnosticsBundle(w http.ResponseWriter, r *http.Request) {
	// F-06 验收·限流：诊断包要扫全库状态，1 分钟窗口防连点拖库。
	if !s.diagLimit.allow(time.Minute) {
		writeErr(w, http.StatusTooManyRequests, "诊断包 1 分钟内一份，请稍后再取")
		return
	}
	body, err := s.buildDiagnosticsBundle()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// 文件名由包内容摘要派生，不引入墙钟时间（同批事实两次下载字节一致）。
	sum := sha256.Sum256(body)
	stamp := hex.EncodeToString(sum[:6])
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", "attachment; filename=\"artex-diagnostics-"+stamp+".zip\"")
	_, _ = w.Write(body)
}

// diagRateLimit 是诊断包端点的简易限流器（单 operator 控制台口径：全局一个
// 窗口，不看调用者身份——本仓无角色矩阵）。
type diagRateLimit struct {
	mu   sync.Mutex
	last time.Time
}

func (l *diagRateLimit) allow(window time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if !l.last.IsZero() && now.Sub(l.last) < window {
		return false
	}
	l.last = now
	return true
}

// diagPart 是诊断包成员：先收集→二次扫描→再打包（fail-closed 的顺序前提）。
type diagPart struct {
	name    string
	content []byte
}

// bundleGateHitRes 是二次扫描门的凭据形态网（server 本地单源）。
//
// 为什么不在 internal/sod 里加：internal/sod 与 internal/sodpolicy 都是 A-16
// Tier-0 不可变安全边界，改动需走人工确认的例外流程；本网与 sod redactPatterns
// 的语义对齐（认证方案+凭据/认证与 Cookie 头/敏感键赋值/长 base64/长 hex）并补
// AKIA 形态（20 字符达不到长串规则的 32 长度线），但独立成网留档——并源留待
// 人工批准的 Tier-0 例外。同纪律：代码常量，不读配置、不读 DB。
var bundleGateHitRes = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`),
	regexp.MustCompile(`(?i)(authorization|proxy-authorization|cookie|set-cookie|x-api-key|api-key)\s*[:=]\s*("[^"]*"|'[^']*'|[^\s,;&]+)`),
	regexp.MustCompile(`(?i)\b([A-Za-z0-9_]*(token|password|passwd|secret|apikey|api_key|private_key)[A-Za-z0-9_]*)\s*[:=]\s*("[^"]*"|'[^']*'|[^\s,;&]+)`),
	regexp.MustCompile(`(?i)\b(password|passwd|pwd|token|secret|api_key)\s*=\s*([^\s&;"']+)`),
	regexp.MustCompile(`\b[A-Za-z0-9+/]{32,}={0,2}\b`),
	regexp.MustCompile(`\b[0-9a-fA-F]{32,}\b`),
	regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`),
}

// bundleGateHit 报告载荷是否命中凭据形态网（返回首个命中片段仅供内部判定，最长 80 rune；
// 命中片段绝不拼进对外错误或 HTTP 响应）。
func bundleGateHit(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	text := string(payload)
	for _, re := range bundleGateHitRes {
		if m := re.FindString(text); m != "" {
			if r := []rune(m); len(r) > 80 {
				m = string(r[:80])
			}
			return m
		}
	}
	return ""
}

// errBundleRescanBlocked 是二次扫描门的固定对外文案：命中细节（凭据片段、
// 敏感路径）本身就是敏感特征，绝不能回显进 HTTP 500 响应体（F2A-5）。
var errBundleRescanBlocked = fmt.Errorf("诊断包二次扫描命中敏感面，整包作废")

// scanBundleParts 二次扫描门：所有成员在脱敏后再过一次敏感面（两套规则合用：
// 宿主敏感路径 sodpolicy.SensitiveHit（脱敏同源）+ 凭据形态网 bundleGateHit
// （server 本地，见上）），残留即整包作废（卡面验收：故意在脱敏规则外留测试
// 密钥 → 不返回半包）。命中片段只用于内部判定，不进错误/响应。
func scanBundleParts(parts []diagPart) error {
	for _, p := range parts {
		if len(p.content) == 0 {
			continue
		}
		if sodpolicy.SensitiveHit(p.content) != "" || bundleGateHit(p.content) != "" {
			return errBundleRescanBlocked
		}
	}
	return nil
}

// buildDiagnosticsBundle 产出脱敏诊断包字节流（handler 与 F-04 报告合并 ZIP
// 的 include_diagnostic 内嵌共用——单源）。
func (s *Server) buildDiagnosticsBundle() ([]byte, error) {
	parts := make([]diagPart, 0, 8)
	addJSON := func(name string, v any) {
		body, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return
		}
		parts = append(parts, diagPart{name: name, content: body})
	}

	// ① manifest：版本与运行环境（无任何动态配置值）。
	// generated_at 由任务创建事实的最大 Unix 秒派生；无任务时固定零值。
	var generatedAt time.Time
	for _, t := range s.m.List() {
		if t.CreatedAt > 0 {
			ts := time.Unix(t.CreatedAt, 0).UTC()
			if ts.After(generatedAt) {
				generatedAt = ts
			}
		}
	}
	addJSON("manifest.json", map[string]any{
		"version":      BuildVersion,
		"generated_at": generatedAt.Format(time.RFC3339),
		"go":           runtime.Version(),
		"os_arch":      runtime.GOOS + "/" + runtime.GOARCH,
		"redaction":    "所有文本字段经敏感面检查，命中整段打码；不含凭据/payload/detail",
	})

	// ② settings 白名单键值（明示白名单，密钥类永不出）。
	setts := map[string]any{}
	for _, k := range diagnosticsSettingsSafeKeys {
		if v, ok, err := s.m.pg.GetSetting(k); err == nil && ok {
			setts[k] = redactText(v)
		}
	}
	addJSON("config-safe.json", setts)

	// ③ 任务统计（TaskDTO 精简——不含 description/goal 正文，避免范围信息外带）。
	type diagTask struct {
		ID       string `json:"id"`
		Name     string `json:"name,omitempty"`
		Status   string `json:"status"`
		Paused   bool   `json:"paused"`
		Drained  bool   `json:"drained"`
		Created  string `json:"created_at"`
		InFlight int    `json:"in_flight"`
	}
	tasks := make([]diagTask, 0, 16)
	for _, t := range s.m.List() {
		dto := taskDTO(t, s.resolvedTaskStatus(t))
		dto.Drained = s.engine.Drained(t.ID)
		tasks = append(tasks, diagTask{
			ID: dto.ID, Name: redactText(dto.Name), Status: dto.Status,
			Paused: dto.Paused, Drained: dto.Drained, Created: dto.CreatedAt, InFlight: dto.InFlight,
		})
	}
	addJSON("tasks.json", map[string]any{"tasks": tasks})

	// ④ SoD 裁决摘要 + 最近活动（每任务；只收元数据，payload/detail 永不出）。
	type diagDecision struct {
		Task       string `json:"task_id"`
		Tool       string `json:"tool"`
		Verdict    string `json:"verdict"`
		ReasonCode string `json:"reason_code"`
	}
	decisions := make([]diagDecision, 0, 64)
	type diagActivity struct {
		Task    string `json:"task_id"`
		Worker  string `json:"worker"`
		Kind    string `json:"kind"`
		Tool    string `json:"tool,omitempty"`
		IsError bool   `json:"is_error,omitempty"`
		Summary string `json:"summary,omitempty"`
	}
	activities := make([]diagActivity, 0, 128)
	for _, t := range s.m.List() {
		numeric, err := strconv.ParseInt(t.ID, 10, 64)
		if err != nil || t.Store == nil {
			continue
		}
		if ds, derr := s.m.pg.ListSoDDecisions(numeric, 30); derr == nil {
			for _, d := range ds {
				decisions = append(decisions, diagDecision{
					Task: t.ID, Tool: d.ToolName, Verdict: d.Verdict, ReasonCode: redactText(d.ReasonCode),
				})
			}
		}
		if acts, _, aerr := t.Store.ActivityList(nil, 0, 50); aerr == nil {
			for _, a := range acts {
				activities = append(activities, diagActivity{
					Task: t.ID, Worker: a.Worker, Kind: a.Kind, Tool: a.Tool,
					IsError: a.IsError, Summary: redactText(a.Summary),
				})
			}
		}
	}
	addJSON("sod-recent.json", map[string]any{"decisions": decisions})
	addJSON("activities-recent.json", map[string]any{"activities": activities})

	// F-06 验收·二次扫描门：扫描通过才打包——宁可不出包，不出带密钥的包。
	if err := scanBundleParts(parts); err != nil {
		return nil, err
	}
	buf := newZipBuffer()
	zw := zip.NewWriter(buf)
	for _, p := range parts {
		// 固定合法 DOS 时间戳，保证同批事实两次打包逐字节一致且 Python zipfile 可解析。
		h := &zip.FileHeader{Name: p.name, Modified: exportZipModified}
		f, err := zw.CreateHeader(h)
		if err != nil {
			return nil, err
		}
		if _, err := f.Write(p.content); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.bytes(), nil
}
