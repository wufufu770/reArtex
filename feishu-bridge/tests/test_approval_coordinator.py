"""FEISHU-APPROVAL-1（0.18.88）：首响锁的收件人登记与裁决归属。

`cd feishu-bridge && python3 -m unittest discover -s tests -v`
"""

import unittest

from bridge.approval_coordinator import FirstResponderCoordinator


class FirstResponderCoordinatorTest(unittest.TestCase):
    def test_unregistered_approval_rejected(self) -> None:
        # 负向：从未广播过的审批不允许裁决（fail-closed）
        c = FirstResponderCoordinator()
        out = c.resolve_once(7, "feishu", "ou_a", "allowed")
        self.assertFalse(out["accepted"])

    def test_non_recipient_rejected(self) -> None:
        # 负向：广播给了 ou_a，ou_b 无权裁决
        c = FirstResponderCoordinator()
        c.register(7, {"ou_a"})
        out = c.resolve_once(7, "feishu", "ou_b", "denied")
        self.assertFalse(out["accepted"])

    def test_recipient_wins_once(self) -> None:
        c = FirstResponderCoordinator()
        c.register(7, {"ou_a", "ou_b"})
        first = c.resolve_once(7, "feishu", "ou_a", "allowed")
        self.assertTrue(first["accepted"])
        second = c.resolve_once(7, "feishu", "ou_b", "denied")
        self.assertFalse(second["accepted"])
        self.assertEqual(second["winner_channel"], "feishu")

    def test_reregister_after_broadcast_updates_recipients(self) -> None:
        c = FirstResponderCoordinator()
        c.register(7, {"ou_a"})
        c.register(7, {"ou_b"})
        self.assertFalse(c.resolve_once(7, "feishu", "ou_a", "allowed")["accepted"])
        self.assertTrue(c.resolve_once(7, "feishu", "ou_b", "allowed")["accepted"])


if __name__ == "__main__":
    unittest.main()
