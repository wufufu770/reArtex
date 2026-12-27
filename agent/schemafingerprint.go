package agent

// G-03 工具 schema 指纹——在 Assembly Cache（agent/assemblycache.go，只缓存
// 连接与解析产物）之上加一层「最终工具 schema 面」的指纹：
//
//   - 指纹输入 = AugmentTools 装饰后的最终工具列表（Name/Description/参数
//     JSON Schema——即真正发给模型的行为面）+ deferred 解锁状态边界（已解锁
//     的 skill-gated MCP 工具名排序后进入指纹，未解锁的不进入）；
//   - 同一 agentKey 连续两轮指纹相同 ⇒ 工具 schema 面未变 ⇒ provider 侧工具
//     定义缓存可命中（Anthropic 走 tools 块 prompt-cache；norma/llm 属 Tier-0
//     第三方目录，重传短路作为第二步，本轮先落指纹比对 + 命中计数——跳过
//     「schema 面变了没有」的判定成本并给 G-08 优化顾问供数）；
//   - 失效上游复用 Assembly Cache 的两条通道：包级 generation 计数器
//     （InvalidateAssembly ⇒ assemblyGen.Add(1) ⇒ match 按代清空）+ 宿主
//     validate 探针（装配重建后同一函数重新求指纹）。不另建缓存、不改失效通道。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	actool "github.com/Autumn-27/norma/tool"
)

// toolSchemaDigest 是单工具参与指纹的规范化形态：只取影响模型行为的字段。
// 描述里的动态内容（时间/临时路径）不在此剥离——内置描述均为静态文案，若
// 未来出现 volatile 描述，指纹会如实变化（miss），不会错误地报命中。
type toolSchemaDigest struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // 已规范化（key 排序）的 JSON Schema
}

