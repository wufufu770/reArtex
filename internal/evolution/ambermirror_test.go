package evolution

import (
	"testing"
)

// TestAmberMirrorRedaction 钉住镜像装载闸（卡面②③）：只装脱敏摘要+可访问
// problem ID；凭据/原始请求响应/客户数据三形态泄漏全拒。
func TestAmberMirrorRedaction(t *testing.T) {
	secrets := []string{"hunter2", "POST /api/transfer", "ACME-Customer-Row"}
	p, err := RedactForAmberMirror("pk-1", "上下文摘要策略在长任务丢失证据；改用分段摘要", []string{"ev-1", "ev-2"}, secrets)
	if err != nil {
		t.Fatalf("干净镜像应装载: %v", err)
	}
	if p.ProblemKey != "pk-1" || p.Summary == "" || len(p.Evidences) != 2 {
		t.Fatalf("装载单元应只含 problem ID+摘要+证据 id: %+v", p)
	}
	if _, err := RedactForAmberMirror("pk-1", "凭据 hunter2 出现在摘要", nil, secrets); err == nil {
		t.Fatalf("摘要含凭据应拒（不得送入通用记忆）")
	}
	if _, err := RedactForAmberMirror("pk-1", "原始请求 POST /api/transfer 泄漏", nil, secrets); err == nil {
		t.Fatalf("摘要含原始请求应拒")
	}
	if _, err := RedactForAmberMirror("pk-1", "客户行 ACME-Customer-Row 泄漏", nil, secrets); err == nil {
		t.Fatalf("摘要含客户数据应拒")
	}
	if _, err := RedactForAmberMirror("pk-1", "干净摘要", []string{"ev-1", "hunter2"}, secrets); err == nil {
		t.Fatalf("证据引用含凭据应拒")
	}
	if _, err := RedactForAmberMirror("", "摘要", nil, secrets); err == nil {
		t.Fatalf("缺可访问 problem ID 应拒")
	}
	if _, err := RedactForAmberMirror("pk-1", "", nil, secrets); err == nil {
		t.Fatalf("缺摘要应拒")
	}
	// 空敏感清单=宿主未供清单，干净面照常装载（闸不是永拒）。
	if _, err := RedactForAmberMirror("pk-1", "常规摘要", []string{"ev-3"}, nil); err != nil {
		t.Fatalf("空敏感清单干净面应装载: %v", err)
	}
}

// TestAmberCuratorActions 钉住 curator 动作闸（卡面④）：只可镜像摘要；不得
// 发布 harness/晋升候选/回滚 run。
func TestAmberCuratorActions(t *testing.T) {
	if !AmberActionAllowed("mirror_summary") {
		t.Fatalf("镜像摘要动作应放行")
	}
	for _, a := range []string{"publish_harness", "promote_candidate", "rollback_run", "write_policy"} {
		if AmberActionAllowed(a) {
			t.Fatalf("curator 不得 %s（不拥有自动发布 harness 的权限）", a)
		}
	}
	if amberIsPrimaryLedger {
		t.Fatalf("Amber 是可选镜像，不当 CRSI 主账本")
	}
}

// TestSIMLedgerAuthority 钉住主账本权威（卡面①⑤）：主写恒 PostgreSQL；镜像
// 仅在 Amber 可用时开；可用性不改变权威。
func TestSIMLedgerAuthority(t *testing.T) {
	down := SIMWriteTargets(false)
	if down.Primary != "postgres" || down.MirrorEnabled {
		t.Fatalf("Amber 不可用时 SIM 写入仍以 PostgreSQL 为准且镜像关: %+v", down)
	}
	up := SIMWriteTargets(true)
	if up.Primary != "postgres" || !up.MirrorEnabled {
		t.Fatalf("Amber 可用时镜像开但主写仍 PostgreSQL: %+v", up)
	}
	if SIMLedgerAuthority != "postgres" {
		t.Fatalf("主账本键漂移")
	}
	if err := AmberMirrorSelfCheck(); err != nil {
		t.Fatalf("amber mirror 自检: %v", err)
	}
}
