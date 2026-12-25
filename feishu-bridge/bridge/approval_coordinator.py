"""首响锁：同一审批在多渠道/多成员并发裁决时只接受第一响，其余明确告知已决。

0.18.88（FEISHU-APPROVAL-1）：登记面从「空实现」改为真实收件人台账。
- 广播时 register(approval_id, recipients)：记录该审批发给了哪些 open_id。
- resolve_once 只接受「已登记且 sender 是收件人」的裁决；未登记（从未广播）
  或非收件人一律拒绝（fail-closed）。
- 台账只在进程内存：桥重启后需等 reArtex 重新广播才能裁决；宁可拒绝也不放行。

0.18.251（BRIDGE-CACHE-BOUND-1）：两份内存台账加确定性 TTL + 容量上界
（默认 24h / 1000 条，写入/读取时淘汰过期项与最旧写入项），避免长驻进程随
审批数线性增长；已决台账与其登记记录同生命周期，去重语义不变。
"""

from __future__ import annotations

import threading
import time
from typing import Any, Callable

CACHE_MAX_ENTRIES = 1000
CACHE_TTL_SEC = 24 * 60 * 60


class FirstResponderCoordinator:
    def __init__(
        self,
        *,
        max_entries: int = CACHE_MAX_ENTRIES,
        ttl_sec: float = CACHE_TTL_SEC,
        clock: Callable[[], float] = time.monotonic,
    ) -> None:
        self._lock = threading.Lock()
        self._max_entries = max(1, int(max_entries))
        self._ttl_sec = max(0.0, float(ttl_sec))
        self._clock = clock
        # value = (写入时刻, 原始载荷)；dict 插入顺序即写入顺序（最旧在前）
        self._recipients: dict[int, tuple[float, set[str]]] = {}
        self._resolved: dict[int, tuple[float, dict[str, str]]] = {}

    def _prune(self, now: float) -> None:
        """确定性淘汰：先删过期，再按写入顺序删除最旧项（调用方持锁）。"""
        for key, (ts, _) in list(self._recipients.items()):
            if now - ts >= self._ttl_sec:
                del self._recipients[key]
                self._resolved.pop(key, None)
        while len(self._recipients) > self._max_entries:
            key = next(iter(self._recipients))  # 最早写入项
            del self._recipients[key]
            self._resolved.pop(key, None)

    def register(self, approval_id: int, recipients: set[str]) -> None:
        """广播时登记收件人（覆盖为最近一次广播的集合）。"""
        with self._lock:
            now = self._clock()
            self._recipients.pop(approval_id, None)  # 重新广播刷新写入顺序
            self._recipients[approval_id] = (now, set(recipients))
            self._prune(now)

    def resolve_once(self, approval_id: int, channel: str, sender_id: str, decision: str) -> dict[str, Any]:
        with self._lock:
            now = self._clock()
            self._prune(now)
            entry = self._recipients.get(approval_id)
            if entry is None:
                return {
                    "accepted": False,
                    "message": f"审批 #{approval_id} 未在本桥登记广播，拒绝裁决（宁漏勿误）。",
                }
            recipients = entry[1]
            if sender_id not in recipients:
                return {
                    "accepted": False,
                    "message": f"审批 #{approval_id} 未广播给 {sender_id}，无权裁决。",
                }
            resolved_entry = self._resolved.get(approval_id)
            if resolved_entry is not None:
                winner = resolved_entry[1]
                return {
                    "accepted": False,
                    "winner_channel": winner["channel"],
                    "decision": winner["decision"],
                    "message": f"该审批已由 {winner['channel']} 以「{winner['decision']}」裁决，不再重复处理。",
                }
            self._resolved.pop(approval_id, None)
            self._resolved[approval_id] = (now, {"channel": channel, "sender_id": sender_id, "decision": decision})
            return {
                "accepted": True,
                "winner_channel": channel,
                "decision": decision,
                "message": f"已接受来自 {channel} 的「{decision}」。",
            }
