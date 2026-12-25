// Package evidencebundle 提供纯离线的证据包 Merkle/签名验真 PoC。
//
// 设计口径与既有 evidence/store.go 的 CAS blob（blobs/<sha256[:2]>/<sha256>.bin）
// 及 report.ExportGeneratedAt 的确定性导出口径兼容；本包纯新增，不改动存量行为。
//
// 格式（全部本地文件，零出网、零子进程）：
//   - manifest.json：按相对路径排序的文件清单（path/sha256/length）+ 逐叶 Merkle 包含证明 + Merkle 根；
//   - bundle.sig：DSSE/in-toto 风格签名信封，以域分离 HMAC-SHA256 对规范 manifest 字节签名；
//   - 其余文件：证据成员文件（可包含 CAS blob 路径）。
//
// Merkle 规则（sorted-leaves-duplicate-odd:v1）：叶按 UTF-8 相对路径字节升序排列；
// 每叶 = SHA256("artex-evidence-leaf-v1\x00" + path + "\x00" + sha256hex + "\x00" + length)；
// 内部节点 = SHA256("artex-evidence-node-v1\x00" + left + right)；奇数个节点时复制末尾
// 节点与自身配对（位置 right），直到只剩一个根。单叶包根即该叶哈希。
//
// TCB 边界：签名密钥是平台侧独立持有的对称密钥，绝不下发 agent/DB/settings，也不写入
// 证据包。本包只保证「篡改可检测」而非「不可伪造」——与平台进程同 UID、可读取同一
// 密钥的持有者能够签发看似合法的假包；防伪造需要独立信任根/非对称密钥或可信执行环境。
package evidencebundle

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const (
	SchemaVersion = "1"
	// SignatureDomain 用于 HMAC 子密钥派生与签名输入域分离，避免跨域误用密钥。
	SignatureDomain = "artex-evidence-bundle-v1"
	PayloadType     = "application/vnd.artex.evidence-bundle.v1+json"
	// KeyID 是公开标识，不是密钥材料；平台侧按此标识管理独立签名密钥。
	KeyID             = "artex-platform-evidence-v1"
	HashAlgorithm     = "sha256"
	MerkleRule        = "sorted-leaves-duplicate-odd:v1"
	ManifestName      = "manifest.json"
	SignatureName     = "bundle.sig"
	MinKeyBytes       = 32
	maxManifestBytes  = 8 << 20
	maxSignatureBytes = 1 << 20
	maxMemberBytes    = 256 << 20
)

var (
	ErrInvalidKey    = errors.New("evidencebundle: invalid platform key")
	ErrInvalidPath   = errors.New("evidencebundle: invalid member path")
	ErrTampered      = errors.New("evidencebundle: bundle verification failed")
	ErrNotReplayable = errors.New("not_replayable")
)

// FileEntry 是清单中的单个成员文件条目，路径为 / 分隔的相对路径。
type FileEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Length int64  `json:"length"`
}

// ProofStep 是 Merkle 包含证明的一层兄弟节点。position 仅取 "left"/"right"。
type ProofStep struct {
	Position string `json:"position"`
	Hash     string `json:"hash"`
}

// Manifest 是包内规范化清单；Proofs 与 Files 同下标对应。
type Manifest struct {
	SchemaVersion string        `json:"schema_version"`
	Domain        string        `json:"domain"`
	FindingID     int64         `json:"finding_id"`
	HashAlgorithm string        `json:"hash_algorithm"`
	MerkleRule    string        `json:"merkle_rule"`
	MerkleRoot    string        `json:"merkle_root"`
	Files         []FileEntry   `json:"files"`
	Proofs        [][]ProofStep `json:"proofs"`
}

// Signature 是 DSSE 风格签名条目；Sig 为 base64 编码的 32 字节 HMAC-SHA256。
type Signature struct {
	KeyID string `json:"keyid"`
	Sig   string `json:"sig"`
}

// SignatureEnvelope 是 bundle.sig 的内容；Payload 为 manifest.json 原始字节的 base64。
type SignatureEnvelope struct {
	SchemaVersion string      `json:"schema_version"`
	PayloadType   string      `json:"payloadType"`
	Payload       string      `json:"payload"`
	KeyID         string      `json:"keyid"`
	Signatures    []Signature `json:"signatures"`
}

// Bundle 描述已落盘证据包；Dir 可直接传给 Verify。Bundle 不持有密钥材料。
type Bundle struct {
	Dir       string            `json:"-"`
	Manifest  Manifest          `json:"manifest"`
	Signature SignatureEnvelope `json:"signature"`
}

// Root 返回证据包根目录，可直接传给 Verify。
func (b *Bundle) Root() string {
	if b == nil {
		return ""
	}
	return b.Dir
}

