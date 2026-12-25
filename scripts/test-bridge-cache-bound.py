#!/usr/bin/env python3
"""BRIDGE-CACHE-BOUND-1 回归单测（纯 Python，不连外部服务、不碰真实状态文件）。

覆盖：
- FirstResponderCoordinator：容量上界（淘汰最旧写入项）、TTL 淘汰、去重语义保持、
  _resolved 与 _recipients 同步清理；
- EmailIntake：seen 容量上界 + TTL 淘汰、旧版列表状态文件兼容、
  同目录临时文件 + fsync + os.replace 原子落盘（模拟中断不留半截 JSON）、
  poll_once 的重启去重契约。

运行：python3 scripts/test-bridge-cache-bound.py
"""

from __future__ import annotations

import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest import mock

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT / "feishu-bridge"))
sys.path.insert(0, str(ROOT / "email-intake"))

from bridge.approval_coordinator import (  # noqa: E402
    CACHE_MAX_ENTRIES,
    CACHE_TTL_SEC,
    FirstResponderCoordinator,
)
import intake  # noqa: E402


class FakeClock:
    """确定性时钟：不 sleep 即可测试 TTL 边界。"""

    def __init__(self, start: float = 1000.0) -> None:
        self.now = start

    def __call__(self) -> float:
        return self.now

    def advance(self, seconds: float) -> None:
        self.now += seconds


class FakeHTTP:
    def __init__(self) -> None:
        self.calls: list[dict] = []

    def close(self) -> None:
        pass

    def post(self, url: str, json: dict) -> "FakeResponse":
        self.calls.append({"url": url, "json": json})
        return FakeResponse(len(self.calls))


class FakeResponse:
    def __init__(self, task_id: int) -> None:
        self.status_code = 200
        self.text = ""
        self._task_id = task_id

    def json(self) -> dict:
        return {"id": self._task_id}


class FakeIMAP:
    def __init__(self, raw_messages: list[bytes]) -> None:
        self._raw = raw_messages

    def __enter__(self) -> "FakeIMAP":
        return self

    def __exit__(self, *exc: object) -> bool:
        return False

    def login(self, *args: object) -> None:
        pass

    def select(self, *args: object) -> None:
        pass

    def search(self, *args: object) -> tuple[str, list[bytes]]:
        nums = [str(i + 1).encode() for i in range(len(self._raw))]
        return "OK", [b" ".join(nums)]

    def fetch(self, num: bytes, spec: str) -> tuple[str, list[tuple[bytes, bytes]]]:
        idx = int(num) - 1
        return "OK", [(num, self._raw[idx])]


def make_mail(subject: str, sender: str = "boss@test") -> bytes:
    return f"From: {sender}\r\nSubject: {subject}\r\n\r\nbody".encode("ascii")


class ApprovalCoordinatorBoundTest(unittest.TestCase):
    def test_defaults_are_bounded(self) -> None:
        self.assertEqual(CACHE_MAX_ENTRIES, 1000)
        self.assertEqual(CACHE_TTL_SEC, 24 * 60 * 60)
        c = FirstResponderCoordinator()
        self.assertEqual(c._max_entries, CACHE_MAX_ENTRIES)
        self.assertEqual(c._ttl_sec, CACHE_TTL_SEC)

    def test_capacity_bound_evicts_oldest_and_keeps_fail_closed(self) -> None:
        clock = FakeClock()
        c = FirstResponderCoordinator(max_entries=3, ttl_sec=100, clock=clock)
        for approval_id in range(1, 9):
            c.register(approval_id, {f"ou_{approval_id}"})
        self.assertEqual(len(c._recipients), 3)
        self.assertEqual(set(c._recipients), {6, 7, 8})
        # 被淘汰的审批回到「未登记」的 fail-closed 状态
        self.assertFalse(c.resolve_once(1, "feishu", "ou_1", "allowed")["accepted"])
        self.assertTrue(c.resolve_once(8, "feishu", "ou_8", "allowed")["accepted"])

    def test_ttl_eviction_for_unresolved_and_resolved(self) -> None:
        clock = FakeClock()
        c = FirstResponderCoordinator(max_entries=10, ttl_sec=10, clock=clock)
        c.register(1, {"ou_a", "ou_b"})
        self.assertTrue(c.resolve_once(1, "feishu", "ou_a", "allowed")["accepted"])
        clock.advance(9)
        dup = c.resolve_once(1, "feishu", "ou_b", "denied")
        self.assertFalse(dup["accepted"])
        self.assertEqual(dup["winner_channel"], "feishu")
        self.assertEqual(dup["decision"], "allowed")
        clock.advance(1)  # 达到 TTL 边界，下一次写入/读取触发淘汰
        expired = c.resolve_once(1, "feishu", "ou_b", "denied")
        self.assertFalse(expired["accepted"])
        self.assertEqual(c._recipients, {})
        self.assertEqual(c._resolved, {})

    def test_resolved_cache_bounded_and_synced_with_recipients(self) -> None:
        clock = FakeClock()
        c = FirstResponderCoordinator(max_entries=4, ttl_sec=1000, clock=clock)
        for approval_id in range(1, 21):
            c.register(approval_id, {"ou_a"})
            c.resolve_once(approval_id, "feishu", "ou_a", "allowed")
        self.assertLessEqual(len(c._recipients), 4)
        self.assertLessEqual(len(c._resolved), 4)
        self.assertTrue(set(c._resolved).issubset(set(c._recipients)))
        self.assertEqual(set(c._recipients), {17, 18, 19, 20})
        # 未被淘汰的已决审批仍保持去重
        dup = c.resolve_once(20, "feishu", "ou_a", "denied")
        self.assertFalse(dup["accepted"])
        self.assertEqual(dup["decision"], "allowed")

    def test_existing_dedup_semantics_preserved(self) -> None:
        clock = FakeClock()
        c = FirstResponderCoordinator(max_entries=10, ttl_sec=100, clock=clock)
        self.assertFalse(c.resolve_once(7, "feishu", "ou_a", "allowed")["accepted"])
        c.register(7, {"ou_a"})
        self.assertFalse(c.resolve_once(7, "feishu", "ou_b", "denied")["accepted"])
        self.assertTrue(c.resolve_once(7, "feishu", "ou_a", "allowed")["accepted"])
        self.assertFalse(c.resolve_once(7, "email", "ou_a", "denied")["accepted"])
        # 重新广播更新收件人，但已决去重仍然生效
        c.register(7, {"ou_b"})
        self.assertFalse(c.resolve_once(7, "feishu", "ou_b", "denied")["accepted"])
        self.assertEqual(c.resolve_once(7, "feishu", "ou_b", "denied")["winner_channel"], "feishu")


