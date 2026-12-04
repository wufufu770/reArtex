package bridge

// WeCom 入站通道（D-14-W2，0.15.161）。
//
// 零端口纪律：外发复用 notify/wecom.go 既有 webhook；入站由本机主动拉取，
// 不新开公网监听。凭据注入（人工决策 #4）：env `ARTEX_BRIDGE_WECOM_*` 或
// 同名 `*_FILE` secret 文件（_FILE 优先）；无凭据通道禁用。
//
// 验签序（卡面安全要求）：msg_signature 校验（企业微信口径
// sha1(sort(token, timestamp, nonce, encrypt))）在解密与业务解析之前；
// AES-256-CBC（EncodingAESKey 43 字符 + "=" base64 解码），明文 =
// random(16) + msg_len(4, 大端) + msg + receiveid，receiveid 必须等于 corpID。
// 业务解析只认 [reartex-esc-N] + approve/reject 二词。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
)

// WeComConfig 是企业微信通道凭据。
type WeComConfig struct {
	Token          string
	CorpID         string
	EncodingAESKey string // 43 字符
}

// LoadWeComConfig 读凭据（env / *_FILE，_FILE 优先）。
func LoadWeComConfig() WeComConfig {
	return WeComConfig{
		Token:          readSecret("ARTEX_BRIDGE_WECOM_TOKEN"),
		CorpID:         readSecret("ARTEX_BRIDGE_WECOM_CORP_ID"),
		EncodingAESKey: readSecret("ARTEX_BRIDGE_WECOM_ENCODING_AES_KEY"),
	}
}

// Ready 报告凭据是否齐备。
func (c WeComConfig) Ready() bool {
	return c.Token != "" && c.CorpID != "" && c.EncodingAESKey != ""
}

// VerifyWeComSignature 校验 msg_signature = sha1(sort(token,timestamp,nonce,encrypt) 拼接)。
// 验签失败即丢弃，绝不先解密。
func VerifyWeComSignature(cfg WeComConfig, timestamp, nonce, encrypt, msgSignature string) error {
	if !cfg.Ready() {
		return ErrNoCredentials
	}
	parts := []string{cfg.Token, timestamp, nonce, encrypt}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	want := fmt.Sprintf("%x", sum)
	if want != msgSignature {
		return fmt.Errorf("wecom: msg_signature 不匹配，事件丢弃")
	}
	return nil
}

// DecryptWeComMessage 解密并校验 receiveid。密钥 = base64(EncodingAESKey + "=")。
func DecryptWeComMessage(cfg WeComConfig, encryptB64 string) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(cfg.EncodingAESKey + "=")
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("wecom: EncodingAESKey 非法，丢弃")
	}
	raw, err := base64.StdEncoding.DecodeString(encryptB64)
	if err != nil || len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("wecom: 密文非法，丢弃")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("wecom: cipher 初始化失败: %w", err)
	}
	mode := cipher.NewCBCDecrypter(block, key[:aes.BlockSize])
	plain := make([]byte, len(raw))
	mode.CryptBlocks(plain, raw)
	pad := int(plain[len(plain)-1])
	if pad <= 0 || pad > aes.BlockSize || pad > len(plain) {
		return nil, fmt.Errorf("wecom: 填充非法，丢弃")
	}
	plain = plain[:len(plain)-pad]
	if len(plain) < 20 {
		return nil, fmt.Errorf("wecom: 明文过短，丢弃")
	}
	msgLen := binary.BigEndian.Uint32(plain[16:20])
	if int(msgLen)+20 > len(plain) {
		return nil, fmt.Errorf("wecom: 长度域非法，丢弃")
	}
	msg := plain[20 : 20+msgLen]
	receiveID := string(plain[20+msgLen:])
	if receiveID != cfg.CorpID {
		return nil, fmt.Errorf("wecom: receiveid 不匹配，事件丢弃")
	}
	return msg, nil
}

// ParseWeComCommand 从已解密文本解析入站指令（同飞书口径：升级单引用 + 二词动作）。
func ParseWeComCommand(sender, text string) (InboundCommand, bool) {
	cmd, ok := ParseFeishuCommand(sender, text)
	if !ok {
		return InboundCommand{}, false
	}
	cmd.Channel = "wecom"
	return cmd, true
}
