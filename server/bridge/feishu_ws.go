package bridge

// 飞书开放平台长连接通道（D-14-W2，0.15.161）。
//
// 零端口纪律：本机主动向外建连飞书长连接网关，不监听不开洞。凭据注入形态
// （人工决策 #4）：env `ARTEX_BRIDGE_FEISHU_*` 或同名 `*_FILE` secret 文件
// （_FILE 优先）。无凭据 Connect 返回 ErrNoCredentials 通道禁用。
//
// 验签序（卡面安全要求）：签名/凭证校验在解析业务字段**之前**——先校验
// verification token，再 AES 解密（解密失败即丢弃），之后才允许解析业务文本。
// 通道铁律：只解析 [reartex-esc-N] + approve/reject 二词，其余语义内容一律
// 不进入 InboundCommand（裁决唯一出口是 Dispatcher.Dispatch）。
//
// 真实连通性不做（无凭据/不发送真实消息，卡面测试口径）：本文件只含可离线
// 单测的验签/解密/解析面；长连接泵的 Serve 循环由装配点在凭据就绪后接入，
// 消费本文件的 Verify→Decrypt→Parse→Dispatch 管道。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// FeishuConfig 是飞书通道凭据（全部来自 env / *_FILE secret 文件）。
type FeishuConfig struct {
	AppID       string
	AppSecret   string
	EncryptKey  string
	VerifyToken string
}

// LoadFeishuConfig 读凭据：`ARTEX_BRIDGE_FEISHU_<NAME>` env，或同名 `_FILE`
// 文件（优先）。任何一项缺失即为空串；Ready() 由调用方判定。
func LoadFeishuConfig() FeishuConfig {
	return FeishuConfig{
		AppID:       readSecret("ARTEX_BRIDGE_FEISHU_APP_ID"),
		AppSecret:   readSecret("ARTEX_BRIDGE_FEISHU_APP_SECRET"),
		EncryptKey:  readSecret("ARTEX_BRIDGE_FEISHU_ENCRYPT_KEY"),
		VerifyToken: readSecret("ARTEX_BRIDGE_FEISHU_VERIFY_TOKEN"),
	}
}

// Ready 报告凭据是否齐备（缺任一项 = 通道禁用）。
func (c FeishuConfig) Ready() bool {
	return c.AppID != "" && c.AppSecret != "" && c.EncryptKey != "" && c.VerifyToken != ""
}

// readSecret 读 env 或其 _FILE 版本（_FILE 优先，内容去首尾空白；绝不回显值）。
func readSecret(name string) string {
	if p := os.Getenv(name + "_FILE"); p != "" {
		if b, err := os.ReadFile(p); err == nil {
			return strings.TrimSpace(string(b))
		}
		return ""
	}
	return strings.TrimSpace(os.Getenv(name))
}

// VerifyFeishuToken 是验签第一步：verification token 必须先于一切业务解析。
func VerifyFeishuToken(cfg FeishuConfig, gotToken string) error {
	if !cfg.Ready() {
		return ErrNoCredentials
	}
	if gotToken != cfg.VerifyToken {
		return fmt.Errorf("feishu: verification token 不匹配，事件丢弃")
	}
	return nil
}

// FeishuDecrypt 按飞书开放平台事件加密口径解密：key = md5(encrypt_key)，
// AES-256-CBC + PKCS7 去填充。解密失败即丢弃（验签面的一部分）。
func FeishuDecrypt(encryptKey, cipherB64 string) ([]byte, error) {
	if encryptKey == "" || cipherB64 == "" {
		return nil, fmt.Errorf("feishu: 加密事件为空，丢弃")
	}
	key := md5.Sum([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, fmt.Errorf("feishu: cipher 初始化失败: %w", err)
	}
	raw, err := base64.StdEncoding.DecodeString(cipherB64)
	if err != nil || len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("feishu: 密文非法，丢弃")
	}
	mode := cipher.NewCBCDecrypter(block, key[:aes.BlockSize])
	plain := make([]byte, len(raw))
	mode.CryptBlocks(plain, raw)
	pad := int(plain[len(plain)-1])
	if pad <= 0 || pad > aes.BlockSize || pad > len(plain) {
		return nil, fmt.Errorf("feishu: 填充非法，丢弃")
	}
	return plain[:len(plain)-pad], nil
}

// FeishuChallenge 从 url_verification 事件提取 challenge 回执（握手面，
// 不进入 Dispatch）。
func FeishuChallenge(event []byte) (challenge string, isVerify bool) {
	var p struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(event, &p); err != nil || p.Type != "url_verification" {
		return "", false
	}
	return p.Challenge, true
}

// escRe 是升级单引用的唯一合法形态（W3 邮件同款）：[reartex-esc-123] 或
// reartex-esc-123。
var escRe = regexp.MustCompile(`reartex-esc-(\d+)`)

// ParseFeishuCommand 从已解密事件文本解析入站指令：必须同时含升级单引用与
// approve/reject 二词；其余内容（自由文本/shell 语句）一律忽略。
// sender 用飞书 open_id（allowlist 校验在 Dispatcher）。
func ParseFeishuCommand(sender, text string) (InboundCommand, bool) {
	m := escRe.FindStringSubmatch(text)
	if m == nil {
		return InboundCommand{}, false
	}
	action, ok := parseActionWord(text)
	if !ok {
		return InboundCommand{}, false
	}
	id := int64(0)
	for _, c := range []byte(m[1]) {
		id = id*10 + int64(c-'0')
	}
	return InboundCommand{Channel: "feishu_ws", Sender: sender, EscalationID: id, Action: action, Actor: sender}, true
}

// parseActionWord 只认 approve/reject 二词（大小写敏感精确匹配，与 W1 白名单
// 口径一致）；其余一律拒绝。
func parseActionWord(text string) (string, bool) {
	for _, field := range strings.Fields(text) {
		switch field {
		case "approve", "reject":
			return field, true
		}
	}
	return "", false
}
