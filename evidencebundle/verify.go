package evidencebundle

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// VerifyReport 是离线验真结果。验真失败时 OK 恒为 false 且 error 非 nil，
// 调用方绝不可仅凭报告字段判断通过；只有 (OK == true && err == nil) 才是通过。
type VerifyReport struct {
	OK              bool   `json:"ok"`
	Reason          string `json:"reason,omitempty"`
	FindingID       int64  `json:"finding_id"`
	MerkleRoot      string `json:"merkle_root"`
	FileCount       int    `json:"file_count"`
	SignatureDomain string `json:"signature_domain"`
}

// Verify 只读验真：核对签名、清单、每个成员的 SHA-256/长度、Merkle 包含证明、
// 全树根哈希以及目录内文件集合。任一篡改或缺失均 fail-closed 返回错误。
func Verify(root string, key []byte) (*VerifyReport, error) {
	return verifyBundle(root, key, true)
}

// verifyBundle 在 checkSignature=false 时仅执行结构与 Merkle 完整性检查，
// 供 replay 契约在无平台密钥时给出明确的 not_replayable（绝不判通过）。
func verifyBundle(root string, key []byte, checkSignature bool) (*VerifyReport, error) {
	fail := func(reason string, err error) (*VerifyReport, error) {
		return &VerifyReport{OK: false, Reason: reason}, fmt.Errorf("%w: %s", ErrTampered, reason)
	}
	if strings.TrimSpace(root) == "" {
		return fail("证据包目录为空", errors.New("empty root"))
	}
	if checkSignature {
		if err := validateKey(key); err != nil {
			return fail("平台签名密钥无效（不回显密钥）", err)
		}
	}
	fi, err := os.Lstat(root)
	if err != nil {
		return fail("证据包目录不可读", err)
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return fail("证据包根目录必须是真实目录（非符号链接）", errors.New("root not a directory"))
	}

	manifestRaw, err := readRegularFile(filepath.Join(root, ManifestName), maxManifestBytes)
	if err != nil {
		return fail("manifest.json 缺失或异常", err)
	}
	sigRaw, err := readRegularFile(filepath.Join(root, SignatureName), maxSignatureBytes)
	if err != nil {
		return fail("bundle.sig 缺失或异常", err)
	}

	var env SignatureEnvelope
	if err = json.Unmarshal(sigRaw, &env); err != nil {
		return fail("bundle.sig 解析失败", err)
	}
	if env.SchemaVersion != SchemaVersion || env.PayloadType != PayloadType || env.KeyID != KeyID {
		return fail("签名信封版本/类型/keyid 不匹配", errors.New("signature envelope metadata mismatch"))
	}
	if len(env.Signatures) != 1 || env.Signatures[0].KeyID != KeyID {
		return fail("签名条目不合法", errors.New("signature entries invalid"))
	}
	payload, err := base64.StdEncoding.DecodeString(env.Payload)
	if err != nil {
		return fail("签名信封 payload 编码非法", err)
	}
	// 强绑定：签名载荷必须就是磁盘上的 manifest.json 原始字节，任何空白/字段篡改都会失败。
	if !hmac.Equal(payload, manifestRaw) {
		return fail("manifest.json 与已签名 payload 不一致", errors.New("manifest payload mismatch"))
	}
	sigBytes, err := base64.StdEncoding.DecodeString(env.Signatures[0].Sig)
	if err != nil || len(sigBytes) != sha256.Size {
		return fail("签名长度或编码非法", errors.New("invalid signature encoding"))
	}
	if checkSignature {
		want := computeSignature(manifestRaw, key)
		if !hmac.Equal(sigBytes, want) {
			return fail("HMAC 签名验真失败", errors.New("signature mismatch"))
		}
	}

	var m Manifest
	if err = json.Unmarshal(manifestRaw, &m); err != nil {
		return fail("manifest.json 解析失败", err)
	}
	if err = validateManifest(m); err != nil {
		return fail("manifest.json 内容不合法: "+err.Error(), err)
	}

	actual, err := scanBundleFiles(root)
	if err != nil {
		return fail("证据包目录扫描失败: "+err.Error(), err)
	}
	if len(actual) != len(m.Files) {
		return fail(fmt.Sprintf("成员文件集合不一致（清单 %d 个，磁盘 %d 个）", len(m.Files), len(actual)), errors.New("file count mismatch"))
	}
	// 一次建路径→下标索引 + 预计算全部叶哈希：消除逐叶 indexOfFile 的 O(n²)
	// 线性查找与随后 MerkleRoot 对叶哈希的重复计算（校验口径零放宽）。
	index := make(map[string]int, len(m.Files))
	leaves := make([][]byte, len(m.Files))
	for i, e := range m.Files {
		index[e.Path] = i
		leaves[i] = leafHash(e)
	}
	for _, e := range m.Files {
		got, ok := actual[e.Path]
		if !ok {
			return fail("清单成员在磁盘缺失: "+e.Path, errors.New("missing member"))
		}
		if got.sha256 != e.SHA256 || got.length != e.Length {
			return fail("成员 SHA-256/长度与清单不符: "+e.Path, errors.New("member hash mismatch"))
		}
		idx := index[e.Path]
		if err = verifyInclusionProof(leaves[idx], m.Proofs[idx], m.MerkleRoot); err != nil {
			return fail("Merkle 包含证明验证失败: "+e.Path, err)
		}
	}
	// 除逐叶包含证明外，从已计算的全部叶重算全树根，防止重排/增删叶或伪造证明。
	recomputed, _, err := merkleTreeFromLeaves(leaves)
	if err != nil {
		return fail("Merkle 根重算失败", err)
	}
	if hex.EncodeToString(recomputed) != m.MerkleRoot {
		return fail("Merkle 根与清单不一致", errors.New("merkle root mismatch"))
	}

	return &VerifyReport{
		OK:              true,
		FindingID:       m.FindingID,
		MerkleRoot:      m.MerkleRoot,
		FileCount:       len(m.Files),
		SignatureDomain: SignatureDomain,
	}, nil
}

