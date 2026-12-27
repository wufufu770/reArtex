"use client";

import * as React from "react";

import { AlertTriangleIcon, CheckCircle2Icon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { api } from "@/lib/api";
import type {
  ControlCenterExceptionItem,
  ControlCenterExceptionResolveReceipt,
  ControlCenterExceptions,
} from "@/lib/types";

export function ExceptionList({
  taskId,
  data,
  items,
  error,
  onResolved,
}: {
  taskId: string;
  data: ControlCenterExceptions | null | undefined;
  items: ControlCenterExceptionItem[];
  error?: string;
  onResolved: () => void;
}) {
  const [armedKey, setArmedKey] = React.useState<string>("");
  const [busyKey, setBusyKey] = React.useState<string>("");
  const [actionErr, setActionErr] = React.useState<{ taskId: string; msg: string } | null>(null);
  const [receipt, setReceipt] = React.useState<{
    taskId: string;
    value: ControlCenterExceptionResolveReceipt;
  } | null>(null);
  const taskIdRef = React.useRef(taskId);

  // 组件按 taskId 复用不卸载：切任务时复位二次确认、错误与审计回执，
  // 并屏蔽切任务后才返回的在途处置结果，防止任务 A 的状态串到任务 B。
  React.useEffect(() => {
    taskIdRef.current = taskId;
    setArmedKey("");
    setBusyKey("");
    setActionErr(null);
    setReceipt(null);
  }, [taskId]);

  const openCount = data?.open_count ?? items.length;
  const visibleReceipt = receipt?.taskId === taskId ? receipt.value : null;
  const visibleActionErr = actionErr?.taskId === taskId ? actionErr.msg : "";

  const handleAction = async (exceptionId: number, actionId: string, tier: number) => {
    const key = `${taskId}:${exceptionId}:${actionId}`;
    // Tier 3 动作必须二次确认（防止误点高风险人工裁决）。
    if (tier >= 3 && armedKey !== key) {
      setArmedKey(key);
      setActionErr(null);
      return;
    }
    setArmedKey("");
    setBusyKey(key);
    setActionErr(null);
    try {
      const res = await api.controlCenterResolveException(taskId, exceptionId, actionId);
      if (taskIdRef.current !== taskId) return;
      setReceipt({ taskId, value: res });
      onResolved();
    } catch (err) {
      if (taskIdRef.current !== taskId) return;
      setActionErr({ taskId, msg: err instanceof Error ? err.message : String(err) });
    } finally {
      if (taskIdRef.current === taskId) setBusyKey("");
    }
  };

  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2">
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <AlertTriangleIcon className="h-4 w-4 text-muted-foreground" />
          异常中心
        </CardTitle>
        <Badge variant={openCount > 0 ? "destructive" : "outline"}>
          {data || items.length > 0 ? `${openCount} 待处理` : "—"}
        </Badge>
      </CardHeader>
      <CardContent className="space-y-3 text-xs">
        {error ? <p className="text-destructive">读取降级：{error}</p> : null}

        {visibleReceipt ? (
          <div
            className={
              visibleReceipt.action_error
                ? "flex items-start gap-2 rounded border border-destructive/40 bg-destructive/10 p-2 text-destructive"
                : "flex items-start gap-2 rounded border border-emerald-500/40 bg-emerald-500/10 p-2 text-emerald-700 dark:text-emerald-300"
            }
          >
            <CheckCircle2Icon className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <div className="min-w-0 space-y-0.5">
              <div className="font-medium">
                {visibleReceipt.action_error
                  ? `异常 #${visibleReceipt.exception_id} 已结算，但动作 ${visibleReceipt.action} 未生效`
                  : `审计回执：异常 #${visibleReceipt.exception_id} 已处置（${visibleReceipt.action}）`}
              </div>
              {visibleReceipt.action_error ? (
                <div className="[overflow-wrap:anywhere] text-[11px]">动作失败：{visibleReceipt.action_error}</div>
              ) : null}
              <div className="truncate font-mono text-[11px] opacity-85">
                {visibleReceipt.resolution} · by {visibleReceipt.resolved_by}
              </div>
            </div>
          </div>
        ) : null}

        {visibleActionErr ? (
          <div className="rounded border border-destructive/40 bg-destructive/10 p-2 text-destructive">
            处置失败：{visibleActionErr}
          </div>
        ) : null}

        {items.length === 0 ? (
          <p className="text-sm text-muted-foreground">—</p>
        ) : (
          <ul className="max-h-72 space-y-2 overflow-y-auto">
            {items.map((ex) => (
              <li key={ex.id} className="space-y-2 rounded border p-2.5">
                <div className="flex items-center justify-between gap-2">
                  <div className="flex items-center gap-1.5">
                    <span className="font-mono text-muted-foreground">#{ex.id}</span>
                    <Badge variant="outline">{ex.kind}</Badge>
                  </div>
                  <span className="font-mono text-[11px] text-muted-foreground">
                    {ex.created_at ? new Date(ex.created_at).toLocaleTimeString() : "—"}
                  </span>
                </div>
                <div className="truncate font-mono text-[11px] text-muted-foreground">
                  默认超时处置：{ex.default_disposition || "—"} · 来源：{ex.raised_by}
                </div>
                <div className="flex flex-wrap gap-1.5">
                  {ex.actions.map((act) => {
                    const key = `${taskId}:${ex.id}:${act.id}`;
                    const isArmed = armedKey === key;
                    const isBusy = busyKey === key;
                    const isTier3 = act.tier >= 3;
                    return (
                      <button
                        key={act.id}
                        type="button"
                        disabled={Boolean(busyKey)}
                        onClick={() => void handleAction(ex.id, act.id, act.tier)}
                        className={`rounded border px-2 py-1 text-[11px] transition-colors disabled:opacity-50 ${
                          isArmed
                            ? "border-destructive bg-destructive text-destructive-foreground"
                            : isTier3
                              ? "border-amber-500/60 text-amber-700 hover:bg-amber-500/10 dark:text-amber-300"
                              : "border-border hover:bg-muted"
                        }`}
                      >
                        {isBusy
                          ? "处理中..."
                          : isArmed
                            ? `确认：${act.label} (Tier ${act.tier})`
                            : `${act.label} · T${act.tier}`}
                      </button>
                    );
                  })}
                </div>
              </li>
            ))}
          </ul>
        )}
      </CardContent>
    </Card>
  );
}