// Create 在平台侧新建的私有临时目录中写入一个完整证据包并返回其描述。
// 调用方负责在使用完毕后清理 Bundle.Root()；密钥只参与签名计算，绝不会落盘。
func Create(findingID int64, files map[string][]byte, key []byte) (_ *Bundle, err error) {
	if err = validateKey(key); err != nil {
		return nil, err
	}
	if findingID <= 0 {
		return nil, fmt.Errorf("finding_id 必须为正数: %d", findingID)
	}
	if len(files) == 0 {
		return nil, errors.New("证据包至少需要一个成员文件")
	}

	names := make([]string, 0, len(files))
	for p := range files {
		if verr := ValidateMemberPath(p); verr != nil {
			return nil, verr
		}
		names = append(names, p)
	}
	sort.Strings(names)

	entries := make([]FileEntry, 0, len(names))
	for _, p := range names {
		body := files[p]
		if int64(len(body)) > maxMemberBytes {
			return nil, fmt.Errorf("成员文件超过大小上限: %s", p)
		}
		sum := sha256.Sum256(body)
		entries = append(entries, FileEntry{
			Path:   p,
			SHA256: hex.EncodeToString(sum[:]),
			Length: int64(len(body)),
		})
	}

	root, proofs, err := computeMerkleTree(entries)
	if err != nil {
		return nil, err
	}
	m := Manifest{
		SchemaVersion: SchemaVersion,
		Domain:        SignatureDomain,
		FindingID:     findingID,
		HashAlgorithm: HashAlgorithm,
		MerkleRule:    MerkleRule,
		MerkleRoot:    hex.EncodeToString(root),
		Files:         entries,
		Proofs:        proofs,
	}
	manifestBytes, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	env, err := signManifest(manifestBytes, key)
	if err != nil {
		return nil, err
	}
	sigBytes, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}

	dir, err := os.MkdirTemp("", "artex-evidence-bundle-")
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			_ = os.RemoveAll(dir)
		}
	}()

	for _, p := range names {
		if werr := writeBundleFile(dir, p, files[p]); werr != nil {
			return nil, werr
		}
	}
	if err = writeBundleFile(dir, ManifestName, manifestBytes); err != nil {
		return nil, err
	}
	if err = writeBundleFile(dir, SignatureName, sigBytes); err != nil {
		return nil, err
	}

	ok = true
	return &Bundle{Dir: dir, Manifest: m, Signature: env}, nil
}

func validateKey(key []byte) error {
	if len(key) < MinKeyBytes {
		return fmt.Errorf("%w: 平台签名密钥至少需要 %d 字节（不回显密钥）", ErrInvalidKey, MinKeyBytes)
	}
	return nil
}

// ValidateMemberPath 拒绝绝对路径、路径穿越、反斜杠、NUL 字节、保留包元文件名及非规范路径。
func ValidateMemberPath(p string) error {
	return validateMemberPath(p, false)
}

func validateMemberPath(p string, allowReserved bool) error {
	if p == "" || strings.ContainsRune(p, '\x00') || strings.ContainsRune(p, '\\') {
		return fmt.Errorf("%w: 非法路径 %q", ErrInvalidPath, p)
	}
	if filepath.IsAbs(p) || path.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") {
		return fmt.Errorf("%w: 禁止绝对路径 %q", ErrInvalidPath, p)
	}
	if len(p) > 2 && p[1] == ':' && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) {
		return fmt.Errorf("%w: 禁止盘符路径 %q", ErrInvalidPath, p)
	}
	clean := path.Clean(p)
	if clean != p || clean == "." || clean == ".." {
		return fmt.Errorf("%w: 非规范路径 %q", ErrInvalidPath, p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: 路径穿越或空段 %q", ErrInvalidPath, p)
		}
	}
	if !allowReserved && !strings.Contains(p, "/") && (p == ManifestName || p == SignatureName) {
		return fmt.Errorf("%w: 保留包元文件名 %q", ErrInvalidPath, p)
	}
	return nil
}

// writeBundleFile 以 O_EXCL|O_NOFOLLOW 语义写入单个成员文件，拒绝符号链接与已存在文件。
func writeBundleFile(root, rel string, body []byte) error {
	segments := strings.Split(rel, "/")
	if err := validateMemberPath(rel, true); err != nil {
		return err
	}
	cur := root
	for _, seg := range segments[:len(segments)-1] {
		cur = filepath.Join(cur, seg)
		fi, err := os.Lstat(cur)
		if err == nil {
			if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("%w: 路径中存在非目录或符号链接", ErrInvalidPath)
			}
			continue
		}
		if !os.IsNotExist(err) {
			return err
		}
		if err = os.Mkdir(cur, 0o700); err != nil {
			return err
		}
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	if fi, err := os.Lstat(full); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: 禁止覆盖符号链接", ErrInvalidPath)
		}
		return fmt.Errorf("%w: 目标文件已存在", ErrInvalidPath)
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(full, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(body); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func leafHash(e FileEntry) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte("artex-evidence-leaf-v1\x00"))
	_, _ = h.Write([]byte(e.Path))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(e.SHA256))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.FormatInt(e.Length, 10)))
	return h.Sum(nil)
}