class EmailIntakeBoundTest(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.dir = Path(self.tmp.name)
        self.state_file = self.dir / "email_state.json"
        self.instances: list[intake.EmailIntake] = []

    def tearDown(self) -> None:
        for inst in self.instances:
            inst.http.close()
        self.tmp.cleanup()

    def make_intake(self, clock: FakeClock | None = None, **overrides: object) -> intake.EmailIntake:
        cfg = {
            "imap_host": "imap.test",
            "imap_user": "user",
            "imap_password": "pass",
            "allowed_senders": ["boss@test"],
            "allowed_domains": [],
            "reartex_base_url": "http://127.0.0.1:9",  # 单测不连接
            "state_file": str(self.state_file),
            "seen_max_entries": 3,
            "seen_ttl_sec": 100,
        }
        cfg.update(overrides)
        inst = intake.EmailIntake(cfg, clock=clock)
        self.instances.append(inst)
        return inst

    def tmp_files(self) -> list[Path]:
        return sorted(self.dir.glob(".email_state.json.*.tmp"))

    def test_capacity_bound_evicts_oldest_and_roundtrips(self) -> None:
        clock = FakeClock()
        inst = self.make_intake(clock)
        for i in range(1, 11):
            inst._mark_seen(f"imap.test:{i}")
        self.assertEqual(len(inst.seen), 3)
        self.assertEqual(set(inst.seen), {"imap.test:8", "imap.test:9", "imap.test:10"})
        inst._persist_seen()
        persisted = json.loads(self.state_file.read_text(encoding="utf-8"))
        self.assertEqual(set(persisted), set(inst.seen))
        reloaded = self.make_intake(clock)
        self.assertEqual(set(reloaded.seen), set(inst.seen))
        self.assertNotIn("imap.test:1", reloaded.seen)
        self.assertIn("imap.test:10", reloaded.seen)

    def test_ttl_eviction_in_memory_and_on_disk(self) -> None:
        clock = FakeClock()
        inst = self.make_intake(clock, seen_ttl_sec=10)
        inst._mark_seen("imap.test:1")
        clock.advance(9)
        inst._persist_seen()
        self.assertIn("imap.test:1", json.loads(self.state_file.read_text(encoding="utf-8")))
        clock.advance(1)
        inst._persist_seen()
        self.assertEqual(inst.seen, {})
        self.assertEqual(json.loads(self.state_file.read_text(encoding="utf-8")), {})

    def test_legacy_list_state_compat_and_corrupt_state(self) -> None:
        clock = FakeClock()
        self.state_file.write_text(json.dumps(["imap.test:1", "imap.test:2"]), encoding="utf-8")
        inst = self.make_intake(clock)
        self.assertEqual(set(inst.seen), {"imap.test:1", "imap.test:2"})
        inst._persist_seen()
        upgraded = json.loads(self.state_file.read_text(encoding="utf-8"))
        self.assertIsInstance(upgraded, dict)
        self.assertEqual(set(upgraded), {"imap.test:1", "imap.test:2"})
        self.assertEqual(set(self.make_intake(clock).seen), set(inst.seen))

        self.state_file.write_text("{not json", encoding="utf-8")
        broken = self.make_intake(clock)
        self.assertEqual(broken.seen, {})
        broken._persist_seen()
        self.assertEqual(json.loads(self.state_file.read_text(encoding="utf-8")), {})

    def test_atomic_persist_fsync_before_replace_in_same_dir(self) -> None:
        inst = self.make_intake(FakeClock())
        inst._mark_seen("imap.test:1")
        events: list[str] = []
        real_fsync = intake.os.fsync
        real_replace = intake.os.replace

        def spy_fsync(fd: int) -> None:
            events.append("fsync")
            real_fsync(fd)

        def spy_replace(src: object, dst: object) -> None:
            events.append("replace")
            src_path = Path(src)
            self.assertEqual(src_path.parent, self.state_file.parent)
            self.assertEqual(Path(dst), self.state_file)
            payload = json.loads(src_path.read_text(encoding="utf-8"))
            self.assertEqual(set(payload), {"imap.test:1"})
            real_replace(src, dst)

        with mock.patch.object(intake.os, "fsync", side_effect=spy_fsync), \
             mock.patch.object(intake.os, "replace", side_effect=spy_replace):
            inst._persist_seen()
        self.assertEqual(events[:2], ["fsync", "replace"])
        self.assertEqual(json.loads(self.state_file.read_text(encoding="utf-8")), {"imap.test:1": 1000.0})
        self.assertEqual(self.tmp_files(), [])

    def test_interrupted_replace_leaves_no_partial_file_and_keeps_old_state(self) -> None:
        inst = self.make_intake(FakeClock())
        inst._mark_seen("imap.test:1")
        inst._persist_seen()
        before = self.state_file.read_text(encoding="utf-8")
        inst._mark_seen("imap.test:2")
        with mock.patch.object(intake.os, "replace", side_effect=OSError("simulated crash")):
            with self.assertRaises(OSError):
                inst._persist_seen()
        self.assertEqual(self.state_file.read_text(encoding="utf-8"), before)
        self.assertEqual(set(json.loads(before)), {"imap.test:1"})
        self.assertEqual(self.tmp_files(), [])

    def test_interrupted_write_leaves_no_partial_file(self) -> None:
        inst = self.make_intake(FakeClock())
        inst._mark_seen("imap.test:1")
        inst._persist_seen()
        before = self.state_file.read_text(encoding="utf-8")
        inst._mark_seen("imap.test:2")
        with mock.patch.object(intake.json, "dump", side_effect=OSError("disk full")):
            with self.assertRaises(OSError):
                inst._persist_seen()
        self.assertEqual(self.state_file.read_text(encoding="utf-8"), before)
        self.assertEqual(self.tmp_files(), [])

    def test_poll_once_dedup_across_restart_and_capacity(self) -> None:
        clock = FakeClock()
        inst = self.make_intake(clock, seen_max_entries=6)
        inst.http = FakeHTTP()
        mails = [make_mail(f"Goal {i}") for i in range(1, 6)]

        with mock.patch.object(intake.imaplib, "IMAP4_SSL", return_value=FakeIMAP(mails)), \
             mock.patch.object(intake, "notify_channels"):
            self.assertEqual(inst.poll_once(), 5)
            self.assertEqual(len(inst.seen), 5)
            self.assertEqual(set(json.loads(self.state_file.read_text(encoding="utf-8"))), set(inst.seen))
            # 同一批邮件再轮询不重复建任务
            self.assertEqual(inst.poll_once(), 0)
            self.assertEqual(len(inst.http.calls), 5)

            # 模拟进程重启：从状态文件重载后仍不重复处理
            reloaded = self.make_intake(clock, seen_max_entries=6)
            reloaded.http = FakeHTTP()
            with mock.patch.object(intake.imaplib, "IMAP4_SSL", return_value=FakeIMAP(mails)), \
                 mock.patch.object(intake, "notify_channels"):
                self.assertEqual(reloaded.poll_once(), 0)
                self.assertEqual(reloaded.http.calls, [])

            # 更多邮件下 seen 与状态文件仍受容量上界约束（序号 1..5 已见，6..10 新建）
            many = [make_mail(f"Goal {i}") for i in range(6, 16)]
            with mock.patch.object(intake.imaplib, "IMAP4_SSL", return_value=FakeIMAP(many)), \
                 mock.patch.object(intake, "notify_channels"):
                self.assertEqual(inst.poll_once(), 5)
            self.assertLessEqual(len(inst.seen), 6)
            self.assertLessEqual(len(json.loads(self.state_file.read_text(encoding="utf-8"))), 6)


if __name__ == "__main__":
    unittest.main(verbosity=2)
