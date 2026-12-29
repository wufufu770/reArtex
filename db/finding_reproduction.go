package db

// REPRO-SCHEMA-1：结构化复现配方类型、幂等 DDL 与确定性有界校验。
// reproduction 只是证据的「形状」，不是放行凭证：不参与 finding_gate、SoD、
// evidence_status、evidence_level 或验证队列的任何裁决。

import (
	"bytes"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
)

const (
	MaxReproductionBytes    = 512 << 10 // 整段 JSON 上限
	MaxReproSteps           = 50
	MaxReproPrerequisites   = 20
	MaxReproEntryPointRunes = 2048
	MaxReproProvenanceRunes = 2048
	MaxReproPrerequisiteLen = 1024
	MaxReproRequestBytes    = 64 << 10
	MaxReproResponseBytes   = 64 << 10
	MaxReproExpectedRunes   = 4096
	MaxReproProvesRunes     = 4096
)

// ErrReproductionInvalid 表示 reproduction 结构/长度不合规，不得落库。
var ErrReproductionInvalid = errors.New("reproduction 结构或长度不合规")

type Reproduction struct {
	EntryPoint    string      `json:"entry_point,omitempty"`
	Prerequisites []string    `json:"prerequisites,omitempty"`
	Steps         []ReproStep `json:"steps"`
	Provenance    string      `json:"provenance,omitempty"`
}

type ReproStep struct {
	Request  string `json:"request"`
	Response string `json:"response,omitempty"`
	Expected string `json:"expected,omitempty"`
	Proves   string `json:"proves,omitempty"`
}

//go:embed schema_reproduction.sql
var reproductionSchemaSQL string

var reproductionSchemaReady sync.Map

// EnsureFindingReproductionSchema 幂等补上 findings.reproduction 列。
func (d *DB) EnsureFindingReproductionSchema() error {
	if d == nil || d.DB == nil {
		return errors.New("数据库未装配")
	}
	if _, ok := reproductionSchemaReady.Load(d.DB); ok {
		return nil
	}
	tx, txErr := d.Begin()
	if txErr != nil {
		return txErr
	}
	defer tx.Rollback() //nolint:errcheck
	if txErr := coordinateWithSchemaMigration(tx); txErr != nil {
		return txErr
	}
	if _, err := tx.Exec(reproductionSchemaSQL); err != nil {
		return fmt.Errorf("应用 finding reproduction schema 失败: %w", err)
	}
	if txErr := tx.Commit(); txErr != nil {
		return txErr
	}
	reproductionSchemaReady.Store(d.DB, struct{}{})
	return nil
}

// ValidateReproduction 校验并返回规范化 JSON（nil 表示缺省/空，等价不落列）。
// 拒绝未知字段，避免模型随手塞入垃圾键；长度按字节（报文）或 rune（文案）分别限界。
func ValidateReproduction(raw json.RawMessage) (json.RawMessage, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, nil
	}
	if len(trimmed) > MaxReproductionBytes {
		return nil, fmt.Errorf("%w: 超过 %d 字节上限", ErrReproductionInvalid, MaxReproductionBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var r Reproduction
	if err := dec.Decode(&r); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrReproductionInvalid, err)
	}
	if len(r.Steps) > MaxReproSteps {
		return nil, fmt.Errorf("%w: 复现步骤超过 %d 步", ErrReproductionInvalid, MaxReproSteps)
	}
	if len(r.Prerequisites) > MaxReproPrerequisites {
		return nil, fmt.Errorf("%w: 前置条件超过 %d 条", ErrReproductionInvalid, MaxReproPrerequisites)
	}
	for _, p := range r.Prerequisites {
		if len([]rune(p)) > MaxReproPrerequisiteLen {
			return nil, fmt.Errorf("%w: 单条前置条件超过 %d 字", ErrReproductionInvalid, MaxReproPrerequisiteLen)
		}
	}
	if len([]rune(r.EntryPoint)) > MaxReproEntryPointRunes || len([]rune(r.Provenance)) > MaxReproProvenanceRunes {
		return nil, fmt.Errorf("%w: 入口点或来源说明超长", ErrReproductionInvalid)
	}
	for i, s := range r.Steps {
		if len(s.Request) > MaxReproRequestBytes || len(s.Response) > MaxReproResponseBytes {
			return nil, fmt.Errorf("%w: 步骤 %d 的请求或响应超过 %d 字节", ErrReproductionInvalid, i+1, MaxReproRequestBytes)
		}
		if len([]rune(s.Expected)) > MaxReproExpectedRunes || len([]rune(s.Proves)) > MaxReproProvesRunes {
			return nil, fmt.Errorf("%w: 步骤 %d 的预期或证明说明超长", ErrReproductionInvalid, i+1)
		}
	}
	out, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrReproductionInvalid, err)
	}
	return out, nil
}

