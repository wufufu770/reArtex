// veto-gate 是黄金基线发布门的 CI 侧工具（I-08，0.15.218）：
//
//	go run ./cmd/veto-gate -defs evals/golden
//
// 输入（环境变量，全部必填——缺一个即失败，不存在「跳过评估」路径）：
//
//	ARTEX_GOLDEN_RECORD       最近一次绿色黄金跑分的签名 record JSON（完整原文）
//	ARTEX_VETO_TRUST_KEY      与 veto-eval 部署同源的信任密钥（EVAL_TRUST_KEY 同值）
//
// 校验四条（server.VetoGoldenReleaseGateCheck）：
//  1. 黄金定义可装载且覆盖契约成立（12–15 题、类别覆盖、无字面 URL）；
//  2. record 的 HMAC 签名对得上给定密钥（被改/他钥/未签名即挡）；
//  3. record.suite_sha256 == 当前定义集的套件摘要——改题目 ⇒ 旧 record 立即失效，
//     「改题目来让评估通过」机制上不成立；
//  4. record.summary 全量 graded 且全过，且 created_utc 属于当前月份
//     （golden-<yyyymm>：过期评估不放行）。
//
// 退出码：0 = 放行；1 = 挡（附原因到 stderr）。
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/Autumn-27/artex/server"
)

func main() {
	defs := flag.String("defs", "evals/golden", "黄金定义目录")
	flag.Parse()
	recordRaw := strings.TrimSpace(os.Getenv("ARTEX_GOLDEN_RECORD"))
	recordFile := strings.TrimSpace(os.Getenv("ARTEX_GOLDEN_RECORD_FILE"))
	if recordRaw == "" && recordFile != "" {
		raw, err := os.ReadFile(recordFile)
		if err != nil {
			fail("读 ARTEX_GOLDEN_RECORD_FILE 失败: %v", err)
		}
		recordRaw = string(raw)
	}
	if recordRaw == "" {
		fail("未配置 ARTEX_GOLDEN_RECORD / ARTEX_GOLDEN_RECORD_FILE——黄金集发布门 fail-closed（先跑一次黄金集，把签名 record 配成 secrets）")
	}
	key := []byte(os.Getenv("ARTEX_VETO_TRUST_KEY"))
	if len(key) == 0 {
		fail("未配置 ARTEX_VETO_TRUST_KEY——签名无从验证，fail-closed")
	}
	if err := server.VetoGoldenReleaseGateCheck(*defs, []byte(recordRaw), key, time.Now().UTC()); err != nil {
		fail("%v", err)
	}
	fmt.Println("[veto-gate] 黄金集发布门放行：签名 record 与当前定义集一致、全量全过、当月有效")
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[veto-gate] "+format+"\n", args...)
	os.Exit(1)
}
