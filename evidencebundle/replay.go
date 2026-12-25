package evidencebundle

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// fail-closed replay 契约的 recorded 键名与包内证据文件路径。
// 出网判定与谓词结论以独立成员文件固化，CAS blob 路径口径与 evidence/store.go 一致。
const (
	ContractKeyFindingID      = "finding_id"
	ContractKeyEgressDecision = "egress_decision"
	ContractKeyPredicate      = "predicate_result"
	ContractKeyBlobHash       = "blob_hash"

	ContractFileEgressDecision = "replay/egress_decision"
	ContractFilePredicate      = "replay/predicate_result"
)

// CASBlobPath 返回与 evidence/store.go hashPath 相同的相对 CAS blob 路径。
func CASBlobPath(sha256Hex string) (string, error) {
	if !isHexDigest(sha256Hex) {
		return "", fmt.Errorf("非法 CAS blob SHA-256: %q", sha256Hex)
	}
	return "blobs/" + sha256Hex[:2] + "/" + sha256Hex + ".bin", nil
}

// CheckReplayContract 只读检查 fail-closed replay 契约：出网判定一致、谓词结论一致、
// 清单/Merkle/成员哈希/CAS blob hash 一致。
//
// 本函数不接收平台签名密钥，因此绝不可能完成 HMAC 验真；即便结构校验全部通过，
// 也一律返回 not_replayable，绝不输出 pass。平台侧持有独立密钥时应调用
// CheckReplayContractWithKey 做 Merkle+签名全验真。
func CheckReplayContract(bundleDir string, recorded map[string]string) error {
	return checkReplayContract(bundleDir, recorded, nil, false)
}

// CheckReplayContractWithKey 是平台侧带独立签名密钥的只读全量 replay 契约检查。
// 只有 Merkle、HMAC 签名、出网判定、谓词结论与 CAS blob hash 全部一致才返回 nil；
// 缺证据或任一不一致均返回包装了 ErrNotReplayable 的错误。
func CheckReplayContractWithKey(bundleDir string, recorded map[string]string, key []byte) error {
	return checkReplayContract(bundleDir, recorded, key, true)
}

func checkReplayContract(bundleDir string, recorded map[string]string, key []byte, checkSignature bool) error {
	notReplayable := func(format string, args ...any) error {
		return fmt.Errorf("%w: %s", ErrNotReplayable, fmt.Sprintf(format, args...))
	}
	if len(recorded) == 0 {
		return notReplayable("缺少 replay 记录")
	}
	for _, k := range []string{
		ContractKeyFindingID, ContractKeyEgressDecision,
		ContractKeyPredicate, ContractKeyBlobHash,
	} {
		if strings.TrimSpace(recorded[k]) == "" {
			return notReplayable("缺少 replay 记录字段 %s", k)
		}
	}
	if !isHexDigest(recorded[ContractKeyBlobHash]) {
		return notReplayable("blob_hash 不是合法 SHA-256")
	}

	// 1) 验真：无密钥时仅做结构与 Merkle 校验，但结果同样不判通过。
	var report *VerifyReport
	if checkSignature {
		var err error
		report, err = Verify(bundleDir, key)
		if err != nil {
			return notReplayable("证据包验真失败: %v", err)
		}
	} else {
		var err error
		report, err = verifyBundle(bundleDir, nil, false)
		if err != nil {
			return notReplayable("证据包完整性校验失败: %v", err)
		}
	}
	if report == nil || !report.OK {
		return notReplayable("证据包未通过验真")
	}
	if fmt.Sprint(report.FindingID) != strings.TrimSpace(recorded[ContractKeyFindingID]) {
		return notReplayable("finding_id 与已签名清单不一致")
	}

	// 2) 出网判定与谓词结论必须与记录逐字一致（不允许空值或大小写模糊匹配）。
	egress, err := readContractValue(bundleDir, ContractFileEgressDecision)
	if err != nil {
		return notReplayable("缺少出网判定证据: %v", err)
	}
	if egress != strings.TrimSpace(recorded[ContractKeyEgressDecision]) {
		return notReplayable("出网判定不一致")
	}
	predicate, err := readContractValue(bundleDir, ContractFilePredicate)
	if err != nil {
		return notReplayable("缺少谓词结论证据: %v", err)
	}
	if predicate != strings.TrimSpace(recorded[ContractKeyPredicate]) {
		return notReplayable("谓词结论不一致")
	}

	// 3) CAS blob 路径与哈希必须与记录一致（Verify 已核对成员字节与清单/SHA-256）。
	blobPath, err := CASBlobPath(recorded[ContractKeyBlobHash])
	if err != nil {
		return notReplayable("%v", err)
	}
	digest, err := hashRegularFile(filepath.Join(bundleDir, filepath.FromSlash(blobPath)), maxMemberBytes)
	if err != nil {
		return notReplayable("缺少 CAS blob 证据: %v", err)
	}
	if digest.sha256 != recorded[ContractKeyBlobHash] {
		return notReplayable("CAS blob hash 不一致")
	}

	if !checkSignature {
		return notReplayable("缺少平台签名密钥，无法完成 HMAC 验真")
	}
	return nil
}

func readContractValue(root, rel string) (string, error) {
	body, err := readRegularFile(filepath.Join(root, filepath.FromSlash(rel)), maxMemberBytes)
	if err != nil {
		return "", err
	}
	val := strings.TrimSpace(string(body))
	if val == "" || strings.ContainsRune(val, '\x00') {
		return "", errors.New("契约结论为空或含 NUL 字节")
	}
	return val, nil
}
