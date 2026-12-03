"use client";

import { ActivityIcon } from "lucide-react";

import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import type { ControlCenterSupervisor } from "@/lib/types";

function formatDuration(sec: number): string {
  if (!Number.isFinite(sec) || sec < 0) return "—";
  if (sec < 60) return `${sec}s`;
  const m = Math.floor(sec / 60);
  const s = sec % 60;
  if (m < 60) return `${m}m ${s}s`;
  const h = Math.floor(m / 60);
  return `${h}h ${m % 60}m`;
}

export function SupervisorCard({ data, error }: { data: ControlCenterSupervisor | null | undefined; error?: string }) {
  return (
    <Card>
      <CardHeader className="flex flex-row items-center justify-between space-y-0 pb-2">
        <CardTitle className="flex items-center gap-2 text-sm font-medium">
          <ActivityIcon className="h-4 w-4 text-muted-foreground" />
          Supervisor 状态机
        </CardTitle>
        <Badge variant="outline">{data?.state ?? "—"}</Badge>
      </CardHeader>
      <CardContent className="space-y-3">
        {error ? (
          <p className="text-xs text-destructive">读取降级：{error}</p>
        ) : !data ? (
          <p className="text-sm text-muted-foreground">—</p>
        ) : (
          <>
            <div className="grid grid-cols-2 gap-2 text-xs">
              <div>
                <div className="text-muted-foreground">当前停留</div>
                <div className="font-mono font-medium">{formatDuration(data.stay_seconds)}</div>
              </div>
              <div>
                <div className="text-muted-foreground">进入时间</div>
                <div className="font-mono text-muted-foreground">
                  {data.entered_at ? new Date(data.entered_at).toLocaleString() : "—"}
                </div>
              </div>
            </div>
            <div className="space-y-1">
              <div className="text-xs text-muted-foreground">最近迁移</div>
              {!data.recent_history || data.recent_history.length === 0 ? (
                <div className="text-xs text-muted-foreground">—</div>
              ) : (
                <ul className="max-h-36 space-y-1 overflow-y-auto text-xs">
                  {data.recent_history
                    .slice(-5)
                    .reverse()
                    .map((h, idx) => (
                      <li
                        key={`${h.at}-${h.event}-${idx}`}
                        className="flex items-center justify-between gap-2 rounded border px-2 py-1"
                      >
                        <span className="truncate font-mono">
                          {h.from} → {h.to}
                        </span>
                        <span className="shrink-0 text-muted-foreground">{h.event || "—"}</span>
                      </li>
                    ))}
                </ul>
              )}
            </div>
          </>
        )}
      </CardContent>
    </Card>
  );
}
