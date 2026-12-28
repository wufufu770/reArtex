package agent

// S3-23B 发现 4 定点回归：scanQuotaErrorBody 8KiB 分块割裂中文 UTF-8
// 与 O(n²) 前缀小写化。断言先于实现落地。

import (
	"bytes"
	"io"
	"runtime"
	"strings"
	"testing"
)

// TestR23EScanQuotaErrorBodyUTF8Boundary 钉住中文配额/否决关键字跨
// 8191/8192 分块边界（UTF-8 序列被劈成两半）仍能正确归一。
func TestR23EScanQuotaErrorBodyUTF8Boundary(t *testing.T) {
	for _, prefix := range []int{8190, 8191} {
		for _, marker := range []string{"余额不足", "额度不足", "额度已用尽", "欠费"} {
			body := strings.Repeat("a", prefix) + marker + strings.Repeat("b", 64)
			head, quota, err := scanQuotaErrorBody(io.NopCloser(strings.NewReader(body)))
			if err != nil {
				t.Fatalf("prefix=%d marker=%s readErr: %v", prefix, marker, err)
			}
			if !quota {
				t.Fatalf("prefix=%d marker=%s 跨 8KiB 边界应归一化为配额耗尽(402)", prefix, marker)
			}
			if len(head) != len(body) || !bytes.Equal(head, []byte(body)) {
				t.Fatalf("prefix=%d marker=%s head 应与原始前 64KiB 一致: got %d want %d", prefix, marker, len(head), len(body))
			}
		}
		// 负向否决关键字同样不得被 UTF-8 分块割裂漏判。
		vetoBody := strings.Repeat("a", prefix) + "[[group-quota]]" + " 余额不足"
		_, quota, err := scanQuotaErrorBody(io.NopCloser(strings.NewReader(vetoBody)))
		if err != nil || quota {
			t.Fatalf("prefix=%d 跨块否决应压制配额判定: quota=%v err=%v", prefix, quota, err)
		}
	}
}

// TestR23EScanQuotaErrorBodyMiBBoundedCost 钉住 1MiB 扫描有界：
// 既不突破 64KiB head 上界，也不因每块重建并小写化整个已扫前缀产生 O(n²) 分配。
func TestR23EScanQuotaErrorBodyMiBBoundedCost(t *testing.T) {
	body := strings.Repeat("x", maxQuotaErrorBodyBytes)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	head, quota, err := scanQuotaErrorBody(io.NopCloser(strings.NewReader(body)))
	runtime.ReadMemStats(&after)
	if err != nil || quota {
		t.Fatalf("纯噪声 1MiB 不应判配额耗尽: quota=%v err=%v", quota, err)
	}
	if len(head) != quotaErrorBodyHeadBytes || !bytes.Equal(head, []byte(body[:quotaErrorBodyHeadBytes])) {
		t.Fatalf("head 应严格等于原始前 64KiB: len=%d", len(head))
	}
	if alloc := after.TotalAlloc - before.TotalAlloc; alloc > 16<<20 {
		t.Fatalf("1MiB 扫描分配 %d bytes，疑似 O(n²) 前缀重建（应增量窗口扫描）", alloc)
	}
}
