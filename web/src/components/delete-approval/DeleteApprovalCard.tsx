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
//
// AUTO-50 追加的纪律：
//   - 展示口径标注常驻：action_payload 是**脱敏视图**，不是被授权的内容；
//     授权以 action_digest 为准，卡片同时展示**完整** digest 供核对
//     （标注不折叠、不隐藏、不靠颜色传达）；
//   - 真实执行状态按八值显示（statusView）：approved / queued / executing
//     都不显示为「已执行」，只有 consumed 才代表闸门核销放行过这一次；
//   - 不承诺执行器尚未接线的能力：文案改为「批准 ≠ 执行」，是否已执行以
//     台账状态为准（见 APPROVAL_NOT_EXECUTION_NOTE）；
//   - 非 pending 的单一律不提供裁决入口（按钮禁用）。

import * as React from "react";

import { AlertTriangleIcon, RefreshCwIcon } from "lucide-react";

import { APPROVAL_NOT_EXECUTION_NOTE, REDACTED_VIEW_NOTE, statusView } from "@/components/delete-approval/status-view";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { api } from "@/lib/api";
import type { DeleteApproval } from "@/lib/delete-approvals";
import { describeDenialFeedback, expiryLabel, hasWildcardTarget, summarizeTargets } from "@/lib/delete-approvals";
import { visibleSetInterval } from "@/lib/visible-interval";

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
  onDeny: (id: string, reason: string) => Promise<boolean>;
}) {
  const [denyReason, setDenyReason] = React.useState("");
  const [deniedNote, setDeniedNote] = React.useState("");
  const wildcard = hasWildcardTarget(approval.target_refs);
  const targets = summarizeTargets(approval.target_refs, 8);
  const reasonTrimmed = denyReason.trim();
  // 真实执行状态（八值映射；未知状态按未执行 + 不可裁决处理）。
  const view = statusView(approval.status);
  const canDecide = view.actionable && !wildcard;

  const handleApprove = () => {
    if (!canDecide) return; // 通配目标或非 pending 的单不给确认入口（宁可挡住也不模糊授权）
    setDeniedNote("");
    onApprove(approval.id);
  };
  const handleDeny = async () => {
    if (!view.actionable || !reasonTrimmed) return; // 理由必填（留痕纪律）
    // 仅在拒绝请求成功后给出拒绝反馈；失败时只显示父级错误，不暗示「已拒绝」。
    if (await onDeny(approval.id, reasonTrimmed)) {
      setDeniedNote(describeDenialFeedback(approval.tool_name, approval.target_refs));
    }
  };

  return (
    <Card size="sm">
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2">
        <CardTitle className="text-base font-semibold">删除审批 #{digestShort(approval.id)}</CardTitle>
        <Badge variant={view.executed ? "default" : "secondary"}>{view.label}</Badge>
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
          <span className="font-medium">执行状态：</span>
          {view.detail}
        </div>
        <div>
          <div className="text-sm font-medium">参数（脱敏视图，仅供核对）：</div>
          <div className="mt-1 rounded-md bg-muted p-2 text-xs text-muted-foreground">{REDACTED_VIEW_NOTE}</div>
          <code className="mt-1 block font-mono text-xs break-all">{summarizePayload(approval.action_payload)}</code>
        </div>
        <div className="text-xs text-muted-foreground">
          授权以 digest 为准（完整值，可核对）：
          <code className="block font-mono break-all">{approval.action_digest}</code>
        </div>
        <div className="text-xs text-muted-foreground">
          申请于 {new Date(approval.requested_at).toLocaleString()} · {expiryLabel(approval.expires_at)}
        </div>
        <div className="rounded-md bg-amber-500/10 p-2 text-sm text-amber-700 dark:text-amber-400">
          {APPROVAL_NOT_EXECUTION_NOTE}
        </div>
        <div className="flex flex-wrap items-center gap-2 pt-1">
          <Button size="sm" disabled={busy || !canDecide} onClick={handleApprove}>
            确认这一次删除
          </Button>
          <Input
            className="h-8 w-64"
            placeholder="拒绝理由（必填）"
            value={denyReason}
            disabled={busy || !view.actionable}
            onChange={(e) => setDenyReason(e.target.value)}
          />
          <Button
            size="sm"
            variant="outline"
            disabled={busy || !view.actionable || !reasonTrimmed}
            onClick={() => void handleDeny()}
          >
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
  const [busyIds, setBusyIds] = React.useState<Record<string, boolean>>({});
  const [busyErr, setBusyErr] = React.useState<Record<string, string>>({});
  const [loaded, setLoaded] = React.useState(false);
  const [note, setNote] = React.useState("");
  const aliveRef = React.useRef(true);
  const loadSeqRef = React.useRef(0);
  const decidingRef = React.useRef(new Set<string>());

  React.useEffect(() => {
    aliveRef.current = true;
    return () => {
      aliveRef.current = false;
      loadSeqRef.current += 1;
    };
  }, []);

  // 序号/alive 守卫：5s 轮询的迟到响应不得覆盖裁决后的 refresh 结果。
  const refresh = React.useCallback(async () => {
    const seq = ++loadSeqRef.current;
    const fresh = () => aliveRef.current && seq === loadSeqRef.current;
    try {
      const res = await api.deleteApprovals("pending");
      if (!fresh()) return;
      setItems(res.approvals ?? []);
      setError("");
    } catch (err) {
      if (!fresh()) return;
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      if (fresh()) setLoaded(true);
    }
  }, []);

  React.useEffect(() => {
    void refresh();
    const timer = visibleSetInterval(() => void refresh(), POLL_INTERVAL_MS);
    return () => timer();
  }, [refresh]);

  // 按 decisionId 逐单加锁：单条裁决失败/完成只解除该单，不影响其它在途裁决。
  const decide = async (id: string, action: "approve" | "deny", reason?: string): Promise<boolean> => {
    if (decidingRef.current.has(id)) return false;
    decidingRef.current.add(id);
    setBusyIds((prev) => ({ ...prev, [id]: true }));
    setBusyErr((prev) => ({ ...prev, [id]: "" }));
    try {
      if (action === "approve") {
        const receipt = await api.deleteApprovalApprove(id);
        // 批准 ≠ 执行：本面板只列待审单，批准后该单离开列表；真实执行状态以
        // 台账为准，这里只回显服务端返回的状态，不承诺任何尚未发生的结果。
        if (aliveRef.current) {
          setNote(
            `已批准 #${digestShort(id)}：台账状态 ${statusView(receipt.status).label}——批准不等于执行，删除尚未被执行；真实执行状态以台账为准（本面板只列待审单）。`,
          );
        }
      } else {
        await api.deleteApprovalDeny(id, reason ?? "");
        if (aliveRef.current) setNote("");
      }
      await refresh();
      return true;
    } catch (err) {
      if (!aliveRef.current) return false;
      setBusyErr((prev) => ({
        ...prev,
        [id]: err instanceof Error ? err.message : String(err),
      }));
      return false;
    } finally {
      decidingRef.current.delete(id);
      if (aliveRef.current) {
        setBusyIds((prev) => {
          const next = { ...prev };
          delete next[id];
          return next;
        });
      }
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
        {error && (
          <div className="flex flex-wrap items-center gap-2 text-sm text-destructive">
            <span>读取待审删除请求失败：{error}（不是「暂无待审删除请求」）</span>
            <Button size="sm" variant="outline" onClick={() => void refresh()}>
              重试
            </Button>
          </div>
        )}
        {note && <div className="text-sm text-muted-foreground">{note}</div>}
        {loaded && !error && items.length === 0 && (
          <div className="text-sm text-muted-foreground">暂无待审删除请求。</div>
        )}
        <div className="space-y-2">
          {items.map((row) => (
            <DeleteApprovalCard
              key={row.id}
              approval={row}
              busy={!!busyIds[row.id]}
              error={busyErr[row.id]}
              onApprove={(id) => void decide(id, "approve")}
              onDeny={(id, reason) => decide(id, "deny", reason)}
            />
          ))}
        </div>
      </CardContent>
    </Card>
  );
}
