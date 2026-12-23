"""FEISHU-ALLOWLIST-1（0.18.87）：飞书桥发件人 allowlist 语义钉住。

空集必须是拒绝所有（宁漏勿误），而不是历史上的「空集放行」。
用标准库 unittest：`cd feishu-bridge && python3 -m unittest discover -s tests -v`
"""

import unittest

from bridge.config import sender_allowed


class SenderAllowlistTest(unittest.TestCase):
    def test_empty_allowlist_rejects_everyone(self) -> None:
        # 负向：空集=拒绝所有（修复前该用例会失败，因为旧逻辑空集放行）
        self.assertFalse(sender_allowed(set(), "ou_any"))

    def test_listed_sender_passes(self) -> None:
        self.assertTrue(sender_allowed({"ou_a", "ou_b"}, "ou_a"))

    def test_unlisted_sender_rejected(self) -> None:
        self.assertFalse(sender_allowed({"ou_a"}, "ou_intruder"))

    def test_case_and_whitespace_are_not_normalized(self) -> None:
        # open_id 精确匹配：不做大小写/空白归一，避免宽松匹配扩大授权面
        self.assertFalse(sender_allowed({"ou_a"}, "OU_A"))
        self.assertFalse(sender_allowed({"ou_a"}, " ou_a "))


if __name__ == "__main__":
    unittest.main()
