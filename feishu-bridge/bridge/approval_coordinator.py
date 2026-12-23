"""首响锁：同一审批在多渠道/多成员并发裁决时只接受第一响，其余明确告知已决。

0.18.88（FEISHU-APPROVAL-1）：登记面从「空实现」改为真实收件人台账。
- 广播时 register(approval_id, recipients)：记录该审批发给了哪些 open_id。
- resolve_once 只接受「已登记且 sender 是收件人」的裁决；未登记（从未广播）
  或非收件人一律拒绝（fail-closed）。
- 台账只在进程内存：桥重启后需等 reArtex 重新广播才能裁决；宁可拒绝也不放行。
"""

from __future__ import annotations

import threading
from typing import Any


class FirstResponderCoordinator:
    def __init__(self) -> None:
        self._lock = threading.Lock()
        self._recipients: dict[int, set[str]] = {}
        self._resolved: dict[int, dict[str, str]] = {}

    def register(self, approval_id: int, recipients: set[str]) -> None:
        """广播时登记收件人（覆盖为最近一次广播的集合）。"""
        with self._lock:
            self._recipients[approval_id] = set(recipients)

    def resolve_once(self, approval_id: int, channel: str, sender_id: str, decision: str) -> dict[str, Any]:
        with self._lock:
            recipients = self._recipients.get(approval_id)
            if recipients is None:
                return {
                    "accepted": False,
                    "message": f"审批 #{approval_id} 未在本桥登记广播，拒绝裁决（宁漏勿误）。",
                }
            if sender_id not in recipients:
                return {
                    "accepted": False,
                    "message": f"审批 #{approval_id} 未广播给 {sender_id}，无权裁决。",
                }
            if approval_id in self._resolved:
                winner = self._resolved[approval_id]
                return {
                    "accepted": False,
                    "winner_channel": winner["channel"],
                    "decision": winner["decision"],
                    "message": f"该审批已由 {winner['channel']} 以「{winner['decision']}」裁决，不再重复处理。",
                }
            self._resolved[approval_id] = {"channel": channel, "sender_id": sender_id, "decision": decision}
            return {
                "accepted": True,
                "winner_channel": channel,
                "decision": decision,
                "message": f"已接受来自 {channel} 的「{decision}」。",
            }
