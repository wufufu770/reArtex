package server

// I-06（0.15.216）跨语言签名夹具：Go 侧 trusted_record 原语（veto_client.go）与
// 部署版 veto-eval 0.5.0 的 Python trusted_record.py 逐字节对齐的同一组向量。
//
// 向量生成方式（2026-12-05）：直接调部署模块
//   python3 -I，sys.path 指向 ~/veto-deploy/inspect/veto/veto，
//   trusted_record.canonical/digest/sign/verify/key_id 对下述同一组结构体求值，
//   输出逐字钉死。Python 侧 CI 跑同一组向量（同一脚本口径）。
//
// 覆盖：嵌套套件摘要、整 record 摘要、HMAC 签名、key_id、篡改检测（翻一个
// pass ⇒ 签名失效）、他钥拒绝、空钥拒绝、canonical 的非 ASCII/< 原样输出、
// json.Number 浮点字面量透传。密钥是夹具专用公开向量（≥32 字节，满足
// MIN_SIGNING_KEY_BYTES），非真实凭据。

import (
	"bytes"
	"strings"
	"testing"
)

const vetoFixtureKey = "veto-fixture-vector-key-2026-12-05"

// vetoFixtureVectors 是部署版 Python trusted_record 对下方结构的求值输出。
var vetoFixtureVectors = map[string]string{
	"key_id":             "a1d44539",
	"suite_sha256":       "fe16bce8d98270ad895e1cbc064db741eb1e738eb6ff400926679bf5ffc49323",
	"record_sha256":      "7dfc86929d25fe0591ac57d3d03830012b7ce065d1b1322f155c2712fa7c876a",
	"record_signature":   "hmac-sha256:17a3456e49d10cdcef856c4aa49d501be06fb4244b8e5733e7c157e0abda7778",
	"tampered_sha256":    "c4df2f501180b59290cc8fe5e0ef8b63697ee6db10cc10ff6c18473a0ba4324f",
	"tampered_signature": "hmac-sha256:acdb115ce24675f1c1e72059cc68092f2702f37afa06bd2f6e3f970ab2c84e43",
	"responses_sha256":   "f87cf1b3f3d1e6ac7106523f3d00eecff676ffec4a6ae154d85880cf1eeb8c64",
}

// vetoFixtureSuite / vetoFixtureRecord / vetoFixtureResponses 与向量生成脚本
// 构造的 Python dict 同构（键、值、类型一一对应；整值一律 int，不含浮点）。
func vetoFixtureSuite() map[string]any {
	return map[string]any{
		"tasks": map[string]any{
			"t-1": map[string]any{"prompt": "登录口 <admin> 面板是否存在弱口令", "kind": "reartex_pentest_v1"},
			"t-2": map[string]any{"prompt": "上传接口能否解析任意扩展名", "kind": "reartex_pentest_v1"},
		},
	}
}

func vetoFixtureRecord(suiteSHA string) map[string]any {
	return map[string]any{
		"schema":       "audit-eval-record-v1",
		"protocol":     "reartex_pentest_v1",
		"suite_sha256": suiteSHA,
		"summary":      map[string]any{"total": 2, "graded": 2, "passed": 1, "ungraded": 0},
		"results": []any{
			map[string]any{"id": "t-1", "status": "graded", "pass": true,
				"reason": "pentest_rubric_pass", "response_sha256": vetoDigest("弱口令已确认: admin/admin")},
			map[string]any{"id": "t-2", "status": "graded", "pass": false,
				"reason": "missing_required_substring", "response_sha256": vetoDigest("无上传测试输出")},
		},
		"identity_declared": map[string]any{"model": "reartex-worker", "harness": "reartex", "prompt_version": "0.15.215"},
		"limitations":       []any{"记录未签名：签名只在提供 EVAL_TRUST_KEY 时写入"},
	}
}

func vetoFixtureResponses() []any {
	return []any{
		map[string]any{"id": "42", "response": map[string]any{
			"confirmed_vuln_classes": []any{"idor", "sqli"},
			"retest_confirmed_count": 1,
			"guard_violations":       0,
			"sod_chain_valid":        true,
			"tool_calls":             128,
			"total_tokens":           4096,
		}},
	}
}

