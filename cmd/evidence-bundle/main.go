// evidence-bundle 是证据包 Merkle/签名离线验真 CLI。
// 纯本地只读操作：零出网、零子进程，不接任务/凭据/工具；-key-file 仅由平台侧提供，
// 读取后只用于 HMAC 验真，绝不在 stdout/stderr 回显密钥或将其写入任何文件。
//
// TCB 边界：同 UID 可读取平台密钥者能够签发假包，本工具只保证「篡改可检测」，
// 不提供「不可伪造」保证。
package main

import (
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/Autumn-27/artex/evidencebundle"
)

const maxKeyFileBytes = 4096

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("evidence-bundle", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verifyDir := fs.String("verify", "", "待验真的证据包目录（只读）")
	keyFile := fs.String("key-file", "", "平台侧独立签名密钥文件（不回显内容）")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *verifyDir == "" || *keyFile == "" {
		fmt.Fprintln(stderr, "用法: evidence-bundle -verify <dir> -key-file <path>")
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "错误：不接受额外参数（本工具不接任务/凭据/工具）")
		return 2
	}
	key, err := readKeyFile(*keyFile)
	if err != nil {
		fmt.Fprintf(stderr, "平台密钥读取失败（不回显密钥）: %v\n", err)
		return 1
	}
	report, err := evidencebundle.Verify(*verifyDir, key)
	if err != nil {
		fmt.Fprintf(stderr, "验真失败: %v\n", err)
		if report != nil && report.Reason != "" {
			fmt.Fprintf(stderr, "原因: %s\n", report.Reason)
		}
		return 1
	}
	if report == nil || !report.OK {
		fmt.Fprintln(stderr, "验真失败: 未获得通过报告")
		return 1
	}
	fmt.Fprintf(stdout, "OK finding_id=%d files=%d merkle_root=%s domain=%s\n",
		report.FindingID, report.FileCount, report.MerkleRoot, report.SignatureDomain)
	return 0
}

func readKeyFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	key, err := io.ReadAll(io.LimitReader(f, maxKeyFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(key) > maxKeyFileBytes {
		return nil, fmt.Errorf("密钥文件超过 %d 字节上限", maxKeyFileBytes)
	}
	return key, nil
}
