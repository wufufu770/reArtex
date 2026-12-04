package bridge

// D-14-W2 WeCom 通道离线单测（0.15.161）。
// 覆盖卡面：msg_signature 验签（先于解密）/AES 解密与 receiveid 校验/
// ID 绑定/动作白名单。真实连通性不做。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// wecomEncryptRoundTrip 是测试专用加密器（与 DecryptWeComMessage 同口径逆向）。
func wecomEncryptRoundTrip(t *testing.T, cfg WeComConfig, msg, receiveID string) string {
	t.Helper()
	key, err := base64.StdEncoding.DecodeString(cfg.EncodingAESKey + "=")
	if err != nil || len(key) != 32 {
		t.Fatalf("test key 非法: %v", err)
	}
	plain := make([]byte, 16+len(msg)+4+len(receiveID))
	binary.BigEndian.PutUint32(plain[16:20], uint32(len(msg)))
	copy(plain[20:], msg)
	copy(plain[20+len(msg):], receiveID)
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+pad)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	block, _ := aes.NewCipher(key)
	mode := cipher.NewCBCEncrypter(block, key[:aes.BlockSize])
	out := make([]byte, len(padded))
	mode.CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out)
}

// wecomSign 是测试专用签名器（企业微信口径 sha1(sort(token,timestamp,nonce,encrypt))）。
func wecomSign(cfg WeComConfig, timestamp, nonce, encrypt string) string {
	parts := []string{cfg.Token, timestamp, nonce, encrypt}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return fmt.Sprintf("%x", sum)
}

func TestWeComSignatureVerify(t *testing.T) {
	cfg := WeComConfig{Token: "tok", CorpID: "corp1", EncodingAESKey: strings.Repeat("a", 43)}
	encrypt := wecomEncryptRoundTrip(t, cfg, "[reartex-esc-5] reject", "corp1")
	sig := wecomSign(cfg, "1700000000", "nonce1", encrypt)

	if err := VerifyWeComSignature(cfg, "1700000000", "nonce1", encrypt, sig); err != nil {
		t.Fatalf("正确签名应通过: %v", err)
	}
	if err := VerifyWeComSignature(cfg, "1700000000", "nonce1", encrypt, "deadbeef"); err == nil || !strings.Contains(err.Error(), "不匹配") {
		t.Fatalf("签名不匹配必须拒绝: %v", err)
	}
	if err := VerifyWeComSignature(WeComConfig{}, "t", "n", "e", "s"); err == nil {
		t.Fatal("无凭据必须报 ErrNoCredentials")
	}
}

func TestWeComDecryptAndReceiveID(t *testing.T) {
	cfg := WeComConfig{Token: "tok", CorpID: "corp1", EncodingAESKey: strings.Repeat("b", 43)}
	encrypt := wecomEncryptRoundTrip(t, cfg, "[reartex-esc-5] reject", "corp1")

	msg, err := DecryptWeComMessage(cfg, encrypt)
	if err != nil {
		t.Fatalf("解密: %v", err)
	}
	if string(msg) != "[reartex-esc-5] reject" {
		t.Fatalf("明文应还原，实际 %q", string(msg))
	}
	// receiveid 不匹配必须拒绝。
	encryptWrong := wecomEncryptRoundTrip(t, cfg, "hello", "corp_other")
	if _, err := DecryptWeComMessage(cfg, encryptWrong); err == nil || !strings.Contains(err.Error(), "receiveid") {
		t.Fatalf("receiveid 不匹配必须丢弃: %v", err)
	}
}

func TestWeComParseIDBindingAndActionWhitelist(t *testing.T) {
	cmd, ok := ParseWeComCommand("userid_zhang", "reartex-esc-12 approve")
	if !ok {
		t.Fatal("合法指令应解析成功")
	}
	if cmd.Channel != "wecom" || cmd.EscalationID != 12 || cmd.Action != "approve" {
		t.Fatalf("指令绑定异常: %+v", cmd)
	}
	if _, ok := ParseWeComCommand("userid_zhang", "reartex-esc-12 sudo rm -rf /"); ok {
		t.Fatal("shell 内容必须丢弃")
	}
	if _, ok := ParseWeComCommand("userid_zhang", "请批准 reartex-esc-12"); ok {
		t.Fatal("中文别名不进白名单（只认 approve/reject 二词）")
	}
}