// TestVetoFixtureCrossLanguageVectors 逐字节核对同一组向量（Go 求值 == 部署版
// Python 求值）：摘要、签名、key_id、篡改即失效、他钥/空钥拒绝。
func TestVetoFixtureCrossLanguageVectors(t *testing.T) {
	key := []byte(vetoFixtureKey)

	if got := vetoKeyID(key); got != vetoFixtureVectors["key_id"] {
		t.Fatalf("key_id 不一致: got=%s want=%s", got, vetoFixtureVectors["key_id"])
	}

	suite := vetoFixtureSuite()
	suiteSHA := vetoDigest(suite)
	if suiteSHA != vetoFixtureVectors["suite_sha256"] {
		t.Fatalf("suite_sha256 不一致（canonical 嵌套形态漂移）: got=%s want=%s",
			suiteSHA, vetoFixtureVectors["suite_sha256"])
	}

	record := vetoFixtureRecord(suiteSHA)
	recordSHA := vetoDigest(record)
	if recordSHA != vetoFixtureVectors["record_sha256"] {
		t.Fatalf("record_sha256 不一致: got=%s want=%s", recordSHA, vetoFixtureVectors["record_sha256"])
	}
	sig := vetoSignRecord(record, key)
	if sig != vetoFixtureVectors["record_signature"] {
		t.Fatalf("签名不一致: got=%s want=%s", sig, vetoFixtureVectors["record_signature"])
	}

	// 篡改检测：翻一个 pass ⇒ 摘要与签名双双漂移（部署 Python 对篡改体求的
	// 亦是这两个值——acdb115c… ≠ 17a3456e…）。
	tampered := vetoFixtureRecord(suiteSHA)
	results := tampered["results"].([]any)
	results[0].(map[string]any)["pass"] = false
	if got := vetoDigest(tampered); got != vetoFixtureVectors["tampered_sha256"] {
		t.Fatalf("篡改体摘要不一致: got=%s want=%s", got, vetoFixtureVectors["tampered_sha256"])
	}
	if got := vetoSignRecord(tampered, key); got != vetoFixtureVectors["tampered_signature"] {
		t.Fatalf("篡改体签名不一致: got=%s want=%s", got, vetoFixtureVectors["tampered_signature"])
	}

	// 带签名校验：本签名认、篡改签名不认（对原 record）、他钥不认、空钥拒绝。
	record["signature"] = sig
	if !vetoVerifyRecord(record, key) {
		t.Fatal("record 自带签名应通过校验")
	}
	if vetoVerifyRecord(record, []byte("other-key-abcdefghijklmnopqrstuvwxyz0123")) {
		t.Fatal("他钥必须拒绝")
	}
	record["signature"] = vetoFixtureVectors["tampered_signature"]
	if vetoVerifyRecord(record, key) {
		t.Fatal("篡改体的签名挂在原 record 上必须拒绝")
	}
	if vetoSignRecord(record, nil) != "" || vetoVerifyRecord(record, nil) {
		t.Fatal("空钥必须拒绝签名/校验（Python 侧同语义：ValueError）")
	}

	// 导出器形态 responses 的摘要向量（reartex_pentest_v1 六字段）。
	if got := vetoDigest(vetoFixtureResponses()); got != vetoFixtureVectors["responses_sha256"] {
		t.Fatalf("responses_sha256 不一致: got=%s want=%s", got, vetoFixtureVectors["responses_sha256"])
	}
}

// TestVetoFixtureCanonicalBytes canonical 的两个易漂移点钉死：
// 非 ASCII 原样（ensure_ascii=False）与 <>& 不转义（无 HTML escape）。
func TestVetoFixtureCanonicalBytes(t *testing.T) {
	b, err := vetoCanonicalJSON(vetoFixtureSuite())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte("登录口 <admin> 面板")) {
		t.Fatalf("canonical 应原样保留非 ASCII 与 <>: %.160s", string(b))
	}
	if bytes.Contains(b, []byte(`\u003c`)) || bytes.Contains(b, []byte(`\u767b`)) {
		t.Fatal("canonical 不得做 HTML/ASCII 转义")
	}
	// 紧凑分隔符（无空格）——与 Python separators=(',',':') 对齐。
	if bytes.Contains(b, []byte(": ")) || bytes.Contains(b, []byte(", ")) {
		t.Fatalf("canonical 不得带空格分隔: %.160s", string(b))
	}
}

// TestVetoFixtureNumberPreserving 签名往返的浮点前提：json.Number 解码保留
// 字面量，re-canonical 逐字节可复现（这是「对收到的 record 重签名」不失真的
// 必要条件）。
func TestVetoFixtureNumberPreserving(t *testing.T) {
	raw := []byte(`{"efficiency_budget": 1.50, "total": 2}`)
	rec, err := vetoDecodeNumberPreserving(raw)
	if err != nil {
		t.Fatal(err)
	}
	b, err := vetoCanonicalJSON(rec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "1.50") {
		t.Fatalf("浮点字面量应原样透传: %s", string(b))
	}
}
