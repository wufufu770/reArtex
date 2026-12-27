package shellcmd_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/internal/shellcmd"
	"github.com/Autumn-27/artex/internal/sod"
	"github.com/Autumn-27/artex/internal/sodpolicy"
)

// Step3 十六轮 A 分片（A16-P1-1 / A16-P2-1 / A16-P2-2，Tier-0，需 A-16）：
//   - curl 方法值带引号绕过锁定基线与 httpNotGetRe，使情报源白名单下
//     ClassIntelSource(priority=80 pass) 自动放行 DELETE 等写方法；
//   - A15-P2-3 的 sort/date 逐旗白名单误拒 -S/--buffer-size/--parallel/
//     --rfc-3339 等纯只读带值旗；
//   - 同时钉死 --compress-program/-T/-o/--output、date -s/--set= 及未知旗
//     的 fail-closed 边界，只收紧不放宽任何执行面/写面。
//
// 采用外部测试包 shellcmd_test，以便同文件直测 shellcmd、sodpolicy 与 sod
// 三层一致口径（shellcmd 包内 import sodpolicy/sod 会成环）。
func step3_16BashPayload(t *testing.T, cmd string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]string{"command": cmd})
	if err != nil {
		t.Fatalf("marshal payload failed: %v", err)
	}
	return b
}

// A16-P2-1 / P2-2：写面/执行面旗与良性带值旗的双向边界。
func TestStep3_16SortDateReadOnlyBoundaries(t *testing.T) {
	mustDeny := []string{
		`sort --compress-program=/tmp/pwn.sh -S 1K x`,
		`sort -T /etc/cron.d x`,
		`sort --temporary-directory=/etc/cron.d x`,
		`sort -o /tmp/pwn x`,
		`sort --output=/tmp/pwn x`,
		`sort --unknown-flag x`,
		`date -s '2020-01-01'`,
		`date --set='2020-01-01'`,
		`date --set 2020-01-01`,
		`date --unknown-flag`,
	}
	for _, cmd := range mustDeny {
		if ok, _ := shellcmd.ReadOnly(cmd); ok {
			t.Errorf("含写/执行面或未知旗不得判只读: %q", cmd)
		}
		if ok, _ := shellcmd.NoWriteSurface(cmd); ok {
			t.Errorf("含写/执行面或未知旗不得判无写面: %q", cmd)
		}
	}

	mustAllow := []string{
		`sort -S 64M x`,
		`sort -S64M x`,
		`sort --buffer-size=64M x`,
		`sort --buffer-size 64M x`,
		`sort --parallel=4 x`,
		`sort -S64M --parallel=4 x`,
		`date --rfc-3339=seconds`,
		`date --rfc-3339 seconds`,
		`date --format='+%Y-%m-%d'`,
	}
	for _, cmd := range mustAllow {
		if ok, why := shellcmd.ReadOnly(cmd); !ok {
			t.Errorf("纯只读带值旗不得误拒: %q（%s）", cmd, why)
		}
		if ok, why := shellcmd.NoWriteSurface(cmd); !ok {
			t.Errorf("纯只读带值旗不得误拒无写面: %q（%s）", cmd, why)
		}
	}
}

// A16-P1-1 / P2-1：带引号的 curl 方法值必须同时命中锁定基线与分类器写方法，
// 不得在情报源白名单下被 ClassIntelSource 自动放行。
func TestStep3_16QuotedCurlWriteMethodCovered(t *testing.T) {
	intel := func(host string) bool { return host == "crt.sh" }
	// 基线只管 DELETE/PUT；三条绕过链（A16-P1-1）逐条钉死。
	baselineDeny := []struct {
		cmd    string
		method string
	}{
		{`curl -X 'DELETE' https://crt.sh/?q=x`, "DELETE"},
		{`curl --request="DELETE" https://crt.sh/?q=x`, "DELETE"},
		{`curl --req='DELETE' https://crt.sh/?q=x`, "DELETE"},
		{`curl -X "PUT" https://crt.sh/?q=x`, "PUT"},
	}
	for _, tc := range baselineDeny {
		payload := step3_16BashPayload(t, tc.cmd)
		v := sodpolicy.BaselineHitDetail("Bash", payload)
		if v.Reason != sodpolicy.ReasonDestructiveAction || !strings.Contains(v.Hit, tc.method) {
			t.Errorf("锁定基线应命中写方法 %s: %q（%+v）", tc.method, tc.cmd, v)
		}
		cls := sod.Classify(0, "Bash", payload, intel)
		if !cls.TargetWrite || cls.HTTPGet || cls.Kind == sod.ClassIntelSource {
			t.Errorf("分类器应判写方法而非情报源 GET: %q（%+v）", tc.cmd, cls)
		}
	}

	// 分类器方法集合还含 POST/PATCH；基线维持 DELETE/PUT 范围不变。
	for _, cmd := range []string{
		`curl --request='POST' https://crt.sh/?q=x`,
		`curl -X'PATCH' https://crt.sh/?q=x`,
	} {
		payload := step3_16BashPayload(t, cmd)
		if v := sodpolicy.BaselineHitDetail("Bash", payload); v.Matched() {
			t.Errorf("锁定基线不应扩大到非 DELETE/PUT 方法: %q（%+v）", cmd, v)
		}
		cls := sod.Classify(0, "Bash", payload, intel)
		if !cls.TargetWrite || cls.HTTPGet || cls.Kind == sod.ClassIntelSource {
			t.Errorf("分类器应判写方法而非情报源 GET: %q（%+v）", cmd, cls)
		}
	}

	// 只读短旗 -f/--fail 不得被新方法正则误判为写方法。
	for _, cmd := range []string{
		`curl -f https://crt.sh/?q=x`,
		`curl --fail https://crt.sh/?q=x`,
	} {
		payload := step3_16BashPayload(t, cmd)
		if v := sodpolicy.BaselineHitDetail("Bash", payload); v.Matched() {
			t.Errorf("curl 只读短旗不得命中破坏基线: %q（%+v）", cmd, v)
		}
		cls := sod.Classify(0, "Bash", payload, intel)
		if !cls.HTTPGet || cls.TargetWrite || cls.Kind != sod.ClassIntelSource {
			t.Errorf("curl 只读短旗应仍判情报源 GET: %q（%+v）", cmd, cls)
		}
	}
}