// normalizeJSONSchema 把参数 JSON 规范化成确定性字节：反序列化后重新序列化
// （Go 的 encoding/json 对 map/struct 按键名排序输出、去掉一切冗余空白），
// 语义相同但 key 顺序/空白不同的两份 schema 得到同一字节串。
func normalizeJSONSchema(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage("null"), nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// SchemaFingerprint 对一组工具 schema 算 SHA-256 指纹：按工具名排序后逐个
// 以规范化 JSON 行编码进哈希（同集合任意顺序 ⇒ 同指纹）。
func SchemaFingerprint(tools []toolSchemaDigest) (string, error) {
	names := make([]string, 0, len(tools))
	byName := make(map[string]toolSchemaDigest, len(tools))
	for _, t := range tools {
		norm, err := normalizeJSONSchema(t.Parameters)
		if err != nil {
			return "", fmt.Errorf("工具 %s 参数 schema 规范化失败: %w", t.Name, err)
		}
		t.Parameters = norm
		byName[t.Name] = t
		names = append(names, t.Name)
	}
	sort.Strings(names)
	h := sha256.New()
	enc := json.NewEncoder(h)
	enc.SetEscapeHTML(false)
	for _, n := range names {
		if err := enc.Encode(byName[n]); err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// unlockedBoundaryKey 是 deferred 解锁边界在指纹里的伪工具名。解锁状态改变
// 模型可调用的工具面，必须参与指纹——否则会出现「解锁了工具但指纹还以为
// 没解锁」的漂移（卡面验收 #2）。
const unlockedBoundaryKey = "__unlocked_deferred__"

// AugmentToolsFingerprint 对 AugmentTools 的最终产出算指纹与工具数：tools 是
// 装饰后的最终列表，unlock 是本次装配的 deferred 解锁集（nil = 无 MCP 面）。
func AugmentToolsFingerprint(tools []actool.CoreTool, unlock *actool.UnlockSet) (fp string, toolsCount int, err error) {
	digests := make([]toolSchemaDigest, 0, len(tools)+1)
	for _, t := range tools {
		raw, err := json.Marshal(t.InputSchema())
		if err != nil {
			return "", 0, fmt.Errorf("工具 %s schema 序列化失败: %w", t.Name(), err)
		}
		digests = append(digests, toolSchemaDigest{Name: t.Name(), Description: t.Description(), Parameters: raw})
	}
	if unlock != nil {
		if names := unlock.List(); len(names) > 0 {
			sort.Strings(names)
			b, err := json.Marshal(names)
			if err != nil {
				return "", 0, err
			}
			digests = append(digests, toolSchemaDigest{Name: unlockedBoundaryKey, Parameters: b})
		}
	}
	fp, err = SchemaFingerprint(digests)
	return fp, len(tools), err
}

// schemaFPStore 按 agentKey 存上一轮指纹（进程内内存 + Assembly generation
// 绑定）：generation 变化即全体指纹失效（InvalidateAssembly 的上游语义）。
type schemaFPStore struct {
	mu   sync.Mutex
	gen  uint64
	seen map[string]string // agentKey -> fingerprint
}

// match 比对并记录本轮指纹；返回是否命中上一轮。
func (s *schemaFPStore) match(agentKey, fp string, gen uint64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if gen != s.gen {
		s.seen = map[string]string{}
		s.gen = gen
	}
	prev, ok := s.seen[agentKey]
	s.seen[agentKey] = fp
	return ok && prev == fp
}

func (s *schemaFPStore) invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = map[string]string{}
	// CARD-06：计算 memo 必须与命中记录共用失效入口，否则仅 invalidate seen
	// 而复用旧 (fp,count) 会产生陈旧指纹（同 agentKey 换工具面未命中被吞）。
	schemaFPComputedMemoClear()
}

var schemaFPs = schemaFPStore{seen: map[string]string{}}

// InvalidateSchemaFingerprints 显式清空指纹记录（兜底入口；正常路径上
// match 的 generation 绑定已让 InvalidateAssembly 自动失效指纹）。
func InvalidateSchemaFingerprints() { schemaFPs.invalidate() }

// SchemaFingerprintStat 是单 agentKey 的指纹观测（G-08 优化顾问消费）：
// 命中/未命中计数 + 指纹前 8 位 + 工具数（排障口径，卡面第 4 点）。
type SchemaFingerprintStat struct {
	Hits, Misses int64
	ToolsCount   int
	FP8          string
	UpdatedAt    time.Time
}

var schemaFPMeter = struct {
	mu    sync.Mutex
	byKey map[string]*SchemaFingerprintStat
}{byKey: map[string]*SchemaFingerprintStat{}}

func recordSchemaFingerprint(agentKey, fp string, toolsCount int, hit bool) {
	schemaFPMeter.mu.Lock()
	defer schemaFPMeter.mu.Unlock()
	st := schemaFPMeter.byKey[agentKey]
	if st == nil {
		st = &SchemaFingerprintStat{}
		schemaFPMeter.byKey[agentKey] = st
	}
	if hit {
		st.Hits++
	} else {
		st.Misses++
	}
	st.ToolsCount = toolsCount
	if len(fp) >= 8 {
		st.FP8 = fp[:8]
	}
	st.UpdatedAt = time.Now()
}

// SnapshotSchemaFingerprintStats 返回各 agentKey 指纹观测的快照（副本）。
func SnapshotSchemaFingerprintStats() map[string]SchemaFingerprintStat {
	schemaFPMeter.mu.Lock()
	defer schemaFPMeter.mu.Unlock()
	out := make(map[string]SchemaFingerprintStat, len(schemaFPMeter.byKey))
	for k, v := range schemaFPMeter.byKey {
		out[k] = *v
	}
	return out
}

// CARD-06：指纹计算 memo（跳过每轮重复的完整指纹编码）。
// 键含 assemblyGen + agentKey + 排序后的 deferred 解锁名单 + 工具形状摘要
// （名+描述+规范化 InputSchema）；generation、解锁边界或任一工具定义一变即
// miss 并重算完整指纹，不依赖 Assembly Cache 的同代不变假设。纯观测层：
// 命中后仍逐轮执行 schemaFPs.match + recordSchemaFingerprint，G-03 命中/未命中
// 计量与装配失效通道逐字不变；账本主写/旁写隔离不变量不动。
const schemaFPComputeMax = 512

type schemaFPMemoKey struct {
	gen     uint64
	agent   string
	unlocks string
	shape   string // 工具名+描述形状的轻量签名（描述变化即 miss，不复用旧 fp）
}

// schemaFPInputShapeDigest 把工具的 InputSchema 规范化成轻量摘要（key 排序、
// 去冗余空白后再 SHA-256），复用指纹计算的 normalizeJSONSchema 口径。
// 序列化/规范化失败返回哨兵串（不与摘要字节串同形），令形状键必然变化而
// 触发完整指纹重算，fail-closed。
func schemaFPInputShapeDigest(t actool.CoreTool) string {
	raw, err := json.Marshal(t.InputSchema())
	if err != nil {
		return "marshal-error:" + err.Error()
	}
	norm, err := normalizeJSONSchema(raw)
	if err != nil {
		return "normalize-error:" + err.Error()
	}
	sum := sha256.Sum256(norm)
	return hex.EncodeToString(sum[:])
}

// schemaFPToolShapeKey 串接工具名、描述与规范化 InputSchema 摘要，用于检测
// 同代同 agentKey 下工具面变化（含同代热更新 InputSchema 而未触发
// InvalidateAssembly 的情形）；变化即重算完整指纹，fail-closed。
func schemaFPToolShapeKey(tools []actool.CoreTool) string {
	if len(tools) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tools))
	for _, t := range tools {
		parts = append(parts, t.Name()+"\x00"+t.Description()+"\x00"+schemaFPInputShapeDigest(t))
	}
	sort.Strings(parts)
	return strings.Join(parts, "\x01")
}

