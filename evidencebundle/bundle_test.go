package evidencebundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testKey(seed byte) []byte {
	return bytes.Repeat([]byte{seed}, MinKeyBytes)
}

func casFixturePath(body []byte) string {
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	return "blobs/" + hash[:2] + "/" + hash + ".bin"
}

func testBlob() []byte {
	return []byte("request GET /api/v1\r\nHost: example.test\r\n\r\n\x00binary-tail")
}

func testFiles() map[string][]byte {
	blob := testBlob()
	return map[string][]byte{
		"report/summary.txt":      []byte("finding: auth bypass\n"),
		"replay/egress_decision":  []byte("deny\n"),
		"replay/predicate_result": []byte("pass\n"),
		casFixturePath(blob):      blob,
	}
}

func mustCreate(t *testing.T, key []byte, files map[string][]byte) *Bundle {
	t.Helper()
	b, err := Create(42, files, key)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(b.Dir) })
	return b
}

func assertFail(t *testing.T, report *VerifyReport, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: 期望验真失败，实际返回 nil", what)
	}
	if !errors.Is(err, ErrTampered) {
		t.Fatalf("%s: 期望 ErrTampered，实际 %v", what, err)
	}
	if report == nil || report.OK || report.Reason == "" {
		t.Fatalf("%s: 必须返回 OK=false 且带原因的报告，实际 %+v", what, report)
	}
	if strings.Contains(report.Reason, "通过") {
		t.Fatalf("%s: 失败报告不得输出「通过」: %+v", what, report)
	}
}