// SetFindingReproduction 单独更新 reproduction（供后续人工/只读校验链路使用）。
func (d *DB) SetFindingReproduction(id int64, raw json.RawMessage) error {
	norm, err := ValidateReproduction(raw)
	if err != nil {
		return err
	}
	if err := d.EnsureFindingReproductionSchema(); err != nil {
		return err
	}
	_, err = d.Exec(`UPDATE findings SET reproduction=$1 WHERE id=$2`, norm, id)
	return err
}

// SetFindingReproductionTx 在调用方事务内写入 reproduction；调用方负责确保列已存在，
// 任何门/去重/后续写入失败都会随同一事务一并回滚，不留下半截证据。
// 返回规范化后的 JSON（nil 表示缺省，等价于不写列）。
func SetFindingReproductionTx(tx *sql.Tx, id int64, raw json.RawMessage) (json.RawMessage, error) {
	norm, err := ValidateReproduction(raw)
	if err != nil {
		return nil, err
	}
	if len(norm) == 0 {
		return nil, nil
	}
	if _, err := tx.Exec(`UPDATE findings SET reproduction=$1 WHERE id=$2`, norm, id); err != nil {
		return nil, err
	}
	return norm, nil
}

// ── REPRO-VERIFY-1：步骤↔绑定一致性只读标注 ──────────────────────────────
// 纯函数：不写库、不改状态/证据态/SoD/验证队列，不参与任何门控。
// db 不能反向依赖 evidence，因此以下两个归一化与 evidence/finding_dedup.go
// 的 NormalizePathPattern / FirstEvidenceURL 保持逐字等价。

const (
	ReproBindingMatched  = "matched"
	ReproBindingMismatch = "mismatch"
	ReproBindingNA       = "na"
)

type ReproBindingCheck struct {
	StepIndex int    `json:"step_index"`
	BindingID int64  `json:"binding_id,string"`
	Code      string `json:"code"`
	Reason    string `json:"reason"`
}

var (
	reproVariantSegRe = regexp.MustCompile(`^(?:\d+|[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}|[A-Za-z0-9_-]{22,})$`)
	reproURLRe        = regexp.MustCompile(`https?://[^\s"'<>\)\]]+`)
	reproMethodRe     = regexp.MustCompile(`^[A-Za-z]+$`)
)

// reproNormalizePathPattern 与 evidence.NormalizePathPattern 等价。
func reproNormalizePathPattern(path string) string {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for i, seg := range segs {
		if reproVariantSegRe.MatchString(seg) {
			segs[i] = "{var}"
		}
	}
	return strings.Join(segs, "/")
}

// reproFirstURL 与 evidence.FirstEvidenceURL 等价。
func reproFirstURL(s string) string {
	return strings.TrimRight(reproURLRe.FindString(s), ".,;:")
}

type reproHTTPTarget struct {
	method string
	path   string
	query  string
}

// parseReproHTTPRequest 只认标准 HTTP 请求行的第一非空行（METHOD target HTTP/x.y）；
// curl 命令、非 HTTP 报文、残缺行均判非 HTTP 步骤 → na（不猜测、不补全）。
func parseReproHTTPRequest(raw string) (reproHTTPTarget, bool) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 3 || !strings.HasPrefix(strings.ToUpper(fields[2]), "HTTP/") {
			return reproHTTPTarget{}, false
		}
		method := strings.ToUpper(fields[0])
		if !reproMethodRe.MatchString(method) {
			return reproHTTPTarget{}, false
		}
		target, ok := parseReproTarget(fields[1])
		if !ok {
			return reproHTTPTarget{}, false
		}
		return reproHTTPTarget{method: method, path: target.path, query: target.query}, true
	}
	return reproHTTPTarget{}, false
}

type reproPathQuery struct {
	path, query string
}

