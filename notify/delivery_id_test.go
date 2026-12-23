package notify

// NOTIF-IDEM-1b（0.18.98）：Webhook 默认模板按条件输出 delivery_id。
// 复用既有 singleMsg/batchMsg 夹具（channels_test.go），不改既有测试。

import (
	"strings"
	"testing"
)

func TestWebhookDeliveryIDRenderedWhenPresent(t *testing.T) {
	m := singleMsg()
	m.Items[0].DeliveryID = 42
	body, err := renderWebhookBody("", m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"delivery_id": 42`) {
		t.Fatalf("默认模板应输出 delivery_id: 42，实际:\n%s", body)
	}
}

func TestWebhookDeliveryIDOmittedWhenZero(t *testing.T) {
	m := singleMsg()
	body, err := renderWebhookBody("", m)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(body, "delivery_id") {
		t.Fatalf("DeliveryID=0 时不得输出 delivery_id，实际:\n%s", body)
	}
}

func TestWebhookBatchDeliveryIDsAlign(t *testing.T) {
	m := batchMsg(2)
	if len(m.Items) < 2 {
		t.Fatalf("batchMsg 夹具应有至少 2 条，实际 %d", len(m.Items))
	}
	m.Items[0].DeliveryID = 101
	m.Items[1].DeliveryID = 102
	body, err := renderWebhookBody("", m)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, `"delivery_id": 101`) || !strings.Contains(body, `"delivery_id": 102`) {
		t.Fatalf("汇总消息应逐项对齐 delivery_id，实际:\n%s", body)
	}
}