func TestCreateVerifyRoundTrip(t *testing.T) {
	key := testKey(0xA7)
	b := mustCreate(t, key, testFiles())
	report, err := Verify(b.Root(), key)
	if err != nil || report == nil || !report.OK {
		t.Fatalf("正常验真应通过: report=%+v err=%v", report, err)
	}
	if report.FindingID != 42 || report.FileCount != 4 || report.MerkleRoot != b.Manifest.MerkleRoot ||
		report.SignatureDomain != SignatureDomain {
		t.Fatalf("验真报告字段异常: %+v", report)
	}
	// 密钥绝不能出现在包内。
	entries, err := os.ReadDir(b.Dir)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	if !names[ManifestName] || !names[SignatureName] {
		t.Fatalf("缺少包元文件: %v", names)
	}
	sigRaw, err := os.ReadFile(filepath.Join(b.Dir, SignatureName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(sigRaw, key) {
		t.Fatal("bundle.sig 泄露了平台签名密钥")
	}
}

func TestMerkleDeterminism(t *testing.T) {
	key := testKey(0xA7)
	files := testFiles()
	first := mustCreate(t, key, files)
	// 不同 map 插入顺序、不同临时目录，必须得到完全相同的清单与签名。
	reordered := make(map[string][]byte)
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	for i := len(keys) - 1; i >= 0; i-- {
		reordered[keys[i]] = files[keys[i]]
	}
	second := mustCreate(t, key, reordered)

	m1, err := os.ReadFile(filepath.Join(first.Dir, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	m2, err := os.ReadFile(filepath.Join(second.Dir, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(m1, m2) {
		t.Fatal("Merkle/清单构造不确定：同输入产生了不同 manifest.json")
	}
	s1, _ := os.ReadFile(filepath.Join(first.Dir, SignatureName))
	s2, _ := os.ReadFile(filepath.Join(second.Dir, SignatureName))
	if !bytes.Equal(s1, s2) {
		t.Fatal("同输入同密钥产生了不同 bundle.sig")
	}
	if first.Manifest.MerkleRoot != second.Manifest.MerkleRoot {
		t.Fatal("Merkle 根不确定")
	}
	for i, e := range first.Manifest.Files {
		if i > 0 && first.Manifest.Files[i-1].Path >= e.Path {
			t.Fatalf("清单叶未按路径升序: %v", first.Manifest.Files)
		}
		if err := verifyInclusionProof(leafHash(e), first.Manifest.Proofs[i], first.Manifest.MerkleRoot); err != nil {
			t.Fatalf("包含证明验证失败 (%s): %v", e.Path, err)
		}
	}

	// 奇数叶复制配对与单叶特例。
	odd := []FileEntry{
		{Path: "a", SHA256: strings.Repeat("1", 64), Length: 1},
		{Path: "b", SHA256: strings.Repeat("2", 64), Length: 2},
		{Path: "c", SHA256: strings.Repeat("3", 64), Length: 3},
	}
	root, proofs, err := computeMerkleTree(odd)
	if err != nil || len(proofs) != 3 {
		t.Fatalf("奇数叶 Merkle 构造失败: err=%v proofs=%d", err, len(proofs))
	}
	for i := range odd {
		if err := verifyInclusionProof(leafHash(odd[i]), proofs[i], hex.EncodeToString(root)); err != nil {
			t.Fatalf("奇数叶包含证明失败 (%s): %v", odd[i].Path, err)
		}
	}
	singleRoot, singleProofs, err := computeMerkleTree(odd[:1])
	if err != nil || !bytes.Equal(singleRoot, leafHash(odd[0])) || len(singleProofs[0]) != 0 {
		t.Fatalf("单叶 Merkle 规则不符: err=%v root=%x proofs=%v", err, singleRoot, singleProofs)
	}
	// 打乱叶序必须被拒绝。
	shuffled := []FileEntry{odd[1], odd[0], odd[2]}
	if _, err := MerkleRoot(shuffled); err == nil {
		t.Fatal("未按路径排序的叶集合应被拒绝")
	}
}

func TestVerifyFailClosedTampering(t *testing.T) {
	key := testKey(0xA7)
	files := testFiles()

	t.Run("member_content", func(t *testing.T) {
		b := mustCreate(t, key, files)
		p := filepath.Join(b.Dir, "report", "summary.txt")
		body, _ := os.ReadFile(p)
		body[0] ^= 0x01
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatal(err)
		}
		report, err := Verify(b.Root(), key)
		assertFail(t, report, err, "篡改成员文件")
	})
	t.Run("member_missing", func(t *testing.T) {
		b := mustCreate(t, key, files)
		if err := os.Remove(filepath.Join(b.Dir, "report", "summary.txt")); err != nil {
			t.Fatal(err)
		}
		report, err := Verify(b.Root(), key)
		assertFail(t, report, err, "删除成员文件")
	})
	t.Run("member_extra", func(t *testing.T) {
		b := mustCreate(t, key, files)
		if err := os.WriteFile(filepath.Join(b.Dir, "unlisted.txt"), []byte("extra"), 0o600); err != nil {
			t.Fatal(err)
		}
		report, err := Verify(b.Root(), key)
		assertFail(t, report, err, "插入未清单成员")
	})
	t.Run("manifest_tamper", func(t *testing.T) {
		b := mustCreate(t, key, files)
		p := filepath.Join(b.Dir, ManifestName)
		raw, _ := os.ReadFile(p)
		var m Manifest
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		m.FindingID = 43
		changed, _ := json.Marshal(m)
		if err := os.WriteFile(p, changed, 0o600); err != nil {
			t.Fatal(err)
		}
		report, err := Verify(b.Root(), key)
		assertFail(t, report, err, "篡改 manifest")
	})
	t.Run("signature_tamper", func(t *testing.T) {
		b := mustCreate(t, key, files)
		p := filepath.Join(b.Dir, SignatureName)
		raw, _ := os.ReadFile(p)
		var env SignatureEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		flip := env.Signatures[0].Sig
		if flip[0] == 'A' {
			flip = "B" + flip[1:]
		} else {
			flip = "A" + flip[1:]
		}
		env.Signatures[0].Sig = flip
		changed, _ := json.Marshal(env)
		if err := os.WriteFile(p, changed, 0o600); err != nil {
			t.Fatal(err)
		}
		report, err := Verify(b.Root(), key)
		assertFail(t, report, err, "篡改 bundle.sig")
	})
	t.Run("wrong_key", func(t *testing.T) {
		b := mustCreate(t, key, files)
		report, err := Verify(b.Root(), testKey(0xB8))
		assertFail(t, report, err, "错误密钥")
	})
	t.Run("symlink_member", func(t *testing.T) {
		b := mustCreate(t, key, files)
		p := filepath.Join(b.Dir, "report", "summary.txt")
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(b.Dir, "replay", "egress_decision"), p); err != nil {
			t.Fatal(err)
		}
		report, err := Verify(b.Root(), key)
		assertFail(t, report, err, "符号链接替换成员")
	})
}

func TestCreateRejectsUnsafeInputs(t *testing.T) {
	key := testKey(0xA7)
	bad := []string{
		"../escape.txt",
		"a/../../escape.txt",
		"/etc/passwd",
		"a\\..\\escape.txt",
		"bad\x00name",
		".",
		"..",
		"a//b",
		ManifestName,
		SignatureName,
		"C:evil",
	}
	for _, p := range bad {
		if _, err := Create(42, map[string][]byte{p: []byte("x")}, key); err == nil {
			t.Errorf("Create 应拒绝非法路径 %q", p)
		}
	}
	if _, err := Create(42, testFiles(), []byte("short")); err == nil {
		t.Error("Create 应拒绝短密钥")
	}
	if _, err := Create(0, testFiles(), key); err == nil {
		t.Error("Create 应拒绝非正 finding_id")
	}
	if _, err := Create(42, nil, key); err == nil {
		t.Error("Create 应拒绝空文件集")
	}

	// writeBundleFile 拒绝预置符号链接。
	dir := t.TempDir()
	target := filepath.Join(dir, "outside")
	if err := os.WriteFile(target, []byte("out"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := writeBundleFile(dir, "link", []byte("payload")); err == nil {
		t.Error("writeBundleFile 应拒绝符号链接目标")
	}
}

func replayRecorded(blob []byte) map[string]string {
	sum := sha256.Sum256(blob)
	hash := hex.EncodeToString(sum[:])
	return map[string]string{
		ContractKeyFindingID:      "42",
		ContractKeyEgressDecision: "deny",
		ContractKeyPredicate:      "pass",
		ContractKeyBlobHash:       hash,
	}
}

func TestCheckReplayContractFailClosed(t *testing.T) {
	key := testKey(0xA7)
	files := testFiles()
	recorded := replayRecorded(testBlob())

	t.Run("valid_with_key", func(t *testing.T) {
		b := mustCreate(t, key, files)
		if err := CheckReplayContractWithKey(b.Root(), recorded, key); err != nil {
			t.Fatalf("完整 replay 契约应通过: %v", err)
		}
	})
	t.Run("no_key_never_passes", func(t *testing.T) {
		b := mustCreate(t, key, files)
		err := CheckReplayContract(b.Root(), recorded)
		if !errors.Is(err, ErrNotReplayable) {
			t.Fatalf("无平台密钥时必须返回 not_replayable，实际 %v", err)
		}
	})
	t.Run("egress_mismatch", func(t *testing.T) {
		b := mustCreate(t, key, files)
		bad := map[string]string{}
		for k, v := range recorded {
			bad[k] = v
		}
		bad[ContractKeyEgressDecision] = "allow"
		err := CheckReplayContractWithKey(b.Root(), bad, key)
		if !errors.Is(err, ErrNotReplayable) {
			t.Fatalf("出网判定不一致必须 not_replayable，实际 %v", err)
		}
	})
	t.Run("predicate_mismatch", func(t *testing.T) {
		b := mustCreate(t, key, files)
		bad := map[string]string{}
		for k, v := range recorded {
			bad[k] = v
		}
		bad[ContractKeyPredicate] = "fail"
		err := CheckReplayContractWithKey(b.Root(), bad, key)
		if !errors.Is(err, ErrNotReplayable) {
			t.Fatalf("谓词结论不一致必须 not_replayable，实际 %v", err)
		}
	})
	t.Run("missing_evidence", func(t *testing.T) {
		b := mustCreate(t, key, files)
		if err := os.Remove(filepath.Join(b.Dir, ContractFilePredicate)); err != nil {
			t.Fatal(err)
		}
		err := CheckReplayContractWithKey(b.Root(), recorded, key)
		if !errors.Is(err, ErrNotReplayable) {
			t.Fatalf("缺证据必须 not_replayable，实际 %v", err)
		}
	})
	t.Run("missing_recorded_field", func(t *testing.T) {
		b := mustCreate(t, key, files)
		bad := map[string]string{}
		for k, v := range recorded {
			if k != ContractKeyBlobHash {
				bad[k] = v
			}
		}
		err := CheckReplayContractWithKey(b.Root(), bad, key)
		if !errors.Is(err, ErrNotReplayable) {
			t.Fatalf("缺 replay 记录必须 not_replayable，实际 %v", err)
		}
	})
	t.Run("tampered_bundle", func(t *testing.T) {
		b := mustCreate(t, key, files)
		p := filepath.Join(b.Dir, ContractFileEgressDecision)
		if err := os.WriteFile(p, []byte("allow\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := CheckReplayContractWithKey(b.Root(), recorded, key)
		if !errors.Is(err, ErrNotReplayable) {
			t.Fatalf("篡改包必须 not_replayable，实际 %v", err)
		}
	})
	t.Run("mismatched_blob_hash", func(t *testing.T) {
		b := mustCreate(t, key, files)
		bad := map[string]string{}
		for k, v := range recorded {
			bad[k] = v
		}
		other := sha256.Sum256([]byte("other"))
		bad[ContractKeyBlobHash] = hex.EncodeToString(other[:])
		err := CheckReplayContractWithKey(b.Root(), bad, key)
		if !errors.Is(err, ErrNotReplayable) {
			t.Fatalf("blob hash 不一致必须 not_replayable，实际 %v", err)
		}
	})
}