func nodeHash(left, right []byte) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte("artex-evidence-node-v1\x00"))
	_, _ = h.Write(left)
	_, _ = h.Write(right)
	return h.Sum(nil)
}

// computeMerkleTree 返回根及每个叶自底向上的包含证明；叶子必须已按路径升序排列。
func computeMerkleTree(entries []FileEntry) ([]byte, [][]ProofStep, error) {
	if len(entries) == 0 {
		return nil, nil, errors.New("空的 Merkle 叶集合")
	}
	for i := 1; i < len(entries); i++ {
		if entries[i-1].Path >= entries[i].Path {
			return nil, nil, fmt.Errorf("Merkle 叶未按路径严格升序: %q >= %q", entries[i-1].Path, entries[i].Path)
		}
	}
	leaves := make([][]byte, len(entries))
	for i, e := range entries {
		leaves[i] = leafHash(e)
	}
	return merkleTreeFromLeaves(leaves)
}

func merkleTreeFromLeaves(leaves [][]byte) ([]byte, [][]ProofStep, error) {
	if len(leaves) == 0 {
		return nil, nil, errors.New("空的 Merkle 叶集合")
	}
	level := make([][]byte, len(leaves))
	copy(level, leaves)
	// groups[i] 列出当前层第 i 个节点覆盖的原始叶下标，用于把同一层兄弟步骤
	// 追加到该子树下每一片叶的包含证明中。
	groups := make([][]int, len(leaves))
	for i := range groups {
		groups[i] = []int{i}
	}
	proofs := make([][]ProofStep, len(leaves))
	for len(level) > 1 {
		next := make([][]byte, (len(level)+1)/2)
		nextGroups := make([][]int, len(next))
		for parent := 0; parent < len(next); parent++ {
			leftIdx := 2 * parent
			rightIdx := leftIdx + 1
			left := level[leftIdx]
			right := left // 奇数末尾节点复制自身与自身配对
			covered := append([]int(nil), groups[leftIdx]...)
			if rightIdx < len(level) {
				right = level[rightIdx]
				covered = append(covered, groups[rightIdx]...)
			}
			leftStep := ProofStep{Position: "right", Hash: hex.EncodeToString(right)}
			for _, leafIdx := range groups[leftIdx] {
				proofs[leafIdx] = append(proofs[leafIdx], leftStep)
			}
			if rightIdx < len(level) {
				rightStep := ProofStep{Position: "left", Hash: hex.EncodeToString(left)}
				for _, leafIdx := range groups[rightIdx] {
					proofs[leafIdx] = append(proofs[leafIdx], rightStep)
				}
			}
			next[parent] = nodeHash(left, right)
			nextGroups[parent] = covered
		}
		level = next
		groups = nextGroups
	}
	return level[0], proofs, nil
}

// MerkleRoot 按确定性规则计算给定清单（要求已按路径升序）的 Merkle 根十六进制串。
func MerkleRoot(entries []FileEntry) (string, error) {
	root, _, err := computeMerkleTree(entries)
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(root), nil
}

func deriveSigningKey(key []byte) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(SignatureDomain + "/hmac-sha256-subkey"))
	return m.Sum(nil)
}

// dssePAE 遵循 DSSE v1 的 PAE 编码，并在最外层叠加包签名域实现域分离。
func dssePAE(payload []byte) []byte {
	prefix := fmt.Sprintf("DSSEv1 %d %s %d ", len(PayloadType), PayloadType, len(payload))
	out := make([]byte, 0, len(SignatureDomain)+1+len(prefix)+len(payload))
	out = append(out, SignatureDomain...)
	out = append(out, 0)
	out = append(out, prefix...)
	out = append(out, payload...)
	return out
}

func computeSignature(manifestBytes, key []byte) []byte {
	m := hmac.New(sha256.New, deriveSigningKey(key))
	_, _ = m.Write(dssePAE(manifestBytes))
	return m.Sum(nil)
}

func signManifest(manifestBytes, key []byte) (SignatureEnvelope, error) {
	if err := validateKey(key); err != nil {
		return SignatureEnvelope{}, err
	}
	sig := computeSignature(manifestBytes, key)
	return SignatureEnvelope{
		SchemaVersion: SchemaVersion,
		PayloadType:   PayloadType,
		Payload:       base64.StdEncoding.EncodeToString(manifestBytes),
		KeyID:         KeyID,
		Signatures:    []Signature{{KeyID: KeyID, Sig: base64.StdEncoding.EncodeToString(sig)}},
	}, nil
}
