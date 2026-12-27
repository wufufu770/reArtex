#!/usr/bin/env python3
"""rsi_guard.py 删除/重命名/复制绕过 Tier-0 硬锁的回归单测（纯 Python，不碰真实 git 历史）。

用假 run_git 注入构造的 `git diff --name-status` 输出，断言：
  - D 删除 Tier-0 文件被拦（git rm guard/guard.go）；
  - R 把 Tier-0 移出到 Tier-2 被拦（git mv guard/guard.go server/foo.go）；
  - R 把 Tier-2 移入 Tier-0 被拦（git mv server/foo.go guard/guard.go）；
  - C 复制 Tier-0 文件被拦；
  - 普通 Tier-2 改动 / Tier-2 删除正常放行；
  - -z 输出含非 ASCII/空格路径不失真，--base 命令带 `--` 分隔；
  - --allow-tier0 例外与 --base 留痕校验仍生效。

运行：python3 scripts/rsi_guard_bypass_test.py
"""

from __future__ import annotations

import contextlib
import io
import sys
import unittest
from pathlib import Path
from unittest import mock

sys.path.insert(0, str(Path(__file__).resolve().parent))
import rsi_guard  # noqa: E402


def run_guard(diff_output: str, argv: list[str], log_output: str = ""):
    """以假 run_git 执行 rsi_guard.main()，返回 (exit_code, 合并输出, git 调用列表)。"""
    calls: list[list[str]] = []

    def fake_run_git(args: list[str]) -> str:
        calls.append(list(args))
        if "diff" in args:
            assert "-z" in args, f"diff 必须带 -z：{args}"
            assert "-M" in args, f"diff 必须带 -M：{args}"
            assert args[-1] == "--", f"diff 命令末尾必须有 `--` 分隔：{args}"
            return diff_output
        if args and args[0] == "log":
            return log_output
        raise AssertionError(f"单测未预期的 git 调用：{args}")

    out = io.StringIO()
    with mock.patch.object(rsi_guard, "run_git", side_effect=fake_run_git), \
         mock.patch.object(sys, "argv", ["rsi_guard.py", *argv]), \
         contextlib.redirect_stdout(out), contextlib.redirect_stderr(out):
        code = rsi_guard.main()
    return code, out.getvalue(), calls


