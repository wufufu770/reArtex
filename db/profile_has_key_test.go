package db

// LLM-CHANNEL-KEY-1（0.18.129）：ProfileHasKey 必须同时认明文过渡列与加密列。
// 独立新文件，不改既有测试。

import (
	"fmt"
	"testing"
	"time"
)

func TestProfileHasKey(t *testing.T) {
	d, _, _ := testSetup(t)
	suffix := fmt.Sprintf("%d", time.Now().UnixNano())

	plain := &LLMProfile{Name: "haskey-plain-" + suffix, Format: "openai", BaseURL: "https://haskey.example/v1", Model: "m", APIKey: "plain-key"}
	plainID, err := d.SaveProfile(plain)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteProfile(plainID) })

	noKey := &LLMProfile{Name: "haskey-none-" + suffix, Format: "openai", BaseURL: "https://haskey.example/v1", Model: "m"}
	noKeyID, err := d.SaveProfile(noKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteProfile(noKeyID) })

	if has, err := d.ProfileHasKey(plainID); err != nil || !has {
		t.Fatalf("明文 key 应判有: has=%v err=%v", has, err)
	}
	if has, err := d.ProfileHasKey(noKeyID); err != nil || has {
		t.Fatalf("无 key 应判无: has=%v err=%v", has, err)
	}
	// 不存在的 id：false, nil（不报错）。
	if has, err := d.ProfileHasKey(9_999_999_999); err != nil || has {
		t.Fatalf("不存在应 false,nil: has=%v err=%v", has, err)
	}
}
