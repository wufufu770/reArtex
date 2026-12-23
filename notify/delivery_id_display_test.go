package notify

// NOTIF-IDEM-1c（0.18.107）：delivery_id 展示面。复用既有 singleMsg 夹具，
// 不改既有测试；只在 DeliveryID>0 时输出，零值必须与旧渲染逐字一致。

import (
	"encoding/json"
	"strings"
	"testing"
)

func renderAll(t *testing.T, m Message) map[string]string {
	t.Helper()
	md, _ := markdownBody(m, 1<<20)
	tg, _ := telegramHTML(m)
	card, _ := feishuCard(m)
	cardJSON, err := json.Marshal(card)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"markdown": md,
		"html":     htmlBody(m, 1<<20),
		"telegram": tg,
		"feishu":   string(cardJSON),
	}
}

func TestDeliveryIDShownInRenderers(t *testing.T) {
	m := singleMsg()
	m.Items[0].DeliveryID = 77
	got := renderAll(t, m)
	want := map[string]string{
		"markdown": "**投递 ID**：77",
		"html":     "投递 ID：77",
		"telegram": "投递 ID</b>：77",
		"feishu":   "投递 ID",
	}
	for name, out := range got {
		if !strings.Contains(out, want[name]) {
			t.Fatalf("%s 渲染缺 %q：\n%s", name, want[name], out)
		}
	}
}

func TestDeliveryIDHiddenWhenZero(t *testing.T) {
	got := renderAll(t, singleMsg())
	for name, out := range got {
		if strings.Contains(out, "投递 ID") {
			t.Fatalf("%s 在 DeliveryID=0 时不得输出投递 ID：\n%s", name, out)
		}
	}
}
