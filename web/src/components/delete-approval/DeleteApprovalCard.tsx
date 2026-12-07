"use client";

// 删除审批人工交互面（任务包 reartex-agent-task-pack-v1 §7.6 / 卡 AUTO-26）。
//
// 纪律钉死：
//   - 按钮只有「确认这一次删除」和「拒绝」——组件面没有任何「今后自动允许
//     删除」通道（批准不产生 allowlist，执行仍需宿主回放核销一次性凭证，
//     审批仅对这一条 action_digest 生效）；
//   - 卡片必须展示：操作类型、确切目标清单（逐条）、目标数量、删除原因、
//     不可逆提示、任务 scope（task_id + session_id）、参数摘要与 digest 短码；
//   - 目标清单含通配符（或为空）→ 红色警示，不得当作「精确目标」确认；
//   - 拒绝必须填理由（留痕纪律）；拒绝后 agent 侧收到 DELETE_DENIED（服务端
//     notifyDeleteDenied 会话镜像播报；前端用同口径文案给即时反馈）；
//   - 用户不处理时默认过期，删除不会执行（过期时间在卡片上可见）。

import * as React from "react";

import { AlertTriangleIcon, RefreshCwIcon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { api } from "@/lib/api";
import type { DeleteApproval } from "@/lib/delete-approvals";
import { describeDenialFeedback, expiryLabel, hasWildcardTarget, summarizeTargets } from "@/lib/delete-approvals";

const POLL_INTERVAL_MS = 5000;

// summarizePayload 把参数摘要压成可读短文（截断展示；完整 payload 始终以
// digest 锚定——展示是摘要，授权面是 digest）。
function summarizePayload(payload: unknown): string {
  if (payload === null || payload === undefined) return "（无参数）";
  let text: string;
  try {
    text = typeof payload === "string" ? payload : JSON.stringify(payload);
  } catch {
    text = String(payload);
  }
  if (text.length > 220) text = `${text.slice(0, 220)}…`;
  return text;
}

// digestShort 把 action_digest 压成短码（展示用；核销校验永远用完整 digest）。
function digestShort(digest: string): string {
  return digest.length > 12 ? digest.slice(0, 12) : digest;
}

export function DeleteApprovalCard({
  approval,
  busy,
  error,
  onApprove,
  onDeny,
}: {
  approval: DeleteApproval;
  busy: boolean;
  error?: string;
  onApprove: (id: string) => void;
  onDeny: (id: string, reason: string) => void;
}) {
  const [denyReason, setDenyReason] = React.useState("");
  const [deniedNote, setDeniedNote] = React.useState("");
  const wildcard = hasWildcardTarget(approval.target_refs);
  const targets = summarizeTargets(approval.target_refs, 8);
  const reasonTrimmed = denyReason.trim();

  const handleApprove = () => {
    if (wildcard) return; // 通配目标不给确认入口（宁可挡住也不模糊授权）
    setDeniedNote("");
    onApprove(approval.id);
  };
  const handleDeny = () => {
    if (!reasonTrimmed) return; // 理由必填（留痕纪律）
    onDeny(approval.id, reasonTrimmed);
    setDeniedNote(describeDenialFeedback(approval.tool_name, approval.target_refs));
  };

  return (
    <Card size="sm">
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2">
        <CardTitle className="text-base font-semibold">删除审批 #{digestShort(approval.id)}</CardTitle>
        <Badge variant="secondary">{approval.status}</Badge>
      </CardHeader>
      <CardContent className="space-y-2">
        <div className="text-sm">
          <span className="font-medium">操作类型：</span>
          {approval.tool_name}
          <span className="ml-3 font-medium">目标数量：</span>
          {targets.total}
        </div>
        <div className="text-sm">
          <span className="font-medium">任务 scope：</span>
          task #{approval.task_id} · session {approval.session_id || "—"}
        </div>
        <div>
          <div className="text-sm font-medium">
            {wildcard ? "⚠ 目标清单（含通配符——不可作为精确目标确认）：" : "确切目标："}
          </div>
          {wildcard ? (
            <div className="mt-1 rounded-md bg-destructive/10 p-2 text-sm text-destructive">
              <AlertTriangleIcon className="mr-1 inline size-4 align-text-bottom" />
              目标清单不精确（通配符或空清单）。卡面纪律：必须先列出完整、精确的目标清单，
              不能使用通配符。该请求不得确认，请拒绝并要求 agent 重新提交精确清单。
            </div>
          ) : (
            <ul className="mt-1 list-inside list-disc font-mono text-xs break-all">
              {targets.shown.map((t) => (
                <li key={t}>{t}</li>
              ))}
            </ul>
          )}
          {targets.overflow > 0 && (
            <div className="mt-1 text-xs text-muted-foreground">
              另有 {targets.overflow} 个目标（共 {targets.total} 个）
            </div>
          )}
        </div>
        {approval.reason && (
          <div className="text-sm">
            <span className="font-medium">删除原因：</span>
            {approval.reason}
          </div>
        )}
        <div className="text-sm">
          <span className="font-medium">参数摘要：</span>
          <code className="font-mono text-xs break-all">{summarizePayload(approval.action_payload)}</code>
        </div>
        <div className="text-xs text-muted-foreground">
          digest <code className="font-mono">{digestShort(approval.action_digest)}</code> · 申请于{" "}
          {new Date(approval.requested_at).toLocaleString()} · {expiryLabel(approval.expires_at)}
        </div>
        <div className="rounded-md bg-amber-500/10 p-2 text-sm text-amber-700 dark:text-amber-400">
          删除不可逆：确认后仅对这一条 digest 生效的一次执行将被放行（批准不产生任何自动放行通道）。
        </div>
        <div className="flex flex-wrap items-center gap-2 pt-1">
          <Button size="sm" disabled={busy || wildcard} onClick={handleApprove}>
            确认这一次删除
          </Button>
          <Input
            className="h-8 w-64"
            placeholder="拒绝理由（必填）"
            value={denyReason}
            onChange={(e) => setDenyReason(e.target.value)}
          />
          <Button size="sm" variant="outline" disabled={busy || !reasonTrimmed} onClick={handleDeny}>
            拒绝
          </Button>
        </div>
        {error && <div className="text-sm text-destructive">{error}</div>}
        {deniedNote && <div className="text-sm text-muted-foreground">{deniedNote}</div>}
      </CardContent>
    </Card>
  );
}

export function DeleteApprovalPanel() {
  const [items, setItems] = React.useState<DeleteApproval[]>([]);
  const [error, setError] = React.useState("");
  const [busyId, setBusyId] = React.useState("");
  const [busyErr, setBusyErr] = React.useState<Record<string, string>>({});
  const [loaded, setLoaded] = React.useState(false);

  const refresh = React.useCallback(async () => {
    try {
      const res = await api.deleteApprovals("pending");
      setItems(res.approvals ?? []);
      setError("");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setLoaded(true);
    }
  }, []);

  React.useEffect(() => {
    void refresh();
    const timer = setInterval(() => void refresh(), POLL_INTERVAL_MS);
    return () => clearInterval(timer);
  }, [refresh]);

  const decide = async (id: string, action: "approve" | "deny", reason?: string) => {
    setBusyId(id);
    setBusyErr((prev) => ({ ...prev, [id]: "" }));
    try {
      if (action === "approve") {
        await api.deleteApprovalApprove(id);
      } else {
        await api.deleteApprovalDeny(id, reason ?? "");
      }
      await refresh();
    } catch (err) {
      setBusyErr((prev) => ({
        ...prev,
        [id]: err instanceof Error ? err.message : String(err),
      }));
    } finally {
      setBusyId("");
    }
  };

  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2">
        <CardTitle className="text-sm font-medium">删除审批（一次一议）</CardTitle>
        <Button variant="ghost" size="sm" onClick={() => void refresh()}>
          <RefreshCwIcon className="size-4" />
        </Button>
      </CardHeader>
      <CardContent className="space-y-2">
        {error && <div className="text-sm text-destructive">{error}</div>}
        {loaded && items.length === 0 && <div className="text-sm text-muted-foreground">暂无待审删除请求。</div>}
        <div className="space-y-2">
          {items.map((row) => (
            <DeleteApprovalCard
              key={row.id}
              approval={row}
              busy={busyId === row.id}
              error={busyErr[row.id]}
              onApprove={(id) => void decide(id, "approve")}
              onDeny={(id, reason) => void decide(id, "deny", reason)}
            />
          ))}
        </div>
      </CardContent>
    </Card>
  );
}