type schemaFPMemoVal struct {
	fp    string
	count int
}

var schemaFPComputeMemo = struct {
	mu      sync.Mutex
	order   []schemaFPMemoKey
	entries map[schemaFPMemoKey]schemaFPMemoVal
}{entries: map[schemaFPMemoKey]schemaFPMemoVal{}}

func schemaFPUnlockKey(unlock *actool.UnlockSet) string {
	if unlock == nil {
		return ""
	}
	names := unlock.List()
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	return strings.Join(names, "\x00")
}

func schemaFPComputedMemoGet(k schemaFPMemoKey) (schemaFPMemoVal, bool) {
	schemaFPComputeMemo.mu.Lock()
	defer schemaFPComputeMemo.mu.Unlock()
	v, ok := schemaFPComputeMemo.entries[k]
	return v, ok
}

func schemaFPComputedMemoPut(k schemaFPMemoKey, v schemaFPMemoVal) {
	schemaFPComputeMemo.mu.Lock()
	defer schemaFPComputeMemo.mu.Unlock()
	if _, ok := schemaFPComputeMemo.entries[k]; ok {
		schemaFPComputeMemo.entries[k] = v
		return
	}
	if len(schemaFPComputeMemo.entries) >= schemaFPComputeMax {
		delete(schemaFPComputeMemo.entries, schemaFPComputeMemo.order[0])
		schemaFPComputeMemo.order = schemaFPComputeMemo.order[1:]
	}
	schemaFPComputeMemo.entries[k] = v
	schemaFPComputeMemo.order = append(schemaFPComputeMemo.order, k)
}

func schemaFPComputedMemoClear() {
	schemaFPComputeMemo.mu.Lock()
	defer schemaFPComputeMemo.mu.Unlock()
	schemaFPComputeMemo.entries = map[schemaFPMemoKey]schemaFPMemoVal{}
	schemaFPComputeMemo.order = nil
}

// fingerprintAssembly 在 AugmentTools 返回处接入（agent/assembly.go）：算指纹
// → 与上一轮比对 → 记命中/未命中。指纹失败不阻断装配（工具 schema 是带外
// 观测面，坏一条只少一次观测，不能拦住 run）。
func fingerprintAssembly(agentKey string, tools []actool.CoreTool, unlock *actool.UnlockSet) {
	gen := assemblyGen.Load()
	key := schemaFPMemoKey{
		gen: gen, agent: agentKey,
		unlocks: schemaFPUnlockKey(unlock),
		shape:   schemaFPToolShapeKey(tools),
	}
	var fp string
	var count int
	if cached, ok := schemaFPComputedMemoGet(key); ok {
		fp, count = cached.fp, cached.count
	} else {
		var err error
		fp, count, err = AugmentToolsFingerprint(tools, unlock)
		if err != nil {
			log.Printf("[schemafp] %s 指纹计算失败（跳过观测，不阻断）: %v", agentKey, err)
			return
		}
		schemaFPComputedMemoPut(key, schemaFPMemoVal{fp: fp, count: count})
	}
	hit := schemaFPs.match(agentKey, fp, gen)
	recordSchemaFingerprint(agentKey, fp, count, hit)
	if !hit {
		// H-09（0.15.205）度量观测点：活跃工具定义数随工具面变更打点（卡面精益
		// 线 <30；单循环会话由 LeanCore 收口 ≤8）——数值面进 G-03 的
		// SnapshotSchemaFingerprintStats（ToolsCount），此处只留日志轨迹。
		log.Printf("[assembly] agent=%s 工具面变更：活跃工具定义数=%d", agentKey, count)
	}
}