class TestRsiGuardBypass(unittest.TestCase):
    BASE_ARGV = ["--staged", "--enforce", "--tier", "2"]

    def test_delete_tier0_blocked(self):
        code, out, _ = run_guard("D\tguard/guard.go\n", self.BASE_ARGV)
        self.assertEqual(code, 1, out)
        self.assertIn("[Tier 0 硬锁]", out)
        self.assertIn("guard/guard.go", out)
        self.assertIn("--allow-tier0", out)

    def test_delete_tier2_allowed(self):
        code, out, _ = run_guard("D\tserver/foo.go\n", self.BASE_ARGV)
        self.assertEqual(code, 0, out)

    def test_rename_tier0_to_tier2_blocked(self):
        code, out, _ = run_guard("R100\tguard/guard.go\tserver/foo.go\n", self.BASE_ARGV)
        self.assertEqual(code, 1, out)
        self.assertIn("[Tier 0 硬锁]", out)
        self.assertIn("重命名", out)
        self.assertIn("guard/guard.go", out)
        self.assertIn("server/foo.go", out)
        self.assertIn("→", out)

    def test_rename_tier2_to_tier0_blocked(self):
        code, out, _ = run_guard("R100\tserver/foo.go\tguard/guard.go\n", self.BASE_ARGV)
        self.assertEqual(code, 1, out)
        self.assertIn("[Tier 0 硬锁]", out)
        self.assertIn("server/foo.go", out)
        self.assertIn("guard/guard.go", out)
        self.assertIn("→", out)

    def test_copy_tier0_to_tier2_blocked(self):
        code, out, _ = run_guard("C085\tguard/guard.go\tserver/foo.go\n", self.BASE_ARGV)
        self.assertEqual(code, 1, out)
        self.assertIn("[Tier 0 硬锁]", out)
        self.assertIn("复制", out)
        self.assertIn("guard/guard.go", out)
        self.assertIn("server/foo.go", out)

    def test_normal_tier2_change_allowed(self):
        code, out, _ = run_guard("M\tserver/foo.go\nA\tserver/bar.go\n", self.BASE_ARGV)
        self.assertEqual(code, 0, out)
        self.assertIn("通过（2 个文件", out)

    def test_z_output_non_ascii_and_spaces(self):
        payload = "D\x00internal/actionpolicy/删除 测试.go\x00"
        code, out, _ = run_guard(payload, self.BASE_ARGV)
        self.assertEqual(code, 1, out)
        self.assertIn("internal/actionpolicy/删除 测试.go", out)

        payload = "R100\x00server/旧 名.go\x00internal/shellcmd/新 名.go\x00"
        code, out, _ = run_guard(payload, self.BASE_ARGV)
        self.assertEqual(code, 1, out)
        self.assertIn("server/旧 名.go", out)
        self.assertIn("internal/shellcmd/新 名.go", out)

    def test_base_separator_and_exception_audit_trail(self):
        # 取一条真实登记的理由，保证 docs/SECURITY-HARDENING.md 逐字留痕校验成立。
        registry = rsi_guard.registered_tier0_reasons()
        self.assertTrue(registry, "例外登记文档必须可读")
        reason = "STEP3 三轮安全门 P0-1/P1-1/P1-6（Tier-0，需 A-16）：闭合 JSON \\uXXXX 转义/重复键绕过锁定基线、jq -f/外部程序旗标绕过只读判定、BashLocalTaskDir 原始字节绕过范围检查；执行面与基线/范围门统一按 JSON 解码后的 command 判定，重复键/转义等价键/.. 归一越界一律 fail-closed，五道检查、锁定基线与裁决零放宽，仅减少误放行"
        self.assertIn(reason, registry)
        argv = ["--base", "HEAD~1", "--enforce", "--tier", "2", "--allow-tier0", reason]
        log = "feat: 安全修复\n\nTier-0 例外理由：" + reason + "\n"
        code, out, calls = run_guard("D\tguard/guard.go\n", argv, log_output=log)
        self.assertEqual(code, 0, out)
        self.assertIn("[Tier-0 例外]", out)
        diff_calls = [c for c in calls if "diff" in c]
        self.assertEqual(len(diff_calls), 1)
        self.assertEqual(diff_calls[0][-1], "--")
        self.assertIn("HEAD~1...HEAD", diff_calls[0])

        code, out, _ = run_guard("D\tguard/guard.go\n", argv, log_output="feat: unrelated\n")
        self.assertEqual(code, 1, out)
        self.assertIn("[Tier-0 例外留痕缺失]", out)

    def test_base_rejects_unrelated_generic_reason_string(self):
        # 通用行出现在提交信息中，但不是「Tier-0 例外理由：」行：不得放行。
        reason = "登记：docs/SECURITY-HARDENING.md"
        argv = ["--base", "HEAD~1", "--enforce", "--tier", "2", "--allow-tier0", reason]
        code, out, _ = run_guard("D\tguard/guard.go\n", argv, log_output="feat: x\n" + reason + "\n")
        self.assertEqual(code, 1, out)
        self.assertIn("[Tier-0 例外留痕缺失]", out)

    def test_base_rejects_unregistered_reason_line(self):
        # 理由行存在于提交信息，但未逐字登记在 A-16 例外文档：不得放行。
        reason = "P0-5 删除与重命名绕过修复：A-16 Tier-0 例外（未登记）"
        argv = ["--base", "HEAD~1", "--enforce", "--tier", "2", "--allow-tier0", reason]
        log = "feat: x\n\nTier-0 例外理由：" + reason + "\n"
        code, out, _ = run_guard("D\tguard/guard.go\n", argv, log_output=log)
        self.assertEqual(code, 1, out)
        self.assertIn("[Tier-0 例外登记缺失]", out)

    def test_base_accepts_symmetric_convention_tail(self):
        # 提交理由行与登记列都带单次惯例尾缀：两侧同等规范化，不得死锁。
        tail = "——此串原样出现在该提交信息「Tier-0 例外理由：」行"
        full = "STEP3 七轮 A 分片 P1 A7-P1-1（Tier-0 internal/actionpolicy，需 A-16）：闭合 actionpolicy.textField 精确键 + 首值优先与执行侧 EqualFold 折叠/后值覆盖不一致导致的删除审批闸绕过；改为按 Token 流解码 \\uXXXX 等价键并以 strings.EqualFold 折叠统计所有顶层命令/查询键，重复折叠键 fail-closed 返回原文+全部折叠键解码值复合串交 classifyShell/classifySQL 严格识别，单键（含仅大写/转义键）取解码值与执行侧一致；仅收紧删除识别，只读 SQL/echo 字面文本与既有元数据回落语义不变，零新增放行"
        self.assertIn(full, rsi_guard.registered_tier0_reasons())
        argv = ["--base", "HEAD~1", "--enforce", "--tier", "2", "--allow-tier0", full + tail]
        log = "feat: x\n\nTier-0 例外理由：" + full + tail + "\n"
        code, out, _ = run_guard("D\tguard/guard.go\n", argv, log_output=log)
        self.assertEqual(code, 0, out)
        self.assertIn("[Tier-0 例外]", out)

    def test_base_rejects_registered_reason_prefix(self):
        # 已登记理由的任意前缀 ≠ 逐字登记：不得借全文子串放行。
        full = "STEP3 四轮安全门 G1（Tier-0，需 A-16）：闭合 JSON 大小写折叠重复键绕过锁定基线与 B5 范围门、FileToolLocalWrite 未归一 .. 越界写、BashLocalTaskDir 工作区软链别名误豁免、jq --run-tests/--library-path 与未知长旗漏只读旗标、ReadOnly/NoWriteSurface 写语义与解释器写面假无写面；全部改为 fail-closed 收紧，五道检查/锁定基线/裁决零放宽，仅减少误豁免与误放行——此串原样出现在该提交信息「Tier-0 例外理由：」行"
        prefix = full.split("：", 1)[0]
        self.assertIn(rsi_guard.strip_convention_tail(full), rsi_guard.registered_tier0_reasons())
        self.assertNotIn(prefix, rsi_guard.registered_tier0_reasons())
        argv = ["--base", "HEAD~1", "--enforce", "--tier", "2", "--allow-tier0", prefix]
        log = "feat: x\n\nTier-0 例外理由：" + prefix + "\n"
        code, out, _ = run_guard("D\tguard/guard.go\n", argv, log_output=log)
        self.assertEqual(code, 1, out)
        self.assertIn("[Tier-0 例外登记缺失]", out)


if __name__ == "__main__":
    unittest.main(verbosity=2)