func validateManifest(m Manifest) error {
	if m.SchemaVersion != SchemaVersion || m.Domain != SignatureDomain ||
		m.HashAlgorithm != HashAlgorithm || m.MerkleRule != MerkleRule {
		return errors.New("版本/域/算法/Merkle 规则不匹配")
	}
	if m.FindingID <= 0 {
		return errors.New("finding_id 非法")
	}
	if !isHexDigest(m.MerkleRoot) {
		return errors.New("merkle_root 非法")
	}
	if len(m.Files) == 0 || len(m.Proofs) != len(m.Files) {
		return errors.New("文件清单或证明数量为空/不匹配")
	}
	for i, e := range m.Files {
		if err := ValidateMemberPath(e.Path); err != nil {
			return err
		}
		if !isHexDigest(e.SHA256) || e.Length < 0 {
			return fmt.Errorf("文件条目校验字段非法: %s", e.Path)
		}
		if i > 0 && m.Files[i-1].Path >= e.Path {
			return fmt.Errorf("文件清单未按路径严格升序: %s", e.Path)
		}
		if len(m.Proofs[i]) > 64 {
			return fmt.Errorf("包含证明层数异常: %s", e.Path)
		}
		for _, step := range m.Proofs[i] {
			if (step.Position != "left" && step.Position != "right") || !isHexDigest(step.Hash) {
				return fmt.Errorf("包含证明步骤非法: %s", e.Path)
			}
		}
	}
	return nil
}

func isHexDigest(s string) bool {
	if len(s) != sha256.Size*2 || strings.ToLower(s) != s {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func verifyInclusionProof(leaf []byte, proof []ProofStep, expectedRoot string) error {
	cur := append([]byte(nil), leaf...)
	for _, step := range proof {
		sibling, err := hex.DecodeString(step.Hash)
		if err != nil || len(sibling) != sha256.Size {
			return errors.New("非法兄弟哈希")
		}
		switch step.Position {
		case "left":
			cur = nodeHash(sibling, cur)
		case "right":
			cur = nodeHash(cur, sibling)
		default:
			return errors.New("非法兄弟位置")
		}
	}
	if hex.EncodeToString(cur) != expectedRoot {
		return errors.New("包含证明未归约到已签名的 Merkle 根")
	}
	return nil
}

type fileDigest struct {
	sha256 string
	length int64
}

// scanBundleFiles 只读遍历包目录；遇到符号链接、异常文件类型、非法路径或重复文件立即拒绝。
func scanBundleFiles(root string) (map[string]fileDigest, error) {
	out := map[string]fileDigest{}
	err := filepath.WalkDir(root, func(full string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if full == root {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: 检测到符号链接", ErrInvalidPath)
		}
		rel, err := filepath.Rel(root, full)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !strings.Contains(rel, "/") && (rel == ManifestName || rel == SignatureName) {
			if !d.Type().IsRegular() || d.Type()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: 包元文件必须为常规文件", ErrInvalidPath)
			}
			return nil // 包元文件由调用方单独处理
		}
		if err = ValidateMemberPath(rel); err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%w: 非常规文件 %s", ErrInvalidPath, rel)
		}
		if _, exists := out[rel]; exists {
			return fmt.Errorf("%w: 重复成员路径 %s", ErrInvalidPath, rel)
		}
		digest, err := hashRegularFile(full, maxMemberBytes)
		if err != nil {
			return err
		}
		out[rel] = digest
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func readRegularFile(p string, limit int64) ([]byte, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%w: 非常规/符号链接文件", ErrInvalidPath)
	}
	if fi.Size() < 0 || fi.Size() > limit {
		return nil, fmt.Errorf("文件大小 %d 超出上限 %d", fi.Size(), limit)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("文件读取超出上限 %d", limit)
	}
	return body, nil
}

func hashRegularFile(p string, limit int64) (fileDigest, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return fileDigest{}, err
	}
	if !fi.Mode().IsRegular() || fi.Mode()&os.ModeSymlink != 0 {
		return fileDigest{}, fmt.Errorf("%w: 非常规/符号链接文件", ErrInvalidPath)
	}
	if fi.Size() < 0 || fi.Size() > limit {
		return fileDigest{}, fmt.Errorf("文件大小 %d 超出上限 %d", fi.Size(), limit)
	}
	f, err := os.Open(p)
	if err != nil {
		return fileDigest{}, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, limit+1))
	if err != nil {
		return fileDigest{}, err
	}
	if n > limit {
		return fileDigest{}, fmt.Errorf("文件读取超出上限 %d", limit)
	}
	return fileDigest{sha256: hex.EncodeToString(h.Sum(nil)), length: n}, nil
}