func parseReproTarget(raw string) (reproPathQuery, bool) {
	var out reproPathQuery
	if raw == "" || strings.HasPrefix(raw, "*") {
		return out, false
	}
	var u *url.URL
	var err error
	if strings.Contains(raw, "://") {
		u, err = url.Parse(raw)
	} else {
		u, err = url.ParseRequestURI(raw)
	}
	if err == nil && u != nil && (u.Path != "" || u.RawQuery != "") {
		out.path, out.query = u.Path, u.RawQuery
		return out, true
	}
	// 兜底：request-target 含未转义字符时按 ? 拆，不硬造 URL。
	withoutHash := strings.SplitN(raw, "#", 2)[0]
	parts := strings.SplitN(withoutHash, "?", 2)
	if strings.HasPrefix(parts[0], "/") {
		out.path = parts[0]
		if len(parts) == 2 {
			out.query = parts[1]
		}
		return out, true
	}
	return out, false
}

// parseReproBindingTarget 从绑定的 Snapshot.Method/URL/ReqHead 提取确定性比对指纹；
// ReqHead 在 Method/URL 缺失时兜底，不额外放大差异。
func parseReproBindingTarget(s TrafficEvidenceSnapshot) (reproHTTPTarget, bool) {
	out := reproHTTPTarget{method: strings.ToUpper(strings.TrimSpace(s.Method))}
	if u := reproFirstURL(s.URL); u != "" {
		if parsed, err := url.Parse(u); err == nil && (parsed.Path != "" || parsed.RawQuery != "") {
			out.path, out.query = parsed.Path, parsed.RawQuery
		}
	}
	if head, ok := parseReproHTTPRequest(s.ReqHead); ok {
		if out.path == "" && out.query == "" {
			out.path, out.query = head.path, head.query
		}
		if out.method == "" {
			out.method = head.method
		}
	}
	if out.method == "" && out.path == "" {
		return reproHTTPTarget{}, false
	}
	return out, true
}

func reproQuerySig(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return raw
	}
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		v := append([]string(nil), vals[k]...)
		sort.Strings(v)
		parts = append(parts, k+"="+strings.Join(v, ","))
	}
	return strings.Join(parts, "&")
}

func compareReproHTTP(step, binding reproHTTPTarget) string {
	if step.method != binding.method {
		return fmt.Sprintf("method 不一致（%s vs %s）", step.method, binding.method)
	}
	sp, bp := reproNormalizePathPattern(step.path), reproNormalizePathPattern(binding.path)
	if sp != bp {
		return fmt.Sprintf("路径模式不一致（%s vs %s）", sp, bp)
	}
	if sq, bq := reproQuerySig(step.query), reproQuerySig(binding.query); sq != bq {
		return fmt.Sprintf("query 不一致（%s vs %s）", sq, bq)
	}
	return ""
}

// CheckReproBindingConsistency 逐个步骤与已绑定流量做只读一致性标注。
// 对每个 HTTP 步骤 × 每个绑定输出一条 matched/mismatch；非 HTTP 步骤或无绑定
// 输出单条 na（BindingID=0）。顺序固定：步骤顺序 × 绑定顺序。
func CheckReproBindingConsistency(repro json.RawMessage, bindings []FindingTrafficBinding) []ReproBindingCheck {
	out := []ReproBindingCheck{}
	var r Reproduction
	if err := json.Unmarshal(repro, &r); err != nil {
		return out
	}
	for i, step := range r.Steps {
		req, ok := parseReproHTTPRequest(step.Request)
		if !ok {
			out = append(out, ReproBindingCheck{StepIndex: i, Code: ReproBindingNA, Reason: "非 HTTP 请求步骤"})
			continue
		}
		if len(bindings) == 0 {
			out = append(out, ReproBindingCheck{StepIndex: i, Code: ReproBindingNA, Reason: "无绑定流量"})
			continue
		}
		for _, b := range bindings {
			c := ReproBindingCheck{StepIndex: i, BindingID: b.ID}
			bind, ok := parseReproBindingTarget(b.Snapshot)
			switch {
			case !ok:
				c.Code, c.Reason = ReproBindingNA, "绑定缺少可解析的 HTTP 快照"
			default:
				if reason := compareReproHTTP(req, bind); reason != "" {
					c.Code, c.Reason = ReproBindingMismatch, reason
				} else {
					c.Code, c.Reason = ReproBindingMatched, "method/path/query 与绑定一致"
				}
			}
			out = append(out, c)
		}
	}
	return out
}
