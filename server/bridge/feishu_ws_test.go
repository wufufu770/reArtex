package bridge

// D-14-W2 飞书通道离线单测（0.15.161）。
// 覆盖卡面：验签（token 校验先于业务解析）/ID 绑定/动作白名单/加密往返/
// url_verification 握手/无凭据禁用。真实连通性不做。

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"encoding/base64"
	"strings"
	"testing"
)

// feishuEncryptRoundTrip 是测试专用加密器（与 FeishuDecrypt 同一口径逆向）。
func feishuEncryptRoundTrip(t *testing.T, encryptKey, plain string) string {
	t.Helper()
	key := md5.Sum([]byte(encryptKey))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatalf("cipher: %v", err)
	}
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	padded := make([]byte, len(plain)+pad)
	copy(padded, plain)
	for i := len(plain); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	mode := cipher.NewCBCEncrypter(block, key[:aes.BlockSize])
	out := make([]byte, len(padded))
	mode.CryptBlocks(out, padded)
	return base64.StdEncoding.EncodeToString(out)
}

func TestFeishuTokenVerifyBeforeParse(t *testing.T) {
	cfg := FeishuConfig{AppID: "cli_a", AppSecret: "s", EncryptKey: "enc-key-1", VerifyToken: "vt_ok"}
	if err := VerifyFeishuToken(cfg, "vt_ok"); err != nil {
		t.Fatalf("正确 token 应通过: %v", err)
	}
	if err := VerifyFeishuToken(cfg, "vt_bad"); err == nil || !strings.Contains(err.Error(), "不匹配") {
		t.Fatalf("token 不匹配必须拒绝: %v", err)
	}
	// 无凭据通道禁用。
	if err := VerifyFeishuToken(FeishuConfig{}, "vt_ok"); err == nil {
		t.Fatal("无凭据必须报 ErrNoCredentials")
	}
}

func TestFeishuDecryptAndChallenge(t *testing.T) {
	const key = "enc-key-1"
	plain := `{"type":"url_verification","challenge":"chk_abc"}`
	cipherB64 := feishuEncryptRoundTrip(t, key, plain)

	// 篡改密文必须拒绝。
	if _, err := FeishuDecrypt(key, cipherB64[:len(cipherB64)-4]+"AAAA"); err == nil {
		t.Fatal("篡改密文必须解密失败丢弃")
	}
	// 密钥不匹配必须拒绝。
	if _, err := FeishuDecrypt("other-key", cipherB64); err == nil {
		t.Fatal("密钥不匹配必须解密失败丢弃")
	}

	got, err := FeishuDecrypt(key, cipherB64)
	if err != nil {
		t.Fatalf("解密: %v", err)
	}
	challenge, isVerify := FeishuChallenge(got)
	if !isVerify || challenge != "chk_abc" {
		t.Fatalf("url_verification 提取异常: %q %v", challenge, isVerify)
	}
	if _, isVerify := FeishuChallenge([]byte(`{"type":"event"}`)); isVerify {
		t.Fatal("普通事件不得当成握手")
	}
}

func TestFeishuParseIDBindingAndActionWhitelist(t *testing.T) {
	cmd, ok := ParseFeishuCommand("ou_admin_1", "[reartex-esc-77] approve")
	if !ok {
		t.Fatal("合法指令应解析成功")
	}
	if cmd.EscalationID != 77 || cmd.Action != "approve" || cmd.Channel != "feishu_ws" || cmd.Sender != "ou_admin_1" {
		t.Fatalf("指令绑定异常: %+v", cmd)
	}
	// 有 ID 无动作词 → 丢弃。
	if _, ok := ParseFeishuCommand("ou_admin_1", "reartex-esc-77 请执行 restart 逻辑"); ok {
		t.Fatal("白名单外动作必须丢弃")
	}
	// 有动作无 ID → 丢弃。
	if _, ok := ParseFeishuCommand("ou_admin_1", "approve 立即"); ok {
		t.Fatal("无升级单引用必须丢弃")
	}
	// 任意 shell 语句 → 丢弃（非白名单语义内容不进入 InboundCommand）。
	if _, ok := ParseFeishuCommand("ou_admin_1", "run `rm -rf /` reartex-esc-9"); ok {
		t.Fatal("shell 内容必须丢弃")
	}
}
